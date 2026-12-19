package huya

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math/rand/v2"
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
	defaultMobileBaseURL  = "https://m.huya.com"
	defaultProfileAPIURL  = "https://mp.huya.com/cache.php"
	defaultDesktopBaseURL = "https://www.huya.com"
	defaultSearchAPIURL   = "https://search.cdn.huya.com/"
	defaultDanmakuWSURL   = "wss://cdnws.api.huya.com/"
	defaultWUPURL         = "https://wup.huya.com"
	huyaReferer           = "https://www.huya.com/"
	huyaMobileReferer     = "https://m.huya.com/"
	maxPageBytes          = 4 << 20
)

var cdnLabels = map[string]string{
	"AL":   "阿里主线",
	"TX":   "腾讯主线",
	"HW":   "华为线路",
	"HS":   "火山主线",
	"WS":   "网宿线路",
	"AL13": "阿里备线",
	"TX15": "腾讯备线",
	"HS24": "火山备线",
	"HY":   "虎牙自建",
}

func CdnLabel(cdnType string) string {
	if label, ok := cdnLabels[cdnType]; ok {
		return label
	}
	return cdnType
}

var (
	vanityRid1Re      = regexp.MustCompile(`"lProfileRoom"\s*:\s*(\d+)`)
	vanityRid2Re      = regexp.MustCompile(`"lp"\s*:\s*(\d+)`)
	vanityRid3Re      = regexp.MustCompile(`lProfileRoom["']?\s*[:=]\s*["']?(\d+)`)
	playerConfigObjRe = regexp.MustCompile(`\bhyPlayerConfig\s*=\s*\{[\s\S]*?\bstream\s*:\s*\{`)
)

var _ live.Provider = (*Provider)(nil)

type Provider struct {
	client     *http.Client
	cookieFunc func() string

	mobileBaseURL  string
	profileAPIURL  string
	desktopBaseURL string
	searchAPIURL   string
	wsURL          string
	wupURL         string

	heartbeatInterval time.Duration
	backoffBase       time.Duration
	nowFunc           func() time.Time
	randFunc          func() uint32

	ridMu    sync.RWMutex
	ridCache map[string]string
}

func NewProvider(client *http.Client, cookieFunc func() string) *Provider {
	if client == nil {
		client = &http.Client{Timeout: 8 * time.Second}
	}
	return &Provider{
		client:            client,
		cookieFunc:        cookieFunc,
		mobileBaseURL:     defaultMobileBaseURL,
		profileAPIURL:     defaultProfileAPIURL,
		desktopBaseURL:    defaultDesktopBaseURL,
		searchAPIURL:      defaultSearchAPIURL,
		wsURL:             defaultDanmakuWSURL,
		wupURL:            defaultWUPURL,
		heartbeatInterval: 55 * time.Second,
		backoffBase:       3 * time.Second,
		ridCache:          make(map[string]string),
	}
}

func (p *Provider) Platform() live.Platform {
	return live.PlatformHuya
}

func (p *Provider) now() time.Time {
	if p.nowFunc != nil {
		return p.nowFunc()
	}
	return time.Now()
}

func (p *Provider) randUint32() uint32 {
	if p.randFunc != nil {
		return p.randFunc()
	}
	return rand.Uint32()
}

func (p *Provider) ResolveNumericRID(ctx context.Context, roomID string) (string, error) {
	clean := strings.TrimSpace(roomID)
	if clean == "" {
		return "", errors.New("huya: empty room id")
	}
	if isDigits(clean) {
		return clean, nil
	}

	p.ridMu.RLock()
	cached, ok := p.ridCache[clean]
	p.ridMu.RUnlock()
	if ok {
		return cached, nil
	}

	pageURL := strings.TrimRight(p.mobileBaseURL, "/") + "/" + url.PathEscape(clean)
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, pageURL, nil)
	if err != nil {
		return clean, err
	}
	req.Header.Set("User-Agent", live.MobileUA)
	req.Header.Set("Referer", huyaMobileReferer)

	resp, err := p.client.Do(req)
	if err != nil {
		return clean, err
	}
	body, rerr := io.ReadAll(io.LimitReader(resp.Body, maxPageBytes))
	_ = resp.Body.Close()
	if rerr != nil {
		return clean, rerr
	}

	html := string(body)
	rid := firstNonEmpty(
		firstSubmatch(vanityRid1Re, html),
		firstSubmatch(vanityRid2Re, html),
		firstSubmatch(vanityRid3Re, html),
	)
	if rid != "" {
		p.ridMu.Lock()
		p.ridCache[clean] = rid
		p.ridMu.Unlock()
		return rid, nil
	}
	return clean, nil
}

