package douyu

import (
	"bytes"
	"context"
	"crypto/tls"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"

	"mylive-web/internal/live"
)

const (
	DesktopUA = "Mozilla/5.0 (Windows NT 10.0; Win64; x64) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/136.0.0.0 Safari/537.36 Edg/136.0.0.0"
	MobileUA  = "Mozilla/5.0 (iPhone; CPU iPhone OS 17_0 like Mac OS X) AppleWebKit/605.1.15 (KHTML, like Gecko) Version/17.0 Mobile/15E148 Safari/604.1"

	DefaultDID   = "10000000000000000000000000001501"
	DefaultWSURL = "wss://danmuproxy.douyu.com:8506/"

	defaultWebBaseURL    = "https://www.douyu.com"
	defaultMobileBaseURL = "https://m.douyu.com"
	h5PlayVersion        = "Douyu_223061205"

	maxHTTPBodyBytes = 4 << 20
	maxRedirectHops  = 8
	maxRIDCacheSize  = 512
)

var (
	// ErrRoomOffline indicates the room is currently not broadcasting.
	ErrRoomOffline = errors.New("douyu: room is offline")
	// ErrRoomNotFound indicates the room ID or link could not be resolved.
	ErrRoomNotFound = errors.New("douyu: room not found")

	reURLInText  = regexp.MustCompile(`https?://[^\s"'<>]+`)
	reHTMLRidKey = regexp.MustCompile(`"rid"\s*:\s*"?(\d+)"?`)
	reHTMLRoomID = regexp.MustCompile(`room_id["']?\s*[:=]\s*["']?(\d+)`)
	reHTMLRoomJS = regexp.MustCompile(`\$ROOM\.room_id\s*=\s*["']?(\d+)`)
	reDigitsOnly = regexp.MustCompile(`^\d+$`)
)

type RoomStatus struct {
	RoomID     string
	RealRoomID string
	Title      string
	Anchor     string
	Category   string
	Cover      string
	Avatar     string
	State      string // "live"|"replay"|"offline"
	CheckedAt  time.Time
}

type Quality struct {
	ID     string
	Label  string
	Rate   int
	Active bool
}

type Line struct {
	ID     string
	Label  string
	URL    string
	Active bool
}

type StreamResult struct {
	RoomID     string
	RealRoomID string
	Title      string
	Anchor     string
	Category   string
	State      string
	FlvURL     string
	Referer    string
	Headers    map[string]string
	Qualities  []Quality
	Lines      []Line
}

type StreamOptions struct {
	RoomID      string
	QualityID   string
	LineID      string
	AutoHighest bool
}

type DanmakuMsg struct {
	ID          string
	User        string
	Text        string
	Color       uint32
	SuperChat   bool
	PriceCNY    float64
	DurationSec int
	ExpiresAt   time.Time
	At          time.Time
}

type Client struct {
	httpClient *http.Client
	cookieFunc func() string

	WebBaseURL    string
	MobileBaseURL string
	WSURL         string
	ChatWSURL     string // the signed-in chat edge SendChat speaks through

	signCache *signerCache

	ridMu    sync.RWMutex
	ridCache map[string]string

	nowFn             func() time.Time
	sleepFn           func(ctx context.Context, d time.Duration) error
	heartbeatInterval time.Duration
}

func withDouyuTLS(hc *http.Client) *http.Client {
	if hc == nil {
		tr := http.DefaultTransport.(*http.Transport).Clone()
		tr.TLSClientConfig = &tls.Config{CipherSuites: live.LegacyCipherSuites()}
		return &http.Client{Transport: tr, Timeout: 10 * time.Second}
	}
	if hc.Transport == nil {
		tr := http.DefaultTransport.(*http.Transport).Clone()
		tr.TLSClientConfig = &tls.Config{CipherSuites: live.LegacyCipherSuites()}
		cp := *hc
		cp.Transport = tr
		return &cp
	}
	if tr, ok := hc.Transport.(*http.Transport); ok {
		if tr.TLSClientConfig == nil || len(tr.TLSClientConfig.CipherSuites) == 0 {
			cloned := tr.Clone()
			if cloned.TLSClientConfig == nil {
				cloned.TLSClientConfig = &tls.Config{}
			} else {
				cloned.TLSClientConfig = cloned.TLSClientConfig.Clone()
			}
			cloned.TLSClientConfig.CipherSuites = live.LegacyCipherSuites()
			cp := *hc
			cp.Transport = cloned
			return &cp
		}
	}
	return hc
}

