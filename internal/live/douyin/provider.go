package douyin

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"

	"mylive-web/internal/live"
)

const (
	douyinHomeURL   = "https://live.douyin.com/"
	douyinEnterURL  = "https://live.douyin.com/webcast/room/web/enter/"
	douyinReflowURL = "https://webcast.amemv.com/webcast/room/reflow/info/"
	douyinReferer   = "https://live.douyin.com/"
	douyinACNonce   = "__ac_nonce=066c31b3a00a08d8d6c1e"
	ttwidTTL        = 30 * time.Minute
	maxBodyBytes    = 4 << 20
)

var (
	// ErrDanmakuUnsupported indicates anonymous Douyin danmaku is unavailable.
	ErrDanmakuUnsupported = errors.New("douyin danmaku requires login/signature")
)

type Provider struct {
	hc *http.Client

	mu      sync.Mutex
	ttwid   string
	ttwidAt time.Time
}

var _ live.Provider = (*Provider)(nil)

func NewProvider(hc *http.Client) *Provider {
	if hc == nil {
		hc = &http.Client{Timeout: 12 * time.Second}
	}
	return &Provider{hc: hc}
}

func (p *Provider) Platform() live.Platform { return live.PlatformDouyin }

func (p *Provider) fetchTTWID(ctx context.Context, forceRefresh bool) string {
	p.mu.Lock()
	if !forceRefresh && p.ttwid != "" && time.Since(p.ttwidAt) < ttwidTTL {
		v := p.ttwid
		p.mu.Unlock()
		return v
	}
	p.mu.Unlock()

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, douyinHomeURL, nil)
	if err != nil {
		return ""
	}
	req.Header.Set("User-Agent", live.DesktopUA)
	resp, err := p.hc.Do(req)
	if err != nil {
		return ""
	}
	defer resp.Body.Close()
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 512*1024))

	ttwid := ""
	for _, sc := range resp.Header.Values("Set-Cookie") {
		if idx := strings.Index(sc, "ttwid="); idx >= 0 {
			part := sc[idx:]
			if semi := strings.IndexByte(part, ';'); semi >= 0 {
				part = part[:semi]
			}
			ttwid = strings.TrimSpace(part)
			break
		}
	}
	if ttwid != "" {
		p.mu.Lock()
		p.ttwid = ttwid
		p.ttwidAt = time.Now()
		p.mu.Unlock()
	}
	return ttwid
}

type rawRoom struct {
	IDStr  string `json:"id_str"`
	Status int    `json:"status"`
	Title  string `json:"title"`
	Cover  struct {
		URLList []string `json:"url_list"`
	} `json:"cover"`
	Owner struct {
		Nickname    string `json:"nickname"`
		SecUID      string `json:"sec_uid"`
		AvatarThumb struct {
			URLList []string `json:"url_list"`
		} `json:"avatar_thumb"`
	} `json:"owner"`
	StreamURL struct {
		FlvPullURL    map[string]string `json:"flv_pull_url"`
		HlsPullURLMap map[string]string `json:"hls_pull_url_map"`
		HlsPullURL    string            `json:"hls_pull_url"`
		LiveCoreSDK   struct {
			PullData struct {
				StreamData string `json:"stream_data"`
			} `json:"pull_data"`
		} `json:"live_core_sdk_data"`
	} `json:"stream_url"`
}

