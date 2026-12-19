package bili

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"time"

	"mylive-web/internal/live"
)

const (
	roomInfoURL   = "https://api.live.bilibili.com/room/v1/Room/get_info"
	masterInfoURL = "https://api.live.bilibili.com/live_user/v1/Master/info"
	playInfoURL   = "https://api.live.bilibili.com/xlive/web-room/v2/index/getRoomPlayInfo"
	searchURL     = "https://api.bilibili.com/x/web-interface/search/type"
	biliReferer   = "https://live.bilibili.com/"
	maxBodyBytes  = 4 << 20
)

var (
	reHTMLTag = regexp.MustCompile(`<[^>]+>`)
	// ErrDanmakuUnsupported indicates anonymous Bilibili danmaku is disabled.
	ErrDanmakuUnsupported = errors.New("bilibili danmaku requires login/buvid")
)

type Provider struct {
	hc *http.Client
}

var _ live.Provider = (*Provider)(nil)

func NewProvider(hc *http.Client) *Provider {
	if hc == nil {
		hc = &http.Client{Timeout: 10 * time.Second}
	}
	return &Provider{hc: hc}
}

func (p *Provider) Platform() live.Platform { return live.PlatformBili }

func (p *Provider) getJSON(ctx context.Context, rawURL string, out any) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, rawURL, nil)
	if err != nil {
		return err
	}
	req.Header.Set("User-Agent", live.DesktopUA)
	req.Header.Set("Referer", biliReferer)
	req.Header.Set("Accept", "application/json, text/plain, */*")
	resp, err := p.hc.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("bilibili: HTTP %d", resp.StatusCode)
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, maxBodyBytes))
	if err != nil {
		return err
	}
	return json.Unmarshal(body, out)
}

type roomInfoResp struct {
	Code    int    `json:"code"`
	Message string `json:"message"`
	Data    struct {
		UID        int64  `json:"uid"`
		RoomID     int64  `json:"room_id"`
		ShortID    int64  `json:"short_id"`
		LiveStatus int    `json:"live_status"`
		Title      string `json:"title"`
		AreaName   string `json:"area_name"`
		UserCover  string `json:"user_cover"`
		Keyframe   string `json:"keyframe"`
	} `json:"data"`
}

type masterInfoResp struct {
	Code int `json:"code"`
	Data struct {
		Info struct {
			Uname string `json:"uname"`
			Face  string `json:"face"`
		} `json:"info"`
	} `json:"data"`
}

func (p *Provider) fetchRoomInfo(ctx context.Context, roomID string) (roomInfoResp, error) {
	var out roomInfoResp
	u := roomInfoURL + "?room_id=" + url.QueryEscape(strings.TrimSpace(roomID))
	if err := p.getJSON(ctx, u, &out); err != nil {
		return out, err
	}
	if out.Code != 0 {
		msg := out.Message
		if msg == "" {
			msg = fmt.Sprintf("code %d", out.Code)
		}
		return out, fmt.Errorf("bilibili: %s", msg)
	}
	return out, nil
}

func (p *Provider) fetchMasterInfo(ctx context.Context, uid int64) (uname, avatar string) {
	if uid <= 0 {
		return "", ""
	}
	var out masterInfoResp
	u := masterInfoURL + "?uid=" + strconv.FormatInt(uid, 10)
	if err := p.getJSON(ctx, u, &out); err != nil || out.Code != 0 {
		return "", ""
	}
	return out.Data.Info.Uname, ensureHTTPS(out.Data.Info.Face)
}

func mapLiveState(status int) live.LiveState {
	switch status {
	case 1:
		return live.StateLive
	case 2:
		return live.StateReplay
	default:
		return live.StateOffline
	}
}

func ensureHTTPS(s string) string {
	s = strings.TrimSpace(s)
	if strings.HasPrefix(s, "//") {
		return "https:" + s
	}
	return s
}

func (p *Provider) CheckStatus(ctx context.Context, roomID string) (live.RoomStatus, error) {
	info, err := p.fetchRoomInfo(ctx, roomID)
	if err != nil {
		return live.RoomStatus{}, err
	}
	anchor, avatar := p.fetchMasterInfo(ctx, info.Data.UID)
	cover := ensureHTTPS(info.Data.UserCover)
	if cover == "" {
		cover = ensureHTTPS(info.Data.Keyframe)
	}
	realID := strconv.FormatInt(info.Data.RoomID, 10)
	if info.Data.RoomID <= 0 {
		realID = strings.TrimSpace(roomID)
	}
	return live.RoomStatus{
		Platform:   live.PlatformBili,
		RoomID:     strings.TrimSpace(roomID),
		RealRoomID: realID,
		Title:      info.Data.Title,
		Anchor:     anchor,
		Category:   info.Data.AreaName,
		Cover:      cover,
		Avatar:     avatar,
		State:      mapLiveState(info.Data.LiveStatus),
		CheckedAt:  time.Now(),
	}, nil
}