func NewClient(httpClient *http.Client, cookieFunc func() string) *Client {
	httpClient = withDouyuTLS(httpClient)
	return &Client{
		httpClient:    httpClient,
		cookieFunc:    cookieFunc,
		WebBaseURL:    defaultWebBaseURL,
		MobileBaseURL: defaultMobileBaseURL,
		WSURL:         DefaultWSURL,
		signCache:     newSignerCache(),
		ridCache:      make(map[string]string),
	}
}

func (c *Client) webBase() string {
	if strings.TrimSpace(c.WebBaseURL) != "" {
		return strings.TrimRight(strings.TrimSpace(c.WebBaseURL), "/")
	}
	return defaultWebBaseURL
}

func (c *Client) mobileBase() string {
	if strings.TrimSpace(c.MobileBaseURL) != "" {
		return strings.TrimRight(strings.TrimSpace(c.MobileBaseURL), "/")
	}
	return defaultMobileBaseURL
}

func (c *Client) wsEndpoint() string {
	if strings.TrimSpace(c.WSURL) != "" {
		return strings.TrimSpace(c.WSURL)
	}
	return DefaultWSURL
}

func (c *Client) roomReferer(rid string) string {
	return "https://www.douyu.com/" + rid
}

func (c *Client) now() time.Time {
	if c.nowFn != nil {
		return c.nowFn()
	}
	return time.Now()
}

func (c *Client) cookie() string {
	if c.cookieFunc == nil {
		return ""
	}
	return strings.TrimSpace(c.cookieFunc())
}

func (c *Client) resolveDID() string {
	return extractCookieDID(c.cookie())
}

func extractCookieDID(rawCookie string) string {
	if rawCookie == "" {
		return DefaultDID
	}
	var acfDID string
	for part := range strings.SplitSeq(rawCookie, ";") {
		part = strings.TrimSpace(part)
		k, v, ok := strings.Cut(part, "=")
		if !ok {
			continue
		}
		k = strings.TrimSpace(k)
		v = strings.Trim(strings.TrimSpace(v), `"`)
		if v == "" {
			continue
		}
		switch k {
		case "dy_did":
			return v
		case "acf_did":
			acfDID = v
		}
	}
	if acfDID != "" {
		return acfDID
	}
	return DefaultDID
}

func (c *Client) getCachedRID(raw string) (string, bool) {
	c.ridMu.RLock()
	defer c.ridMu.RUnlock()
	v, ok := c.ridCache[raw]
	return v, ok
}

func (c *Client) cacheRID(raw, realRID string) {
	if raw == "" || realRID == "" {
		return
	}
	c.ridMu.Lock()
	defer c.ridMu.Unlock()
	if len(c.ridCache) >= maxRIDCacheSize {
		clear(c.ridCache)
	}
	c.ridCache[raw] = realRID
	c.ridCache[realRID] = realRID
}

type flexInt int64

func (fi *flexInt) UnmarshalJSON(b []byte) error {
	b = bytes.TrimSpace(b)
	if len(b) == 0 || bytes.Equal(b, []byte("null")) {
		*fi = 0
		return nil
	}
	if b[0] == '"' {
		var s string
		if err := json.Unmarshal(b, &s); err != nil {
			return err
		}
		s = strings.TrimSpace(s)
		if s == "" {
			*fi = 0
			return nil
		}
		n, err := strconv.ParseInt(s, 10, 64)
		if err != nil {
			*fi = 0
			return nil
		}
		*fi = flexInt(n)
		return nil
	}
	var n int64
	if err := json.Unmarshal(b, &n); err != nil {
		if f, ferr := strconv.ParseFloat(string(b), 64); ferr == nil {
			*fi = flexInt(int64(f))
			return nil
		}
		return err
	}
	*fi = flexInt(n)
	return nil
}