func (p *Provider) enterOnce(ctx context.Context, webRID, ttwid string) ([]byte, int, error) {
	q := url.Values{}
	q.Set("aid", "6383")
	q.Set("app_name", "douyin_web")
	q.Set("live_id", "1")
	q.Set("device_platform", "web")
	q.Set("language", "zh-CN")
	q.Set("enter_from", "web_live")
	q.Set("cookie_enabled", "true")
	q.Set("screen_width", "1920")
	q.Set("screen_height", "1080")
	q.Set("browser_language", "zh-CN")
	q.Set("browser_platform", "Win32")
	q.Set("browser_name", "Chrome")
	q.Set("browser_version", "130.0.0.0")
	q.Set("web_rid", webRID)

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, douyinEnterURL+"?"+q.Encode(), nil)
	if err != nil {
		return nil, 0, err
	}
	req.Header.Set("User-Agent", live.DesktopUA)
	req.Header.Set("Referer", douyinReferer+webRID)
	cookie := douyinACNonce
	if ttwid != "" {
		cookie = ttwid + "; " + douyinACNonce
	}
	req.Header.Set("Cookie", cookie)

	resp, err := p.hc.Do(req)
	if err != nil {
		return nil, 0, err
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(io.LimitReader(resp.Body, maxBodyBytes))
	if err != nil {
		return nil, resp.StatusCode, err
	}
	return bytes.TrimSpace(body), resp.StatusCode, nil
}

func (p *Provider) fetchRoom(ctx context.Context, webRID string) (room rawRoom, offline bool, fallbackSecUID string, err error) {
	webRID = strings.TrimSpace(webRID)
	if webRID == "" {
		return rawRoom{}, false, "", errors.New("douyin: empty room id")
	}
	ttwid := p.fetchTTWID(ctx, false)
	body, status, err := p.enterOnce(ctx, webRID, ttwid)
	if err != nil || status != http.StatusOK || len(body) == 0 {
		ttwid = p.fetchTTWID(ctx, true)
		body, status, err = p.enterOnce(ctx, webRID, ttwid)
		if err != nil {
			return rawRoom{}, false, "", err
		}
	}
	if status != http.StatusOK {
		return rawRoom{}, false, "", fmt.Errorf("douyin: HTTP %d", status)
	}
	if len(body) == 0 {
		return rawRoom{}, false, "", errors.New("douyin: empty response")
	}

	var resp struct {
		StatusCode int `json:"status_code"`
		Data       struct {
			RoomStatus int       `json:"room_status"`
			Data       []rawRoom `json:"data"`
			User       struct {
				SecUID string `json:"sec_uid"`
			} `json:"user"`
		} `json:"data"`
	}
	if err := json.Unmarshal(body, &resp); err != nil {
		return rawRoom{}, false, "", fmt.Errorf("douyin: decode enter response: %w", err)
	}
	if resp.StatusCode != 0 {
		return rawRoom{}, false, "", fmt.Errorf("douyin: status_code %d", resp.StatusCode)
	}
	if resp.Data.RoomStatus != 0 {
		return rawRoom{}, true, "", nil
	}
	if len(resp.Data.Data) == 0 {
		return rawRoom{}, false, "", errors.New("douyin: missing room data")
	}
	room = resp.Data.Data[0]
	fallbackSecUID = room.Owner.SecUID
	if fallbackSecUID == "" {
		fallbackSecUID = resp.Data.User.SecUID
	}
	if room.Status != 2 {
		return room, true, fallbackSecUID, nil
	}
	return room, false, fallbackSecUID, nil
}

func (p *Provider) fetchReflowRoom(ctx context.Context, roomID, secUID string) (rawRoom, error) {
	q := url.Values{}
	q.Set("type_id", "0")
	q.Set("live_id", "1")
	q.Set("version_code", "99.99.99")
	q.Set("app_id", "1128")
	q.Set("room_id", roomID)
	if secUID != "" {
		q.Set("sec_user_id", secUID)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, douyinReflowURL+"?"+q.Encode(), nil)
	if err != nil {
		return rawRoom{}, err
	}
	req.Header.Set("User-Agent", live.MobileUA)
	resp, err := p.hc.Do(req)
	if err != nil {
		return rawRoom{}, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return rawRoom{}, fmt.Errorf("douyin reflow: HTTP %d", resp.StatusCode)
	}
	var out struct {
		StatusCode int `json:"status_code"`
		Data       struct {
			Room rawRoom `json:"room"`
		} `json:"data"`
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, maxBodyBytes)).Decode(&out); err != nil {
		return rawRoom{}, err
	}
	if out.StatusCode != 0 {
		return rawRoom{}, fmt.Errorf("douyin reflow: status_code %d", out.StatusCode)
	}
	return out.Data.Room, nil
}

