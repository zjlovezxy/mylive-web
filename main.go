package main

import (
	"context"
	"crypto/rand"
	"crypto/subtle"
	"crypto/tls"
	"embed"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/coder/websocket"

	"mylive-web/internal/live"
	"mylive-web/internal/live/bili"
	"mylive-web/internal/live/douyin"
	"mylive-web/internal/live/douyu"
	"mylive-web/internal/live/huya"
	"mylive-web/internal/live/twitch"
	"mylive-web/internal/proxy"
)

//go:embed static
var staticFS embed.FS

type searcher interface {
	SearchRooms(ctx context.Context, keyword string, limit int) ([]live.SearchRoom, error)
}

type douyuAdapter struct {
	c *douyu.Client
}

func (d *douyuAdapter) Platform() live.Platform { return live.PlatformDouyu }

func (d *douyuAdapter) CheckStatus(ctx context.Context, roomID string) (live.RoomStatus, error) {
	st, err := d.c.CheckStatus(ctx, roomID)
	if err != nil {
		return live.RoomStatus{}, err
	}
	return live.RoomStatus{
		Platform:   live.PlatformDouyu,
		RoomID:     st.RoomID,
		RealRoomID: st.RealRoomID,
		Title:      st.Title,
		Anchor:     st.Anchor,
		Category:   st.Category,
		Cover:      st.Cover,
		Avatar:     st.Avatar,
		State:      mapState(st.State),
		CheckedAt:  st.CheckedAt,
	}, nil
}

func (d *douyuAdapter) ResolveStream(ctx context.Context, req live.StreamRequest) (live.StreamPlan, error) {
	res, err := d.c.ResolveStream(ctx, douyu.StreamOptions{
		RoomID:      req.RoomID,
		QualityID:   req.QualityID,
		LineID:      req.LineID,
		AutoHighest: req.AutoHighest,
	})
	if err != nil {
		if errors.Is(err, douyu.ErrRoomOffline) {
			return live.StreamPlan{
				Platform: live.PlatformDouyu,
				RoomID:   req.RoomID,
				State:    live.StateOffline,
			}, nil
		}
		return live.StreamPlan{}, err
	}
	headers := map[string]string{
		"Referer":    res.Referer,
		"User-Agent": live.DesktopUA,
	}
	for k, v := range res.Headers {
		headers[k] = v
	}
	if headers["Referer"] == "" {
		headers["Referer"] = "https://www.douyu.com/"
	}
	plan := live.StreamPlan{
		Platform:   live.PlatformDouyu,
		RoomID:     res.RoomID,
		RealRoomID: res.RealRoomID,
		Title:      res.Title,
		Anchor:     res.Anchor,
		Category:   res.Category,
		State:      mapState(res.State),
		FlvURL:     res.FlvURL,
		Referer:    headers["Referer"],
		Headers:    headers,
	}
	for _, q := range res.Qualities {
		plan.Qualities = append(plan.Qualities, live.Quality{
			ID:     q.ID,
			Label:  q.Label,
			Active: q.Active,
		})
	}
	for _, l := range res.Lines {
		u := l.URL
		if u == "" && l.Active {
			u = res.FlvURL
		}
		plan.Lines = append(plan.Lines, live.Line{
			ID:       l.ID,
			Label:    l.Label,
			URL:      u,
			Protocol: "flv",
			Headers:  headers,
			Active:   l.Active,
		})
	}
	return plan, nil
}

func (d *douyuAdapter) ConnectDanmaku(ctx context.Context, roomID string, onMsg func(live.DanmakuMsg)) error {
	return d.c.ConnectDanmaku(ctx, roomID, func(m douyu.DanmakuMsg) {
		onMsg(live.DanmakuMsg{
			ID:          m.ID,
			Platform:    live.PlatformDouyu,
			User:        m.User,
			Text:        m.Text,
			Color:       m.Color,
			SuperChat:   m.SuperChat,
			PriceCNY:    m.PriceCNY,
			DurationSec: m.DurationSec,
			ExpiresAt:   m.ExpiresAt,
			At:          m.At,
		})
	})
}