type betardRoom struct {
	RoomID      flexInt         `json:"room_id"`
	RoomName    string          `json:"room_name"`
	Nickname    string          `json:"nickname"`
	OwnerName   string          `json:"owner_name"`
	ShowStatus  flexInt         `json:"show_status"`
	VideoLoop   flexInt         `json:"videoLoop"`
	SecondLvl   string          `json:"second_lvl_name"`
	CateName    string          `json:"cate_name"`
	RoomPic     string          `json:"room_pic"`
	RoomSrc     string          `json:"room_src"`
	OwnerAvatar string          `json:"owner_avatar"`
	AvatarRaw   json.RawMessage `json:"avatar"`
}

func (r *betardRoom) anchor() string {
	if s := strings.TrimSpace(r.Nickname); s != "" {
		return s
	}
	return strings.TrimSpace(r.OwnerName)
}

func (r *betardRoom) category() string {
	if s := strings.TrimSpace(r.SecondLvl); s != "" {
		return s
	}
	return strings.TrimSpace(r.CateName)
}

func (r *betardRoom) cover() string {
	if s := strings.TrimSpace(r.RoomPic); s != "" {
		return s
	}
	return strings.TrimSpace(r.RoomSrc)
}

func (r *betardRoom) avatar() string {
	if len(r.AvatarRaw) > 0 {
		var direct string
		if json.Unmarshal(r.AvatarRaw, &direct) == nil && strings.TrimSpace(direct) != "" {
			return strings.TrimSpace(direct)
		}
		var sizes struct {
			Big    string `json:"big"`
			Middle string `json:"middle"`
			Small  string `json:"small"`
		}
		if json.Unmarshal(r.AvatarRaw, &sizes) == nil {
			for _, candidate := range []string{sizes.Big, sizes.Middle, sizes.Small} {
				if s := strings.TrimSpace(candidate); s != "" {
					return s
				}
			}
		}
	}
	return strings.TrimSpace(r.OwnerAvatar)
}

func (r *betardRoom) state() string {
	if r.ShowStatus == 1 {
		if r.VideoLoop == 1 {
			return "replay"
		}
		return "live"
	}
	return "offline"
}

func (c *Client) fetchBetard(ctx context.Context, rid string) (*betardRoom, error) {
	endpoint := c.webBase() + "/betard/" + url.PathEscape(rid)
	body, err := c.doGet(ctx, endpoint, DesktopUA, c.roomReferer(rid), c.cookie())
	if err != nil {
		return nil, err
	}
	trimmed := bytes.TrimSpace(body)
	if len(trimmed) == 0 || trimmed[0] != '{' {
		return nil, nil
	}
	var payload struct {
		Room *betardRoom `json:"room"`
		Game *struct {
			TagName string `json:"tag_name"`
		} `json:"game"`
	}
	if err := json.Unmarshal(trimmed, &payload); err != nil {
		return nil, nil
	}
	if payload.Room == nil || payload.Room.RoomID <= 0 {
		return nil, nil
	}
	if strings.TrimSpace(payload.Room.SecondLvl) == "" && payload.Game != nil && strings.TrimSpace(payload.Game.TagName) != "" {
		payload.Room.SecondLvl = strings.TrimSpace(payload.Game.TagName)
	}
	return payload.Room, nil
}

func extractRIDFromHTML(html string) string {
	for _, re := range []*regexp.Regexp{reHTMLRidKey, reHTMLRoomID, reHTMLRoomJS} {
		if m := re.FindStringSubmatch(html); len(m) > 1 && m[1] != "" {
			return m[1]
		}
	}
	return ""
}