func firstString(items []string) string {
	for _, s := range items {
		if strings.TrimSpace(s) != "" {
			return strings.TrimSpace(s)
		}
	}
	return ""
}

func (p *Provider) CheckStatus(ctx context.Context, roomID string) (live.RoomStatus, error) {
	room, offline, _, err := p.fetchRoom(ctx, roomID)
	if err != nil {
		return live.RoomStatus{}, err
	}
	state := live.StateLive
	if offline {
		state = live.StateOffline
	}
	realID := room.IDStr
	if realID == "" {
		realID = strings.TrimSpace(roomID)
	}
	return live.RoomStatus{
		Platform:   live.PlatformDouyin,
		RoomID:     strings.TrimSpace(roomID),
		RealRoomID: realID,
		Title:      room.Title,
		Anchor:     room.Owner.Nickname,
		Cover:      firstString(room.Cover.URLList),
		Avatar:     firstString(room.Owner.AvatarThumb.URLList),
		State:      state,
		CheckedAt:  time.Now(),
	}, nil
}

type parsedStream struct {
	id    string
	label string
	flv   string
	hls   string
	codec string
}

var (
	sdkQualityOrder = []struct {
		key   string
		label string
	}{
		{"origin", "原画"},
		{"uhd", "蓝光"},
		{"hd", "超清"},
		{"sd", "高清"},
		{"ld", "标清"},
	}
	mapQualityOrder = []struct {
		key   string
		label string
	}{
		{"ORIGIN", "原画"},
		{"FULL_HD1", "蓝光"},
		{"HD1", "超清"},
		{"SD1", "高清"},
		{"SD2", "标清"},
	}
)

func isHEVCStream(codec, rawURL string) bool {
	c := strings.ToLower(codec)
	if strings.Contains(c, "265") || strings.Contains(c, "hevc") || strings.Contains(c, "hvc") || strings.Contains(c, "bytevc") {
		return true
	}
	u := strings.ToLower(rawURL)
	return strings.Contains(u, "codec=h265") || strings.Contains(u, "codec=hevc") || strings.Contains(u, "bytevc1")
}

func extractStreams(room rawRoom, supportsHEVC bool) []parsedStream {
	var all []parsedStream

	if sd := strings.TrimSpace(room.StreamURL.LiveCoreSDK.PullData.StreamData); sd != "" {
		var parsed struct {
			Data map[string]struct {
				Main struct {
					FLV       string `json:"flv"`
					HLS       string `json:"hls"`
					SDKParams string `json:"sdk_params"`
				} `json:"main"`
			} `json:"data"`
		}
		if err := json.Unmarshal([]byte(sd), &parsed); err == nil && len(parsed.Data) > 0 {
			for _, q := range sdkQualityOrder {
				item, ok := parsed.Data[q.key]
				if !ok {
					continue
				}
				flv := strings.TrimSpace(item.Main.FLV)
				hls := strings.TrimSpace(item.Main.HLS)
				if flv == "" && hls == "" {
					continue
				}
				codec := "h264"
				if item.Main.SDKParams != "" {
					var sp struct {
						VCodec string `json:"VCodec"`
					}
					if json.Unmarshal([]byte(item.Main.SDKParams), &sp) == nil && sp.VCodec != "" {
						codec = strings.ToLower(sp.VCodec)
					}
				}
				all = append(all, parsedStream{
					id:    q.key,
					label: q.label,
					flv:   flv,
					hls:   hls,
					codec: codec,
				})
			}
		}
	}

	if len(all) == 0 {
		for _, q := range mapQualityOrder {
			flv := strings.TrimSpace(room.StreamURL.FlvPullURL[q.key])
			hls := strings.TrimSpace(room.StreamURL.HlsPullURLMap[q.key])
			if flv == "" && hls == "" {
				continue
			}
			all = append(all, parsedStream{
				id:    strings.ToLower(q.key),
				label: q.label,
				flv:   flv,
				hls:   hls,
				codec: "h264",
			})
		}
	}

	if len(all) == 0 && strings.TrimSpace(room.StreamURL.HlsPullURL) != "" {
		all = append(all, parsedStream{
			id:    "default",
			label: "默认",
			hls:   strings.TrimSpace(room.StreamURL.HlsPullURL),
			codec: "h264",
		})
	}

	if supportsHEVC {
		return all
	}
	var filtered []parsedStream
	for _, s := range all {
		u := s.flv
		if u == "" {
			u = s.hls
		}
		if isHEVCStream(s.codec, u) {
			continue
		}
		filtered = append(filtered, s)
	}
	if len(filtered) > 0 {
		return filtered
	}
	return all
}