func (d *douyuAdapter) SearchRooms(ctx context.Context, keyword string, limit int) ([]live.SearchRoom, error) {
	return d.c.SearchRooms(ctx, keyword, limit)
}

func mapState(s string) live.LiveState {
	switch strings.ToLower(strings.TrimSpace(s)) {
	case "live":
		return live.StateLive
	case "replay":
		return live.StateReplay
	case "offline":
		return live.StateOffline
	default:
		return live.StateUnknown
	}
}

func normalizePlatform(s string) live.Platform {
	switch strings.ToLower(strings.TrimSpace(s)) {
	case "huya", "hy", "虎牙":
		return live.PlatformHuya
	case "douyu", "dy", "斗鱼":
		return live.PlatformDouyu
	case "bili", "bilibili", "bl", "b站":
		return live.PlatformBili
	case "douyin", "dyin", "抖音":
		return live.PlatformDouyin
	case "twitch", "tw", "ttv":
		return live.PlatformTwitch
	default:
		return live.Platform(strings.ToLower(strings.TrimSpace(s)))
	}
}

const (
	sessionCookieName = "mylive_session"
	sessionTTL        = 30 * 24 * time.Hour
	maxImportBytes    = 4 << 20
)

type sessions struct {
	password string
	mu       sync.Mutex
	tokens   map[string]time.Time
}

func newSessions(password string) *sessions {
	return &sessions{
		password: password,
		tokens:   make(map[string]time.Time),
	}
}

func (ss *sessions) enabled() bool { return ss.password != "" }

func (ss *sessions) verifyPassword(candidate string) bool {
	if !ss.enabled() {
		return true
	}
	return subtle.ConstantTimeCompare([]byte(candidate), []byte(ss.password)) == 1
}

func (ss *sessions) issue() (string, error) {
	var b [24]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "", err
	}
	tok := hex.EncodeToString(b[:])
	ss.mu.Lock()
	now := time.Now()
	for k, exp := range ss.tokens {
		if now.After(exp) {
			delete(ss.tokens, k)
		}
	}
	ss.tokens[tok] = now.Add(sessionTTL)
	ss.mu.Unlock()
	return tok, nil
}

func (ss *sessions) valid(r *http.Request) bool {
	if !ss.enabled() {
		return true
	}
	c, err := r.Cookie(sessionCookieName)
	if err != nil || c.Value == "" {
		return false
	}
	ss.mu.Lock()
	defer ss.mu.Unlock()
	exp, ok := ss.tokens[c.Value]
	if !ok {
		return false
	}
	if time.Now().After(exp) {
		delete(ss.tokens, c.Value)
		return false
	}
	return true
}

func (ss *sessions) revoke(r *http.Request) {
	c, err := r.Cookie(sessionCookieName)
	if err != nil || c.Value == "" {
		return
	}
	ss.mu.Lock()
	delete(ss.tokens, c.Value)
	ss.mu.Unlock()
}

type server struct {
	hc        *http.Client
	follows   *live.FollowStore
	proxy     *proxy.Proxy
	sessions  *sessions
	providers map[live.Platform]live.Provider
	searchers map[live.Platform]searcher
	platforms []live.Platform
}

func newHTTPClient(timeout time.Duration) *http.Client {
	tr := http.DefaultTransport.(*http.Transport).Clone()
	tr.TLSClientConfig = &tls.Config{CipherSuites: live.LegacyCipherSuites()}
	return &http.Client{
		Timeout:   timeout,
		Transport: tr,
	}
}