type flexString string

func (s *flexString) UnmarshalJSON(data []byte) error {
	trimmed := bytes.TrimSpace(data)
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
		*s = ""
		return nil
	}
	if trimmed[0] == '"' {
		var str string
		if err := json.Unmarshal(trimmed, &str); err != nil {
			return err
		}
		*s = flexString(strings.TrimSpace(str))
		return nil
	}
	var num json.Number
	dec := json.NewDecoder(bytes.NewReader(trimmed))
	dec.UseNumber()
	if err := dec.Decode(&num); err == nil {
		*s = flexString(num.String())
		return nil
	}
	return nil
}

type huyaStreamInfo struct {
	CdnType      string `json:"sCdnType"`
	StreamName   string `json:"sStreamName"`
	FlvURL       string `json:"sFlvUrl"`
	FlvURLSuffix string `json:"sFlvUrlSuffix"`
	FlvAntiCode  string `json:"sFlvAntiCode"`
	HlsURL       string `json:"sHlsUrl"`
	HlsURLSuffix string `json:"sHlsUrlSuffix"`
	HlsAntiCode  string `json:"sHlsAntiCode"`
}

type huyaBitRate struct {
	BitRate     int    `json:"iBitRate"`
	DisplayName string `json:"sDisplayName"`
	CodecType   *int   `json:"iCodecType"`
	HEVCBitRate *int   `json:"iHEVCBitRate"`
}

type mobileRoomData struct {
	LiveStatus     string `json:"liveStatus"`
	RealLiveStatus string `json:"realLiveStatus"`
	ProfileInfo    struct {
		UID       flexString `json:"uid"`
		Nick      string     `json:"nick"`
		Avatar180 string     `json:"avatar180"`
	} `json:"profileInfo"`
	LiveData struct {
		UID          flexString `json:"uid"`
		Introduction string     `json:"introduction"`
		Nick         string     `json:"nick"`
		GameFullName string     `json:"gameFullName"`
		Screenshot   string     `json:"screenshot"`
	} `json:"liveData"`
	Stream struct {
		BaseSteamInfoList []huyaStreamInfo `json:"baseSteamInfoList"`
		Flv               struct {
			RateArray []huyaBitRate `json:"rateArray"`
		} `json:"flv"`
	} `json:"stream"`
}

func (p *Provider) fetchMobileRoom(ctx context.Context, numericRID string) (*mobileRoomData, error) {
	reqURL := p.profileAPIURL + "?m=Live&do=profileRoom&roomid=" + url.QueryEscape(numericRID)
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, reqURL, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("User-Agent", live.MobileUA)
	req.Header.Set("Referer", huyaMobileReferer)

	resp, err := p.client.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()

	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, fmt.Errorf("huya: mobile profile status %d", resp.StatusCode)
	}

	var envelope struct {
		Status  int             `json:"status"`
		Message string          `json:"message"`
		Data    json.RawMessage `json:"data"`
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, maxPageBytes)).Decode(&envelope); err != nil {
		return nil, err
	}
	raw := bytes.TrimSpace(envelope.Data)
	if len(raw) == 0 || raw[0] != '{' {
		return nil, nil
	}
	var data mobileRoomData
	if err := json.Unmarshal(raw, &data); err != nil {
		return nil, err
	}
	return &data, nil
}

func parseHuyaLiveState(d *mobileRoomData) live.LiveState {
	if d == nil {
		return live.StateUnknown
	}
	raw := strings.ToUpper(strings.TrimSpace(firstNonEmpty(d.LiveStatus, d.RealLiveStatus)))
	switch raw {
	case "ON":
		return live.StateLive
	case "REPLAY":
		return live.StateReplay
	default:
		return live.StateOffline
	}
}