func (p *Provider) ResolveStream(ctx context.Context, req live.StreamRequest) (live.StreamPlan, error) {
	room, offline, secUID, err := p.fetchRoom(ctx, req.RoomID)
	if err != nil {
		return live.StreamPlan{}, err
	}
	headers := map[string]string{
		"Referer":    douyinReferer,
		"User-Agent": live.DesktopUA,
	}
	realID := room.IDStr
	if realID == "" {
		realID = strings.TrimSpace(req.RoomID)
	}
	plan := live.StreamPlan{
		Platform:   live.PlatformDouyin,
		RoomID:     strings.TrimSpace(req.RoomID),
		RealRoomID: realID,
		Title:      room.Title,
		Anchor:     room.Owner.Nickname,
		Referer:    douyinReferer,
		Headers:    headers,
	}
	if offline {
		plan.State = live.StateOffline
		return plan, nil
	}
	plan.State = live.StateLive

	streams := extractStreams(room, req.SupportsHEVC)
	if len(streams) == 0 && room.IDStr != "" {
		if reflow, rerr := p.fetchReflowRoom(ctx, room.IDStr, secUID); rerr == nil {
			streams = extractStreams(reflow, req.SupportsHEVC)
		}
	}
	if len(streams) == 0 {
		return live.StreamPlan{}, errors.New("douyin: no playable stream found")
	}

	selectedIdx := 0
	if strings.TrimSpace(req.QualityID) != "" {
		for i, st := range streams {
			if strings.EqualFold(st.id, req.QualityID) || st.label == req.QualityID {
				selectedIdx = i
				break
			}
		}
	} else if !req.AutoHighest && len(streams) > 1 {
		selectedIdx = 1
	}

	for i, st := range streams {
		plan.Qualities = append(plan.Qualities, live.Quality{
			ID:     st.id,
			Label:  st.label,
			Active: i == selectedIdx,
		})
	}

	sel := streams[selectedIdx]
	var lines []live.Line
	if sel.flv != "" {
		lines = append(lines, live.Line{
			ID:       "flv",
			Label:    "极速 FLV 主线",
			URL:      sel.flv,
			Protocol: "flv",
			Codec:    sel.codec,
			Headers:  headers,
		})
	}
	if sel.hls != "" {
		lines = append(lines, live.Line{
			ID:       "hls",
			Label:    "稳定 HLS 主线",
			URL:      sel.hls,
			Protocol: "hls",
			Codec:    sel.codec,
			Headers:  headers,
		})
	}

	activeLine := 0
	if req.LineID != "" {
		for i, l := range lines {
			if l.ID == req.LineID {
				activeLine = i
				break
			}
		}
	}
	if len(lines) > 0 {
		lines[activeLine].Active = true
	}

	plan.FlvURL = sel.flv
	plan.HlsURL = sel.hls
	if req.LineID != "" && len(lines) > 0 {
		if lines[activeLine].Protocol == "hls" {
			plan.HlsURL = lines[activeLine].URL
			plan.FlvURL = ""
		} else {
			plan.FlvURL = lines[activeLine].URL
		}
	}
	plan.Lines = lines
	return plan, nil
}

func (p *Provider) ConnectDanmaku(context.Context, string, func(live.DanmakuMsg)) error {
	return ErrDanmakuUnsupported
}