func newServer(dataDir, password string) (*server, error) {
	if err := os.MkdirAll(dataDir, 0o755); err != nil {
		return nil, err
	}
	followsPath := filepath.Join(dataDir, "live-follows.json")
	store, err := live.NewFollowStore(followsPath)
	if err != nil {
		return nil, err
	}

	if len(store.List()) == 0 {
		seeds := []live.Channel{
			{Platform: live.PlatformTwitch, RoomID: "lofigirl", Name: "Lofi Girl", Group: "综合"},
			{Platform: live.PlatformHuya, RoomID: "660000", Name: "虎牙官方/LOL", Group: "LOL"},
			{Platform: live.PlatformDouyu, RoomID: "288016", Name: "斗鱼LOL赛事", Group: "LOL"},
			{Platform: live.PlatformBili, RoomID: "6", Name: "哔哩哔哩英雄联盟赛事", Group: "LOL"},
			{Platform: live.PlatformDouyin, RoomID: "80017709309", Name: "东方甄选", Group: "综合"},
		}
		for _, ch := range seeds {
			_, _, _ = store.Add(ch)
		}
	}

	hc := newHTTPClient(12 * time.Second)
	hy := huya.NewProvider(hc, nil)
	dyu := &douyuAdapter{c: douyu.NewClient(hc, nil)}
	dyin := douyin.NewProvider(hc)
	tw := twitch.NewClient(hc)
	bl := bili.NewProvider(hc)

	platforms := []live.Platform{
		live.PlatformHuya,
		live.PlatformDouyu,
		live.PlatformBili,
		live.PlatformDouyin,
		live.PlatformTwitch,
	}
	return &server{
		hc:       hc,
		follows:  store,
		proxy:    proxy.New(),
		sessions: newSessions(password),
		providers: map[live.Platform]live.Provider{
			live.PlatformHuya:   hy,
			live.PlatformDouyu:  dyu,
			live.PlatformBili:   bl,
			live.PlatformDouyin: dyin,
			live.PlatformTwitch: tw,
		},
		searchers: map[live.Platform]searcher{
			live.PlatformHuya:   hy,
			live.PlatformDouyu:  dyu,
			live.PlatformBili:   bl,
			live.PlatformTwitch: tw,
		},
		platforms: platforms,
	}, nil
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

func writeError(w http.ResponseWriter, status int, msg string) {
	writeJSON(w, status, map[string]any{"error": msg})
}

func (s *server) handleHealth(w http.ResponseWriter, _ *http.Request) {
	ps := make([]string, 0, len(s.platforms))
	for _, p := range s.platforms {
		ps = append(ps, string(p))
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"ok":        true,
		"platforms": ps,
	})
}

func (s *server) handleListFollows(w http.ResponseWriter, _ *http.Request) {
	writeJSON(w, http.StatusOK, map[string]any{
		"items": s.follows.List(),
	})
}