type playInfoResp struct {
	Code    int    `json:"code"`
	Message string `json:"message"`
	Data    struct {
		RoomID     int64 `json:"room_id"`
		LiveStatus int   `json:"live_status"`
		PlayURL    struct {
			PlayURL struct {
				GQnDesc []struct {
					Qn   int    `json:"qn"`
					Desc string `json:"desc"`
				} `json:"g_qn_desc"`
				Stream []struct {
					ProtocolName string `json:"protocol_name"`
					Format       []struct {
						FormatName string `json:"format_name"`
						Codec      []struct {
							CodecName string `json:"codec_name"`
							CurrentQn int    `json:"current_qn"`
							AcceptQn  []int  `json:"accept_qn"`
							BaseURL   string `json:"base_url"`
							URLInfo   []struct {
								Host      string `json:"host"`
								Extra     string `json:"extra"`
								StreamTTL int    `json:"stream_ttl"`
							} `json:"url_info"`
						} `json:"codec"`
					} `json:"format"`
				} `json:"stream"`
			} `json:"playurl"`
		} `json:"playurl_info"`
	} `json:"data"`
}

func (p *Provider) ResolveStream(ctx context.Context, req live.StreamRequest) (live.StreamPlan, error) {
	status, err := p.CheckStatus(ctx, req.RoomID)
	if err != nil {
		return live.StreamPlan{}, err
	}
	headers := map[string]string{
		"Referer":    biliReferer,
		"User-Agent": live.DesktopUA,
	}
	plan := live.StreamPlan{
		Platform:   live.PlatformBili,
		RoomID:     status.RoomID,
		RealRoomID: status.RealRoomID,
		Title:      status.Title,
		Anchor:     status.Anchor,
		Category:   status.Category,
		State:      status.State,
		Referer:    biliReferer,
		Headers:    headers,
	}
	if status.State != live.StateLive {
		return plan, nil
	}

	qn := "10000"
	if strings.TrimSpace(req.QualityID) != "" {
		qn = strings.TrimSpace(req.QualityID)
	}
	q := url.Values{}
	q.Set("room_id", status.RealRoomID)
	q.Set("protocol", "0,1")
	q.Set("format", "0,1,2")
	q.Set("codec", "0")
	q.Set("qn", qn)
	q.Set("platform", "web")
	q.Set("ptype", "8")

	var pi playInfoResp
	if err := p.getJSON(ctx, playInfoURL+"?"+q.Encode(), &pi); err != nil {
		return live.StreamPlan{}, err
	}
	if pi.Code != 0 {
		msg := pi.Message
		if msg == "" {
			msg = fmt.Sprintf("code %d", pi.Code)
		}
		return live.StreamPlan{}, fmt.Errorf("bilibili playinfo: %s", msg)
	}

	qnDesc := map[int]string{}
	for _, d := range pi.Data.PlayURL.PlayURL.GQnDesc {
		qnDesc[d.Qn] = d.Desc
	}

	acceptSet := map[int]bool{}
	currentQn := 0
	var lines []live.Line
	flvURL := ""
	flvFallback := ""
	hlsURL := ""

	for _, st := range pi.Data.PlayURL.PlayURL.Stream {
		for _, fm := range st.Format {
			for _, cd := range fm.Codec {
				if currentQn == 0 && cd.CurrentQn > 0 {
					currentQn = cd.CurrentQn
				}
				for _, aq := range cd.AcceptQn {
					acceptSet[aq] = true
				}
				if !req.SupportsHEVC && strings.EqualFold(cd.CodecName, "hevc") {
					continue
				}
				if cd.CodecName != "" && !strings.EqualFold(cd.CodecName, "avc") && !req.SupportsHEVC {
					continue
				}
				for i, ui := range cd.URLInfo {
					if ui.Host == "" || cd.BaseURL == "" {
						continue
					}
					fullURL := ui.Host + cd.BaseURL + ui.Extra
					proto := "flv"
					labelPrefix := "FLV"
					if fm.FormatName == "ts" || fm.FormatName == "fmp4" || st.ProtocolName == "http_hls" {
						proto = "hls"
						if fm.FormatName == "fmp4" {
							labelPrefix = "HLS-fMP4"
						} else {
							labelPrefix = "HLS-TS"
						}
					}
					lineID := fmt.Sprintf("%s-%s-%d", st.ProtocolName, fm.FormatName, i)
					label := fmt.Sprintf("%s 线路 %d", labelPrefix, i+1)
					lines = append(lines, live.Line{
						ID:       lineID,
						Label:    label,
						URL:      fullURL,
						Protocol: proto,
						Codec:    cd.CodecName,
						Headers:  headers,
					})
					if proto == "flv" {
						if flvURL == "" {
							flvURL = fullURL
						} else if flvFallback == "" {
							flvFallback = fullURL
						}
					} else if proto == "hls" && hlsURL == "" {
						hlsURL = fullURL
					}
				}
			}
		}
	}

	if len(lines) == 0 {
		return live.StreamPlan{}, errors.New("bilibili: no playable H.264 stream found")
	}

	activeIdx := 0
	if req.LineID != "" {
		for i, l := range lines {
			if l.ID == req.LineID {
				activeIdx = i
				break
			}
		}
	}
	lines[activeIdx].Active = true
	if req.LineID != "" {
		picked := lines[activeIdx]
		if picked.Protocol == "flv" {
			flvURL = picked.URL
		} else {
			hlsURL = picked.URL
			flvURL = ""
		}
	}

	// Build quality list ordered from highest to lowest.
	for _, d := range pi.Data.PlayURL.PlayURL.GQnDesc {
		if len(acceptSet) > 0 && !acceptSet[d.Qn] {
			continue
		}
		id := strconv.Itoa(d.Qn)
		label := d.Desc
		if label == "" {
			label = id
		}
		plan.Qualities = append(plan.Qualities, live.Quality{
			ID:     id,
			Label:  label,
			Active: d.Qn == currentQn || (req.QualityID != "" && id == req.QualityID),
		})
	}
	if len(plan.Qualities) == 0 {
		for qnVal := range acceptSet {
			id := strconv.Itoa(qnVal)
			label := qnDesc[qnVal]
			if label == "" {
				label = id
			}
			plan.Qualities = append(plan.Qualities, live.Quality{
				ID:     id,
				Label:  label,
				Active: qnVal == currentQn,
			})
		}
	}

	plan.FlvURL = flvURL
	plan.FlvFallbackURL = flvFallback
	plan.HlsURL = hlsURL
	plan.Lines = lines
	return plan, nil
}