func (c *Client) fetchMobileRealRID(ctx context.Context, shortID string) (string, error) {
	endpoint := c.mobileBase() + "/" + url.PathEscape(shortID)
	body, err := c.doGet(ctx, endpoint, MobileUA, "https://m.douyu.com/", "")
	if err != nil {
		return "", err
	}
	rid := extractRIDFromHTML(string(body))
	if rid == "" {
		return "", fmt.Errorf("%w: %s", ErrRoomNotFound, shortID)
	}
	return rid, nil
}

func (c *Client) resolveRoom(ctx context.Context, rawRoomID string) (string, *betardRoom, error) {
	clean := strings.TrimSpace(rawRoomID)
	if clean == "" {
		return "", nil, errors.New("douyu: empty room id")
	}
	if strings.HasPrefix(clean, "http://") || strings.HasPrefix(clean, "https://") {
		if u, ok := extractDouyuRoomFromURL(clean, false); ok {
			clean = u
		} else {
			resolvedURLRID, err := c.ResolveShortURL(ctx, clean)
			if err != nil {
				return "", nil, err
			}
			clean = resolvedURLRID
		}
	}

	if cached, ok := c.getCachedRID(clean); ok {
		room, err := c.fetchBetard(ctx, cached)
		if err != nil && ctx.Err() != nil {
			return "", nil, ctx.Err()
		}
		return cached, room, nil
	}

	directRoom, err := c.fetchBetard(ctx, clean)
	if err != nil && ctx.Err() != nil {
		return "", nil, ctx.Err()
	}
	if directRoom != nil && directRoom.RoomID > 0 {
		realRID := strconv.FormatInt(int64(directRoom.RoomID), 10)
		c.cacheRID(clean, realRID)
		return realRID, directRoom, nil
	}

	mobileRID, merr := c.fetchMobileRealRID(ctx, clean)
	if merr != nil {
		if ctx.Err() != nil {
			return "", nil, ctx.Err()
		}
		return "", nil, fmt.Errorf("%w: %s", ErrRoomNotFound, clean)
	}
	c.cacheRID(clean, mobileRID)
	room, rerr := c.fetchBetard(ctx, mobileRID)
	if rerr != nil && ctx.Err() != nil {
		return "", nil, ctx.Err()
	}
	return mobileRID, room, nil
}

// ResolveRealRID resolves a standard or vanity short Douyu room ID (such as 728 -> 12821)
// into its canonical numeric room_id and caches the mapping.
func (c *Client) ResolveRealRID(ctx context.Context, roomID string) (string, error) {
	clean := strings.TrimSpace(roomID)
	if clean == "" {
		return "", errors.New("douyu: empty room id")
	}
	if strings.HasPrefix(clean, "http://") || strings.HasPrefix(clean, "https://") {
		if u, ok := extractDouyuRoomFromURL(clean, false); ok {
			clean = u
		} else {
			return c.ResolveShortURL(ctx, clean)
		}
	}
	if cached, ok := c.getCachedRID(clean); ok {
		return cached, nil
	}
	realRID, _, err := c.resolveRoom(ctx, clean)
	return realRID, err
}

// CheckStatus queries Douyu betard (resolving vanity short IDs via m.douyu.com if needed)
// and returns the room's live, replay, or offline status.
func (c *Client) CheckStatus(ctx context.Context, roomID string) (RoomStatus, error) {
	clean := strings.TrimSpace(roomID)
	realRID, room, err := c.resolveRoom(ctx, clean)
	if err != nil {
		return RoomStatus{}, err
	}
	if room == nil {
		return RoomStatus{}, fmt.Errorf("%w: %s", ErrRoomNotFound, clean)
	}
	return RoomStatus{
		RoomID:     clean,
		RealRoomID: realRID,
		Title:      strings.TrimSpace(room.RoomName),
		Anchor:     room.anchor(),
		Category:   room.category(),
		Cover:      room.cover(),
		Avatar:     room.avatar(),
		State:      room.state(),
		CheckedAt:  c.now(),
	}, nil
}