func (s *server) handleAddFollow(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Input    string `json:"input"`
		Platform string `json:"platform"`
		RoomID   string `json:"roomId"`
		Name     string `json:"name"`
		Group    string `json:"group"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		writeError(w, http.StatusBadRequest, "invalid json body")
		return
	}

	var p live.Platform
	var roomID string
	name := strings.TrimSpace(body.Name)
	group := strings.TrimSpace(body.Group)

	if strings.TrimSpace(body.Input) != "" {
		fallback := normalizePlatform(body.Platform)
		parsed, err := live.ResolveInput(r.Context(), s.hc, body.Input, fallback)
		if err != nil || !parsed.OK {
			reason := ""
			if parsed.Reason != "" {
				reason = parsed.Reason
			} else if err != nil {
				reason = err.Error()
			} else {
				reason = "无法识别输入的直播间地址或房间号"
			}
			writeError(w, http.StatusBadRequest, reason)
			return
		}
		p = normalizePlatform(string(parsed.Platform))
		roomID = parsed.RoomID
		if name == "" {
			name = parsed.SuggestedName
		}
		if group == "" {
			group = parsed.SuggestedCategory
		}
	} else {
		p = normalizePlatform(body.Platform)
		roomID = strings.TrimSpace(body.RoomID)
	}

	if _, ok := s.providers[p]; !ok {
		writeError(w, http.StatusBadRequest, fmt.Sprintf("暂不支持该平台：%s（目前支持 huya / douyu / bilibili / douyin / twitch）", p))
		return
	}
	if roomID == "" {
		writeError(w, http.StatusBadRequest, "房间号不能为空")
		return
	}
	if name == "" {
		name = string(p) + ":" + roomID
	}
	if group == "" {
		group = "综合"
	}

	ch, added, err := s.follows.Add(live.Channel{
		Platform: p,
		RoomID:   roomID,
		Name:     name,
		Group:    group,
		URL:      live.CanonicalURL(p, roomID),
	})
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"item":  ch,
		"added": added,
	})
}

func (s *server) handleDeleteFollow(w http.ResponseWriter, r *http.Request) {
	id := strings.TrimSpace(r.PathValue("id"))
	if id == "" {
		writeError(w, http.StatusBadRequest, "missing id")
		return
	}
	removed, err := s.follows.Remove(id)
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"removed": removed})
}

func (s *server) handleExportFollows(w http.ResponseWriter, _ *http.Request) {
	data, err := s.follows.ExportBackup()
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.Header().Set("Content-Disposition", `attachment; filename="mylive-follows.json"`)
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(data)
}

func (s *server) handleImportFollows(w http.ResponseWriter, r *http.Request) {
	body, err := io.ReadAll(io.LimitReader(r.Body, maxImportBytes+1))
	if err != nil {
		writeError(w, http.StatusBadRequest, "读取上传内容失败")
		return
	}
	if len(body) > maxImportBytes {
		writeError(w, http.StatusRequestEntityTooLarge, "导入文件过大（最大 4 MB）")
		return
	}
	res, err := s.follows.ImportBackup(body)
	if err != nil {
		writeError(w, http.StatusBadRequest, "订阅备份格式无效："+err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"added":   res.Added,
		"skipped": res.Skipped,
		"total":   len(s.follows.List()),
	})
}

func (s *server) handleSession(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, http.StatusOK, map[string]any{
		"protected":     s.sessions.enabled(),
		"authenticated": s.sessions.valid(r),
	})
}

func (s *server) handleLogin(w http.ResponseWriter, r *http.Request) {
	if !s.sessions.enabled() {
		writeJSON(w, http.StatusOK, map[string]any{"ok": true})
		return
	}
	var body struct {
		Password string `json:"password"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		writeError(w, http.StatusBadRequest, "invalid json body")
		return
	}
	if !s.sessions.verifyPassword(body.Password) {
		writeError(w, http.StatusUnauthorized, "访问口令错误")
		return
	}
	tok, err := s.sessions.issue()
	if err != nil {
		writeError(w, http.StatusInternalServerError, "创建会话失败")
		return
	}
	http.SetCookie(w, &http.Cookie{
		Name:     sessionCookieName,
		Value:    tok,
		Path:     "/",
		MaxAge:   int(sessionTTL.Seconds()),
		HttpOnly: true,
		SameSite: http.SameSiteLaxMode,
	})
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