type searchResp struct {
	Code    int    `json:"code"`
	Message string `json:"message"`
	Data    struct {
		Result []struct {
			RoomID     int64  `json:"roomid"`
			Title      string `json:"title"`
			Uname      string `json:"uname"`
			CateName   string `json:"cate_name"`
			Cover      string `json:"user_cover"`
			Uface      string `json:"uface"`
			Online     int64  `json:"online"`
			LiveStatus int    `json:"live_status"`
		} `json:"result"`
	} `json:"data"`
}

func (p *Provider) SearchRooms(ctx context.Context, keyword string, limit int) ([]live.SearchRoom, error) {
	keyword = strings.TrimSpace(keyword)
	if keyword == "" {
		return nil, nil
	}
	if limit <= 0 {
		limit = 12
	}
	u := searchURL + "?search_type=live_room&page=1&keyword=" + url.QueryEscape(keyword)
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("User-Agent", live.DesktopUA)
	req.Header.Set("Referer", "https://search.bilibili.com/")
	req.Header.Set("Accept", "application/json, text/plain, */*")
	// Provide a minimal deterministic buvid3 cookie so Bilibili search is less likely to return -412.
	req.Header.Set("Cookie", "buvid3=00000000-0000-0000-0000-000000000000infoc;")
	resp, err := p.hc.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("bilibili search: HTTP %d", resp.StatusCode)
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, maxBodyBytes))
	if err != nil {
		return nil, err
	}
	var sr searchResp
	if err := json.Unmarshal(body, &sr); err != nil {
		return nil, err
	}
	if sr.Code != 0 {
		// Gracefully degrade when Bilibili anti-bot returns -412 or empty.
		return nil, nil
	}
	out := make([]live.SearchRoom, 0, min(len(sr.Data.Result), limit))
	for _, item := range sr.Data.Result {
		if item.RoomID <= 0 {
			continue
		}
		state := live.StateOffline
		if item.LiveStatus == 1 {
			state = live.StateLive
		}
		onlineText := ""
		if item.Online >= 10000 {
			onlineText = fmt.Sprintf("%.1f万", float64(item.Online)/10000)
		} else if item.Online > 0 {
			onlineText = strconv.FormatInt(item.Online, 10)
		}
		out = append(out, live.SearchRoom{
			Platform:   live.PlatformBili,
			RoomID:     strconv.FormatInt(item.RoomID, 10),
			Title:      strings.TrimSpace(reHTMLTag.ReplaceAllString(item.Title, "")),
			Anchor:     strings.TrimSpace(reHTMLTag.ReplaceAllString(item.Uname, "")),
			Category:   strings.TrimSpace(item.CateName),
			Cover:      ensureHTTPS(item.Cover),
			Avatar:     ensureHTTPS(item.Uface),
			Online:     item.Online,
			OnlineText: onlineText,
			State:      state,
		})
		if len(out) >= limit {
			break
		}
	}
	return out, nil
}