// ResolveShortURL resolves Douyu share short links (c.douyu.com, v.douyu.com)
// and topic pages (douyu.com/topic/...) using up to 8 manual redirect hops and
// HTML room_id extraction.
func (c *Client) ResolveShortURL(ctx context.Context, shortURL string) (string, error) {
	raw := strings.TrimSpace(shortURL)
	if m := reURLInText.FindString(raw); m != "" {
		raw = m
	}
	parsedStart, err := url.Parse(raw)
	if err != nil || (parsedStart.Scheme != "http" && parsedStart.Scheme != "https") || parsedStart.Host == "" {
		return "", fmt.Errorf("douyu: invalid short url %q", shortURL)
	}

	noRedirect := *c.httpClient
	noRedirect.CheckRedirect = func(*http.Request, []*http.Request) error {
		return http.ErrUseLastResponse
	}

	visited := make([]string, 0, maxRedirectHops+1)
	currentURL := parsedStart.String()
	var lastBody string

	for hop := 0; hop < maxRedirectHops; hop++ {
		visited = append(visited, currentURL)
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, currentURL, nil)
		if err != nil {
			return "", err
		}
		req.Header.Set("User-Agent", MobileUA)
		req.Header.Set("Accept", "text/html,application/xhtml+xml,application/xml;q=0.9,*/*;q=0.8")

		resp, err := noRedirect.Do(req)
		if err != nil {
			return "", err
		}

		loc := strings.TrimSpace(resp.Header.Get("Location"))
		if resp.StatusCode >= 300 && resp.StatusCode < 400 && loc != "" {
			_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
			_ = resp.Body.Close()
			nextParsed, perr := req.URL.Parse(loc)
			if perr != nil {
				break
			}
			currentURL = nextParsed.String()
			continue
		}

		data, _ := io.ReadAll(io.LimitReader(resp.Body, maxHTTPBodyBytes))
		_ = resp.Body.Close()
		lastBody = string(data)
		break
	}
	if len(visited) == 0 || visited[len(visited)-1] != currentURL {
		visited = append(visited, currentURL)
	}

	var candidateRID string
	for i := len(visited) - 1; i >= 0; i-- {
		if rid, ok := extractDouyuRoomFromURL(visited[i], i > 0); ok {
			candidateRID = rid
			break
		}
	}
	if candidateRID == "" && lastBody != "" {
		candidateRID = extractRIDFromHTML(lastBody)
	}
	if candidateRID == "" {
		return "", fmt.Errorf("%w: %s", ErrRoomNotFound, shortURL)
	}

	if realRID, rerr := c.ResolveRealRID(ctx, candidateRID); rerr == nil && realRID != "" {
		return realRID, nil
	} else if ctx.Err() != nil {
		return "", ctx.Err()
	}
	return candidateRID, nil
}

func extractDouyuRoomFromURL(rawURL string, allowGenericHost bool) (string, bool) {
	u, err := url.Parse(rawURL)
	if err != nil || u.Host == "" {
		return "", false
	}
	host := strings.ToLower(u.Hostname())
	isShortHost := host == "c.douyu.com" || host == "v.douyu.com" || strings.Contains(host, "wxshare.douyucdn.cn")
	isDouyuHost := strings.Contains(host, "douyu.com") || strings.Contains(host, "douyucdn.cn")
	if !isDouyuHost && !allowGenericHost {
		return "", false
	}

	q := u.Query()
	for _, key := range []string{"rid", "roomId", "room_id"} {
		if v := strings.TrimSpace(q.Get(key)); v != "" {
			return v, true
		}
	}
	if isShortHost {
		return "", false
	}

	var segs []string
	for s := range strings.SplitSeq(u.Path, "/") {
		if s = strings.TrimSpace(s); s != "" {
			segs = append(segs, s)
		}
	}
	if len(segs) == 0 {
		return "", false
	}

	first := strings.ToLower(segs[0])
	switch first {
	case "beta":
		if len(segs) >= 2 {
			return segs[1], true
		}
		return "", false
	case "room":
		if len(segs) >= 3 && strings.EqualFold(segs[1], "share") {
			return segs[2], true
		}
		if len(segs) >= 2 {
			return segs[1], true
		}
		return "", false
	case "topic", "directory", "pages", "cms", "search", "member", "follow", "swf_api", "lapi", "betard":
		return "", false
	}

	if isDouyuHost {
		return segs[0], true
	}
	if len(segs) == 1 && reDigitsOnly.MatchString(segs[0]) {
		return segs[0], true
	}
	return "", false
}