func (s *server) handleLogout(w http.ResponseWriter, r *http.Request) {
	s.sessions.revoke(r)
	http.SetCookie(w, &http.Cookie{
		Name:     sessionCookieName,
		Value:    "",
		Path:     "/",
		MaxAge:   -1,
		HttpOnly: true,
		SameSite: http.SameSiteLaxMode,
	})
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

func (s *server) handleStatus(w http.ResponseWriter, r *http.Request) {
	channels := s.follows.List()
	type statusItem struct {
		Channel live.Channel    `json:"channel"`
		Status  live.RoomStatus `json:"status"`
		Error   string          `json:"error,omitempty"`
	}
	results := make([]statusItem, len(channels))
	var wg sync.WaitGroup
	sem := make(chan struct{}, 8)
	for i, ch := range channels {
		wg.Add(1)
		go func(idx int, c live.Channel) {
			defer wg.Done()
			sem <- struct{}{}
			defer func() { <-sem }()

			item := statusItem{
				Channel: c,
				Status: live.RoomStatus{
					Platform: c.Platform,
					RoomID:   c.RoomID,
					State:    live.StateUnknown,
				},
			}
			prov, ok := s.providers[normalizePlatform(string(c.Platform))]
			if !ok {
				item.Error = "unsupported platform"
				results[idx] = item
				return
			}
			ctx, cancel := context.WithTimeout(r.Context(), 8*time.Second)
			defer cancel()
			st, err := prov.CheckStatus(ctx, c.RoomID)
			if err != nil {
				item.Error = err.Error()
			} else {
				item.Status = st
			}
			results[idx] = item
		}(i, ch)
	}
	wg.Wait()

	stateRank := func(st live.LiveState) int {
		switch st {
		case live.StateLive:
			return 0
		case live.StateReplay:
			return 1
		case live.StateOffline:
			return 2
		default:
			return 3
		}
	}
	sort.SliceStable(results, func(i, j int) bool {
		ri, rj := stateRank(results[i].Status.State), stateRank(results[j].Status.State)
		if ri != rj {
			return ri < rj
		}
		return results[i].Channel.CreatedAt < results[j].Channel.CreatedAt
	})

	writeJSON(w, http.StatusOK, map[string]any{"items": results})
}

func (s *server) handleSearch(w http.ResponseWriter, r *http.Request) {
	q := strings.TrimSpace(r.URL.Query().Get("q"))
	if q == "" {
		writeJSON(w, http.StatusOK, map[string]any{"items": []live.SearchRoom{}, "errors": map[string]string{}})
		return
	}
	platFilter := strings.TrimSpace(r.URL.Query().Get("platform"))
	var targets []live.Platform
	if platFilter == "" || platFilter == "all" {
		for _, p := range s.platforms {
			if _, ok := s.searchers[p]; ok {
				targets = append(targets, p)
			}
		}
	} else {
		p := normalizePlatform(platFilter)
		if _, ok := s.searchers[p]; !ok {
			writeJSON(w, http.StatusOK, map[string]any{"items": []live.SearchRoom{}, "errors": map[string]string{}})
			return
		}
		targets = []live.Platform{p}
	}

	var mu sync.Mutex
	var wg sync.WaitGroup
	var merged []live.SearchRoom
	errs := make(map[string]string)

	for _, p := range targets {
		wg.Add(1)
		go func(plat live.Platform) {
			defer wg.Done()
			ctx, cancel := context.WithTimeout(r.Context(), 8*time.Second)
			defer cancel()
			rooms, err := s.searchers[plat].SearchRooms(ctx, q, 12)
			mu.Lock()
			defer mu.Unlock()
			if err != nil {
				errs[string(plat)] = err.Error()
				return
			}
			merged = append(merged, rooms...)
		}(p)
	}
	wg.Wait()

	sort.SliceStable(merged, func(i, j int) bool {
		li := merged[i].State == live.StateLive
		lj := merged[j].State == live.StateLive
		if li != lj {
			return li
		}
		return merged[i].Online > merged[j].Online
	})
	if merged == nil {
		merged = []live.SearchRoom{}
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"items":  merged,
		"errors": errs,
	})
}

type lineResponse struct {
	ID       string `json:"id"`
	Label    string `json:"label"`
	Protocol string `json:"protocol,omitempty"`
	Codec    string `json:"codec,omitempty"`
	ProxyURL string `json:"proxyUrl,omitempty"`
	Active   bool   `json:"active"`
}