func (p *Provider) CheckStatus(ctx context.Context, roomID string) (live.RoomStatus, error) {
	cleanID := strings.TrimSpace(roomID)
	if cleanID == "" {
		return live.RoomStatus{}, errors.New("huya: empty room id")
	}
	numericRID, err := p.ResolveNumericRID(ctx, cleanID)
	if err != nil && numericRID == "" {
		return live.RoomStatus{}, err
	}

	checkedAt := p.now()
	d, err := p.fetchMobileRoom(ctx, numericRID)
	if err != nil {
		return live.RoomStatus{
			Platform:   live.PlatformHuya,
			RoomID:     cleanID,
			RealRoomID: numericRID,
			State:      live.StateUnknown,
			CheckedAt:  checkedAt,
		}, err
	}
	if d == nil {
		return live.RoomStatus{
			Platform:   live.PlatformHuya,
			RoomID:     cleanID,
			RealRoomID: numericRID,
			State:      live.StateUnknown,
			CheckedAt:  checkedAt,
		}, nil
	}

	return live.RoomStatus{
		Platform:   live.PlatformHuya,
		RoomID:     cleanID,
		RealRoomID: numericRID,
		Title:      strings.TrimSpace(d.LiveData.Introduction),
		Anchor:     strings.TrimSpace(firstNonEmpty(d.ProfileInfo.Nick, d.LiveData.Nick)),
		Category:   strings.TrimSpace(d.LiveData.GameFullName),
		Cover:      strings.TrimSpace(d.LiveData.Screenshot),
		Avatar:     strings.TrimSpace(d.ProfileInfo.Avatar180),
		State:      parseHuyaLiveState(d),
		CheckedAt:  checkedAt,
	}, nil
}

type desktopStreamConfig struct {
	cdnList   []huyaStreamInfo
	rateArray []huyaBitRate
}

func extractDesktopStreamJSON(html string) (string, bool) {
	loc := playerConfigObjRe.FindStringIndex(html)
	if loc == nil || loc[1] == 0 {
		return "", false
	}
	start := loc[1] - 1
	depth := 0
	inString := false
	escaped := false
	for i := start; i < len(html); i++ {
		ch := html[i]
		if inString {
			if escaped {
				escaped = false
			} else if ch == '\\' {
				escaped = true
			} else if ch == '"' {
				inString = false
			}
			continue
		}
		switch ch {
		case '"':
			inString = true
		case '{':
			depth++
		case '}':
			depth--
			if depth == 0 {
				return html[start : i+1], true
			}
		}
	}
	return "", false
}

func (p *Provider) fetchDesktopStream(ctx context.Context, roomID string) *desktopStreamConfig {
	dctx, cancel := context.WithTimeout(ctx, 6*time.Second)
	defer cancel()

	pageURL := strings.TrimRight(p.desktopBaseURL, "/") + "/" + url.PathEscape(strings.TrimSpace(roomID))
	req, err := http.NewRequestWithContext(dctx, http.MethodGet, pageURL, nil)
	if err != nil {
		return nil
	}
	req.Header.Set("User-Agent", live.DesktopUA)
	req.Header.Set("Referer", huyaReferer)
	if p.cookieFunc != nil {
		if ck := strings.TrimSpace(p.cookieFunc()); ck != "" {
			req.Header.Set("Cookie", ck)
		}
	}

	resp, err := p.client.Do(req)
	if err != nil {
		return nil
	}
	body, rerr := io.ReadAll(io.LimitReader(resp.Body, maxPageBytes))
	_ = resp.Body.Close()
	if rerr != nil || resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil
	}

	rawJSON, ok := extractDesktopStreamJSON(string(body))
	if !ok {
		return nil
	}

	var parsed struct {
		Data []struct {
			GameStreamInfoList []huyaStreamInfo `json:"gameStreamInfoList"`
		} `json:"data"`
		MultiStreamInfo []huyaBitRate `json:"vMultiStreamInfo"`
	}
	if err := json.Unmarshal([]byte(rawJSON), &parsed); err != nil {
		return nil
	}
	if len(parsed.Data) == 0 {
		return nil
	}

	cdnList := filterValidCDNs(parsed.Data[0].GameStreamInfoList)
	rateArray := make([]huyaBitRate, 0, len(parsed.MultiStreamInfo))
	for _, r := range parsed.MultiStreamInfo {
		codecType := 0
		if r.CodecType != nil {
			codecType = *r.CodecType
		}
		if codecType == 0 && r.BitRate >= 0 {
			rateArray = append(rateArray, r)
		}
	}
	if len(cdnList) == 0 || len(rateArray) == 0 {
		return nil
	}
	return &desktopStreamConfig{
		cdnList:   cdnList,
		rateArray: rateArray,
	}
}

func filterValidCDNs(in []huyaStreamInfo) []huyaStreamInfo {
	out := make([]huyaStreamInfo, 0, len(in))
	for _, c := range in {
		if c.FlvURL != "" || c.HlsURL != "" {
			out = append(out, c)
		}
	}
	return out
}