type h5PlayRate struct {
	Name string `json:"name"`
	Rate int    `json:"rate"`
	Bit  int    `json:"bit"`
}

type h5PlayCDN struct {
	Name string `json:"name"`
	CDN  string `json:"cdn"`
}

type h5PlayData struct {
	RTMPURL      string       `json:"rtmp_url"`
	RTMPLive     string       `json:"rtmp_live"`
	RTMPCdn      string       `json:"rtmp_cdn"`
	Rate         int          `json:"rate"`
	Multirates   []h5PlayRate `json:"multirates"`
	CDNsWithName []h5PlayCDN  `json:"cdnsWithName"`
}

type h5PlayResponse struct {
	Error int         `json:"error"`
	Msg   string      `json:"msg"`
	Data  *h5PlayData `json:"data"`
}

// ResolveStream extracts an authenticated or guest HTTP-FLV live stream URL for a Douyu room,
// retrying once on stale cached cipher signatures and probing intermediate multirates when
// guest rate=0 drops directly to rate=2.
func (c *Client) ResolveStream(ctx context.Context, opts StreamOptions) (StreamResult, error) {
	cleanID := strings.TrimSpace(opts.RoomID)
	if cleanID == "" {
		return StreamResult{}, errors.New("douyu: empty room id")
	}

	realRID, room, resolveErr := c.resolveRoom(ctx, cleanID)
	if resolveErr != nil {
		if ctx.Err() != nil {
			return StreamResult{}, ctx.Err()
		}
		if !reDigitsOnly.MatchString(cleanID) {
			return StreamResult{}, resolveErr
		}
		realRID = cleanID
	}

	referer := c.roomReferer(realRID)
	headers := map[string]string{
		"User-Agent": DesktopUA,
		"Referer":    referer,
	}

	res := StreamResult{
		RoomID:     cleanID,
		RealRoomID: realRID,
		Referer:    referer,
		Headers:    headers,
	}
	if room != nil {
		res.Title = strings.TrimSpace(room.RoomName)
		res.Anchor = room.anchor()
		res.Category = room.category()
		res.State = room.state()
		if room.ShowStatus != 1 {
			res.State = "offline"
			return res, ErrRoomOffline
		}
	}

	cookie := c.cookie()
	did := extractCookieDID(cookie)
	signQuery, usedCached, err := c.signWithCache(ctx, realRID, did, c.now().Unix(), false)
	if err != nil {
		return res, err
	}

	targetRate := "2"
	if q := strings.TrimSpace(opts.QualityID); q != "" {
		targetRate = q
	} else if opts.AutoHighest {
		targetRate = "0"
	}
	targetCDN := strings.TrimSpace(opts.LineID)

	playRes, playErr := c.postH5Play(ctx, realRID, referer, cookie, signQuery, targetCDN, targetRate)
	if usedCached && (playErr != nil || (playRes.Error != 0 && playRes.Error != -5)) {
		c.InvalidateSignCache(realRID)
		if freshSign, _, serr := c.signWithCache(ctx, realRID, did, c.now().Unix(), true); serr == nil && freshSign != "" {
			signQuery = freshSign
			playRes, playErr = c.postH5Play(ctx, realRID, referer, cookie, signQuery, targetCDN, targetRate)
		}
	}

	if playErr != nil {
		return res, playErr
	}
	if playRes.Error == -5 {
		res.State = "offline"
		return res, ErrRoomOffline
	}
	if playRes.Error != 0 || playRes.Data == nil || strings.TrimSpace(playRes.Data.RTMPURL) == "" || strings.TrimSpace(playRes.Data.RTMPLive) == "" {
		msg := strings.TrimSpace(playRes.Msg)
		if msg == "" {
			msg = "stream unavailable"
		}
		return res, fmt.Errorf("douyu: getH5Play error %d: %s", playRes.Error, msg)
	}

	initialRates := playRes.Data.Multirates
	initialCDNs := playRes.Data.CDNsWithName

	if strings.TrimSpace(opts.QualityID) == "" && opts.AutoHighest && targetRate == "0" {
		curIdx := indexOfRate(initialRates, playRes.Data.Rate)
		if curIdx > 1 {
			candidates := make([]h5PlayRate, 0, 3)
			for _, m := range initialRates[:curIdx] {
				if m.Rate != 0 {
					candidates = append(candidates, m)
					if len(candidates) == 3 {
						break
					}
				}
			}
			for _, cand := range candidates {
				retryRes, rerr := c.postH5Play(ctx, realRID, referer, cookie, signQuery, targetCDN, strconv.Itoa(cand.Rate))
				if rerr != nil {
					if ctx.Err() != nil {
						return res, ctx.Err()
					}
					continue
				}
				if retryRes.Error == 0 && retryRes.Data != nil &&
					strings.TrimSpace(retryRes.Data.RTMPURL) != "" &&
					strings.TrimSpace(retryRes.Data.RTMPLive) != "" {
					ratesForIdx := retryRes.Data.Multirates
					if len(ratesForIdx) == 0 {
						ratesForIdx = initialRates
					}
					retryIdx := indexOfRate(ratesForIdx, retryRes.Data.Rate)
					if retryIdx >= 0 && retryIdx < curIdx {
						if len(retryRes.Data.Multirates) == 0 {
							retryRes.Data.Multirates = initialRates
						}
						if len(retryRes.Data.CDNsWithName) == 0 {
							retryRes.Data.CDNsWithName = initialCDNs
						}
						playRes = retryRes
						break
					}
				}
			}
		}
	}

	if targetCDN == "" && playRes.Data != nil && isDouyuPCDN(playRes.Data.RTMPCdn) {
		for _, item := range playRes.Data.CDNsWithName {
			candCDN := strings.TrimSpace(item.CDN)
			if candCDN == "" || isDouyuPCDN(candCDN) {
				continue
			}
			retryRes, rerr := c.postH5Play(ctx, realRID, referer, cookie, signQuery, candCDN, strconv.Itoa(playRes.Data.Rate))
			if rerr == nil && retryRes.Error == 0 && retryRes.Data != nil &&
				strings.TrimSpace(retryRes.Data.RTMPURL) != "" &&
				strings.TrimSpace(retryRes.Data.RTMPLive) != "" {
				if len(retryRes.Data.Multirates) == 0 {
					retryRes.Data.Multirates = initialRates
				}
				if len(retryRes.Data.CDNsWithName) == 0 {
					retryRes.Data.CDNsWithName = initialCDNs
				}
				playRes = retryRes
			}
			break
		}
	}

	d := playRes.Data
	flvURL := assembleFlvURL(d.RTMPURL, d.RTMPLive)

	qualities := make([]Quality, 0, len(d.Multirates))
	anyActiveQuality := false
	for _, m := range d.Multirates {
		active := m.Rate == d.Rate
		if active {
			anyActiveQuality = true
		}
		qualities = append(qualities, Quality{
			ID:     strconv.Itoa(m.Rate),
			Label:  m.Name,
			Rate:   m.Rate,
			Active: active,
		})
	}
	if len(qualities) > 0 && !anyActiveQuality {
		qualities[0].Active = true
	}

	lines := make([]Line, 0, len(d.CDNsWithName))
	for _, item := range d.CDNsWithName {
		label := strings.TrimSpace(item.Name)
		if label == "" {
			label = item.CDN
		}
		active := item.CDN == d.RTMPCdn
		lineURL := ""
		if active {
			lineURL = flvURL
		}
		lines = append(lines, Line{
			ID:     item.CDN,
			Label:  label,
			URL:    lineURL,
			Active: active,
		})
	}

	if res.State == "" || res.State == "offline" {
		res.State = "live"
	}
	res.FlvURL = flvURL
	res.Qualities = qualities
	res.Lines = lines
	return res, nil
}