func (s *server) handleStream(w http.ResponseWriter, r *http.Request) {
	p := normalizePlatform(r.URL.Query().Get("platform"))
	roomID := strings.TrimSpace(r.URL.Query().Get("roomId"))
	qualityID := strings.TrimSpace(r.URL.Query().Get("qualityId"))
	lineID := strings.TrimSpace(r.URL.Query().Get("lineId"))
	if roomID == "" {
		writeError(w, http.StatusBadRequest, "missing roomId")
		return
	}
	prov, ok := s.providers[p]
	if !ok {
		writeError(w, http.StatusBadRequest, "unsupported platform: "+string(p))
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 15*time.Second)
	defer cancel()

	plan, err := prov.ResolveStream(ctx, live.StreamRequest{
		Platform:     p,
		RoomID:       roomID,
		QualityID:    qualityID,
		LineID:       lineID,
		AutoHighest:  qualityID == "",
		SupportsHEVC: false,
	})
	if err != nil {
		writeError(w, http.StatusBadGateway, err.Error())
		return
	}

	headers := map[string]string{}
	if plan.Referer != "" {
		headers["Referer"] = plan.Referer
	}
	for k, v := range plan.Headers {
		headers[k] = v
	}

	flvProxy := s.proxy.Register(plan.FlvURL, headers)
	flvFallbackProxy := s.proxy.Register(plan.FlvFallbackURL, headers)
	hlsProxy := s.proxy.Register(plan.HlsURL, headers)

	lines := make([]lineResponse, 0, len(plan.Lines))
	for _, l := range plan.Lines {
		lHeaders := headers
		if len(l.Headers) > 0 {
			lHeaders = make(map[string]string, len(headers)+len(l.Headers))
			for k, v := range headers {
				lHeaders[k] = v
			}
			for k, v := range l.Headers {
				lHeaders[k] = v
			}
		}
		lines = append(lines, lineResponse{
			ID:       l.ID,
			Label:    l.Label,
			Protocol: l.Protocol,
			Codec:    l.Codec,
			ProxyURL: s.proxy.Register(l.URL, lHeaders),
			Active:   l.Active,
		})
	}

	writeJSON(w, http.StatusOK, map[string]any{
		"platform":            plan.Platform,
		"roomId":              plan.RoomID,
		"realRoomId":          plan.RealRoomID,
		"title":               plan.Title,
		"anchor":              plan.Anchor,
		"category":            plan.Category,
		"state":               plan.State,
		"flvProxyUrl":         flvProxy,
		"flvFallbackProxyUrl": flvFallbackProxy,
		"hlsProxyUrl":         hlsProxy,
		"qualities":           plan.Qualities,
		"lines":               lines,
	})
}

func (s *server) handleDanmakuWS(w http.ResponseWriter, r *http.Request) {
	p := normalizePlatform(r.URL.Query().Get("platform"))
	roomID := strings.TrimSpace(r.URL.Query().Get("roomId"))
	if roomID == "" {
		http.Error(w, "missing roomId", http.StatusBadRequest)
		return
	}
	prov, ok := s.providers[p]
	if !ok {
		http.Error(w, "unsupported platform", http.StatusBadRequest)
		return
	}

	conn, err := websocket.Accept(w, r, &websocket.AcceptOptions{
		OriginPatterns: []string{"*"},
	})
	if err != nil {
		return
	}
	defer conn.CloseNow()

	ctx, cancel := context.WithCancel(r.Context())
	defer cancel()

	// Drain client frames so close/ping frames are handled promptly.
	go func() {
		defer cancel()
		for {
			if _, _, err := conn.Read(ctx); err != nil {
				return
			}
		}
	}()

	msgCh := make(chan live.DanmakuMsg, 64)
	statusCh := make(chan map[string]any, 8)
	ctx = live.WithDanmakuStatus(ctx, func(online bool, err error) {
		ev := map[string]any{"type": "status", "online": online}
		if err != nil {
			ev["error"] = err.Error()
		}
		select {
		case statusCh <- ev:
		default:
		}
	})

	errCh := make(chan error, 1)
	go func() {
		errCh <- prov.ConnectDanmaku(ctx, roomID, func(m live.DanmakuMsg) {
			select {
			case msgCh <- m:
			default:
			}
		})
	}()

	writePayload := func(payload any) error {
		b, err := json.Marshal(payload)
		if err != nil {
			return err
		}
		wctx, wcancel := context.WithTimeout(ctx, 5*time.Second)
		defer wcancel()
		return conn.Write(wctx, websocket.MessageText, b)
	}

	for {
		select {
		case <-ctx.Done():
			return
		case st := <-statusCh:
			if err := writePayload(st); err != nil {
				return
			}
		case m := <-msgCh:
			if err := writePayload(map[string]any{
				"type":      "msg",
				"id":        m.ID,
				"platform":  m.Platform,
				"user":      m.User,
				"text":      m.Text,
				"color":     m.Color,
				"superChat": m.SuperChat,
				"priceCny":  m.PriceCNY,
				"at":        m.At,
			}); err != nil {
				return
			}
		case err := <-errCh:
			if err != nil && !errors.Is(err, context.Canceled) {
				_ = writePayload(map[string]any{"type": "status", "online": false, "error": err.Error()})
			}
			_ = conn.Close(websocket.StatusNormalClosure, "ended")
			return
		}
	}
}