func (p *Provider) ResolveStream(ctx context.Context, req live.StreamRequest) (live.StreamPlan, error) {
	cleanID := strings.TrimSpace(req.RoomID)
	if cleanID == "" {
		return live.StreamPlan{}, errors.New("huya: empty room id")
	}
	numericRID, err := p.ResolveNumericRID(ctx, cleanID)
	if err != nil && numericRID == "" {
		return live.StreamPlan{}, err
	}

	d, err := p.fetchMobileRoom(ctx, numericRID)
	if err != nil {
		return live.StreamPlan{}, err
	}

	var title, anchor, category string
	if d != nil {
		title = strings.TrimSpace(firstNonEmpty(d.LiveData.Introduction, d.ProfileInfo.Nick))
		anchor = strings.TrimSpace(firstNonEmpty(d.ProfileInfo.Nick, d.LiveData.Nick))
		category = strings.TrimSpace(d.LiveData.GameFullName)
	}

	headers := map[string]string{
		"Referer":    huyaReferer,
		"User-Agent": live.DesktopUA,
	}

	if d == nil || !strings.EqualFold(strings.TrimSpace(d.LiveStatus), "ON") {
		state := live.StateOffline
		if d != nil && strings.EqualFold(strings.TrimSpace(firstNonEmpty(d.LiveStatus, d.RealLiveStatus)), "REPLAY") {
			state = live.StateReplay
		}
		return live.StreamPlan{
			Platform:   live.PlatformHuya,
			RoomID:     cleanID,
			RealRoomID: numericRID,
			Title:      title,
			Anchor:     anchor,
			Category:   category,
			State:      state,
			Referer:    huyaReferer,
			Headers:    headers,
			Qualities:  []live.Quality{},
			Lines:      []live.Line{},
		}, nil
	}

	desktop := p.fetchDesktopStream(ctx, cleanID)
	var cdnList []huyaStreamInfo
	var rateArray []huyaBitRate
	if desktop != nil {
		cdnList = desktop.cdnList
		rateArray = desktop.rateArray
	} else {
		cdnList = filterValidCDNs(d.Stream.BaseSteamInfoList)
		rateArray = d.Stream.Flv.RateArray
	}
	if len(cdnList) == 0 {
		return live.StreamPlan{
			Platform:   live.PlatformHuya,
			RoomID:     cleanID,
			RealRoomID: numericRID,
			Title:      title,
			Anchor:     anchor,
			Category:   category,
			State:      live.StateLive,
			Referer:    huyaReferer,
			Headers:    headers,
		}, errors.New("huya: no stream cdn urls available")
	}

	originLabel := "原画"
	for _, r := range rateArray {
		if r.BitRate == 0 && strings.TrimSpace(r.DisplayName) != "" {
			originLabel = strings.TrimSpace(r.DisplayName)
			break
		}
	}

	rawQualities := make([]live.Quality, 0, len(rateArray)+1)
	seenQualities := map[string]struct{}{"0": {}}
	rawQualities = append(rawQualities, live.Quality{
		ID:      "0",
		Label:   originLabel,
		Bitrate: 0,
	})
	for _, r := range rateArray {
		id := strconv.Itoa(r.BitRate)
		if _, dup := seenQualities[id]; dup {
			continue
		}
		seenQualities[id] = struct{}{}
		label := strings.TrimSpace(r.DisplayName)
		if label == "" {
			label = fmt.Sprintf("%dK", r.BitRate)
		}
		rawQualities = append(rawQualities, live.Quality{
			ID:      id,
			Label:   label,
			Bitrate: r.BitRate,
		})
	}

	selectedQualityID := rawQualities[0].ID
	if req.QualityID != "" {
		if _, exists := seenQualities[req.QualityID]; exists {
			selectedQualityID = req.QualityID
		} else if !req.AutoHighest && len(rawQualities) > 1 {
			selectedQualityID = rawQualities[1].ID
		}
	} else if !req.AutoHighest && len(rawQualities) > 1 {
		selectedQualityID = rawQualities[1].ID
	}

	selectedCdn := cdnList[0]
	if req.LineID != "" {
		for _, c := range cdnList {
			if c.CdnType == req.LineID {
				selectedCdn = c
				break
			}
		}
	}

	hasHighBitrateTier := false
	var selectedRate *huyaBitRate
	for i := range rateArray {
		if rateArray[i].BitRate >= 4000 {
			hasHighBitrateTier = true
		}
		if selectedRate == nil && strconv.Itoa(rateArray[i].BitRate) == selectedQualityID {
			selectedRate = &rateArray[i]
		}
	}

	useHEVC := req.SupportsHEVC &&
		desktop != nil &&
		selectedRate != nil &&
		selectedRate.HEVCBitRate != nil &&
		*selectedRate.HEVCBitRate >= 0

	nowMs := p.now().UnixMilli()
	randOff := p.randUint32()

	buildURLs := func(c huyaStreamInfo) (flvURL, flvFallbackURL, hlsURL string) {
		effectiveName := c.StreamName
		if selectedQualityID == "0" && hasHighBitrateTier {
			effectiveName = strings.TrimSuffix(c.StreamName, "-imgplus")
		}

		var h264Flv string
		if c.FlvURL != "" {
			suffix := c.FlvURLSuffix
			if suffix == "" {
				suffix = "flv"
			}
			anti := BuildAnticode(effectiveName, c.FlvAntiCode, selectedQualityID, "264", nowMs, randOff)
			h264Flv = upgradeHTTPS(strings.TrimRight(c.FlvURL, "/")) + "/" + effectiveName + "." + suffix + "?" + anti
		}

		if useHEVC && c.FlvURL != "" {
			suffix := c.FlvURLSuffix
			if suffix == "" {
				suffix = "flv"
			}
			hevcRatio := strconv.Itoa(*selectedRate.HEVCBitRate)
			hevcAnti := BuildAnticode(c.StreamName, c.FlvAntiCode, hevcRatio, "265", nowMs, randOff)
			flvURL = upgradeHTTPS(strings.TrimRight(c.FlvURL, "/")) + "/" + c.StreamName + "." + suffix + "?" + hevcAnti
			flvFallbackURL = h264Flv
		} else {
			flvURL = h264Flv
		}

		if c.HlsURL != "" && c.HlsURLSuffix != "" && c.HlsAntiCode != "" {
			hlsAnti := BuildAnticode(effectiveName, c.HlsAntiCode, selectedQualityID, "264", nowMs, randOff)
			hlsURL = upgradeHTTPS(strings.TrimRight(c.HlsURL, "/")) + "/" + effectiveName + "." + c.HlsURLSuffix + "?" + hlsAnti
		}
		return flvURL, flvFallbackURL, hlsURL
	}

	flvURL, flvFallbackURL, hlsURL := buildURLs(selectedCdn)

	qualities := make([]live.Quality, len(rawQualities))
	for i, q := range rawQualities {
		q.Active = q.ID == selectedQualityID
		qualities[i] = q
	}

	codecName := "h264"
	if useHEVC {
		codecName = "hevc"
	}

	seenCDNs := make(map[string]struct{}, len(cdnList))
	lines := make([]live.Line, 0, len(cdnList))
	for _, c := range cdnList {
		if _, dup := seenCDNs[c.CdnType]; dup {
			continue
		}
		seenCDNs[c.CdnType] = struct{}{}
		lFlv, lFallback, _ := buildURLs(c)
		lines = append(lines, live.Line{
			ID:          c.CdnType,
			Label:       CdnLabel(c.CdnType),
			URL:         lFlv,
			FallbackURL: lFallback,
			Protocol:    "flv",
			Codec:       codecName,
			Headers:     headers,
			Active:      c.CdnType == selectedCdn.CdnType,
		})
	}

	return live.StreamPlan{
		Platform:       live.PlatformHuya,
		RoomID:         cleanID,
		RealRoomID:     numericRID,
		Title:          title,
		Anchor:         anchor,
		Category:       category,
		State:          live.StateLive,
		FlvURL:         flvURL,
		FlvFallbackURL: flvFallbackURL,
		HlsURL:         hlsURL,
		Referer:        huyaReferer,
		Headers:        headers,
		Qualities:      qualities,
		Lines:          lines,
	}, nil
}

func upgradeHTTPS(rawURL string) string {
	if strings.HasPrefix(rawURL, "http://") {
		return "https://" + rawURL[len("http://"):]
	}
	if strings.HasPrefix(rawURL, "HTTP://") {
		return "https://" + rawURL[len("HTTP://"):]
	}
	return rawURL
}

func isDigits(s string) bool {
	if s == "" {
		return false
	}
	for i := 0; i < len(s); i++ {
		if s[i] < '0' || s[i] > '9' {
			return false
		}
	}
	return true
}

func firstNonEmpty(vals ...string) string {
	for _, v := range vals {
		if strings.TrimSpace(v) != "" {
			return v
		}
	}
	return ""
}

func firstSubmatch(re *regexp.Regexp, s string) string {
	if m := re.FindStringSubmatch(s); len(m) > 1 {
		return m[1]
	}
	return ""
}