func indexOfRate(rates []h5PlayRate, rate int) int {
	for i, m := range rates {
		if m.Rate == rate {
			return i
		}
	}
	return -1
}

func assembleFlvURL(rtmpURL, rtmpLive string) string {
	joined := strings.TrimRight(strings.TrimSpace(rtmpURL), "/") + "/" + strings.TrimLeft(strings.TrimSpace(rtmpLive), "/")
	u, err := url.Parse(joined)
	if err != nil {
		return joined
	}
	if strings.EqualFold(u.Scheme, "http") && !isLoopbackHost(u.Hostname()) {
		u.Scheme = "https"
		return u.String()
	}
	return joined
}

func isLoopbackHost(host string) bool {
	if strings.EqualFold(host, "localhost") {
		return true
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}

func isDouyuPCDN(cdn string) bool {
	low := strings.ToLower(strings.TrimSpace(cdn))
	return strings.HasPrefix(low, "scdn") || strings.HasPrefix(low, "pcdn")
}

func (c *Client) postH5Play(ctx context.Context, realRID, referer, cookie, signQuery, cdn, rateVal string) (h5PlayResponse, error) {
	endpoint := c.webBase() + "/lapi/live/getH5Play/" + url.PathEscape(realRID)
	formBody := fmt.Sprintf(
		"%s&cdn=%s&rate=%s&ver=%s&iar=0&ive=0&hevc=0&fa=0",
		signQuery,
		url.QueryEscape(cdn),
		url.QueryEscape(rateVal),
		h5PlayVersion,
	)
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, strings.NewReader(formBody))
	if err != nil {
		return h5PlayResponse{}, err
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("User-Agent", DesktopUA)
	req.Header.Set("Referer", referer)
	if cookie != "" {
		req.Header.Set("Cookie", cookie)
	}

	resp, err := c.httpClient.Do(req)
	if err != nil {
		return h5PlayResponse{}, err
	}
	defer resp.Body.Close()

	data, err := io.ReadAll(io.LimitReader(resp.Body, maxHTTPBodyBytes))
	if err != nil {
		return h5PlayResponse{}, err
	}
	if resp.StatusCode != http.StatusOK {
		return h5PlayResponse{}, fmt.Errorf("douyu: getH5Play status %s", resp.Status)
	}
	var parsed h5PlayResponse
	if err := json.Unmarshal(data, &parsed); err != nil {
		return h5PlayResponse{}, fmt.Errorf("douyu: decode getH5Play: %w", err)
	}
	return parsed, nil
}

func (c *Client) doGet(ctx context.Context, endpoint, ua, referer, cookie string) ([]byte, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
	if err != nil {
		return nil, err
	}
	if ua != "" {
		req.Header.Set("User-Agent", ua)
	}
	if referer != "" {
		req.Header.Set("Referer", referer)
	}
	if cookie != "" {
		req.Header.Set("Cookie", cookie)
	}
	resp, err := c.httpClient.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()

	data, err := io.ReadAll(io.LimitReader(resp.Body, maxHTTPBodyBytes))
	if err != nil {
		return nil, err
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, fmt.Errorf("douyu: GET %s status %s", endpoint, resp.Status)
	}
	return data, nil
}