func (s *server) authMiddleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !s.sessions.enabled() {
			next.ServeHTTP(w, r)
			return
		}
		path := r.URL.Path
		public := (r.Method == http.MethodGet || r.Method == http.MethodHead) && (path == "/" ||
			path == "/index.html" ||
			path == "/api/health" ||
			path == "/api/session" ||
			strings.HasPrefix(path, "/vendor/"))
		if public || (r.Method == http.MethodPost && path == "/api/login") {
			next.ServeHTTP(w, r)
			return
		}
		if !s.sessions.valid(r) {
			writeError(w, http.StatusUnauthorized, "请先输入访问口令登录")
			return
		}
		next.ServeHTTP(w, r)
	})
}

func (s *server) routes() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /api/health", s.handleHealth)
	mux.HandleFunc("GET /api/session", s.handleSession)
	mux.HandleFunc("POST /api/login", s.handleLogin)
	mux.HandleFunc("POST /api/logout", s.handleLogout)
	mux.HandleFunc("GET /api/follows", s.handleListFollows)
	mux.HandleFunc("POST /api/follows", s.handleAddFollow)
	mux.HandleFunc("GET /api/follows/export", s.handleExportFollows)
	mux.HandleFunc("POST /api/follows/import", s.handleImportFollows)
	mux.HandleFunc("DELETE /api/follows/{id}", s.handleDeleteFollow)
	mux.HandleFunc("GET /api/status", s.handleStatus)
	mux.HandleFunc("GET /api/search", s.handleSearch)
	mux.HandleFunc("GET /api/stream", s.handleStream)
	mux.HandleFunc("GET /ws/danmaku", s.handleDanmakuWS)
	mux.Handle("/proxy/", s.proxy)

	sub, err := fs.Sub(staticFS, "static")
	if err != nil {
		panic(err)
	}
	fileServer := http.FileServer(http.FS(sub))
	mux.Handle("/", fileServer)
	return s.authMiddleware(mux)
}

func main() {
	addr := strings.TrimSpace(os.Getenv("ADDR"))
	if addr == "" {
		addr = "127.0.0.1:8080"
	}
	dataDir := strings.TrimSpace(os.Getenv("DATA_DIR"))
	if dataDir == "" {
		dataDir = "data"
	}
	password := os.Getenv("MYLIVE_PASSWORD")

	srv, err := newServer(dataDir, password)
	if err != nil {
		log.Fatalf("init server: %v", err)
	}
	if password != "" {
		log.Printf("MYLIVE_PASSWORD is enabled (session cookie auth required)")
	}

	httpServer := &http.Server{
		Addr:              addr,
		Handler:           srv.routes(),
		ReadHeaderTimeout: 10 * time.Second,
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	go func() {
		log.Printf("MyLive Web listening on http://%s", addr)
		if err := httpServer.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
			log.Fatalf("listen: %v", err)
		}
	}()

	<-ctx.Done()
	shutdownCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	_ = httpServer.Shutdown(shutdownCtx)
}
