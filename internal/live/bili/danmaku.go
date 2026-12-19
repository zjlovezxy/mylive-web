package bili

import (
	"bytes"
	"compress/zlib"
	"context"
	"crypto/md5"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
	"net/url"
	"path"
	"strconv"
	"strings"
	"time"

	"github.com/andybalholm/brotli"
	"github.com/coder/websocket"

	"mylive-web/internal/live"
)

const (
	spiURL       = "https://api.bilibili.com/x/frontend/finger/spi"
	navURL       = "https://api.bilibili.com/x/web-interface/nav"
	danmuInfoURL = "https://api.live.bilibili.com/xlive/web-room/v1/index/getDanmuInfo"

	liveHeaderLen = 16

	liveProtoJSON   uint16 = 0
	liveProtoInt    uint16 = 1
	liveProtoZlib   uint16 = 2
	liveProtoBrotli uint16 = 3

	liveOpHeartbeat      uint32 = 2
	liveOpHeartbeatReply uint32 = 3
	liveOpCommand        uint32 = 5
	liveOpAuth           uint32 = 7
	liveOpAuthReply      uint32 = 8

	liveMaxDecompressBytes = 4 << 20
	liveHeartbeatInterval  = 30 * time.Second
)

var (
	wbiMixinKeyEncTab = [...]int{
		46, 47, 18, 2, 53, 8, 23, 32, 15, 50, 10, 31, 58, 3, 45, 35,
		27, 43, 5, 49, 33, 9, 42, 19, 29, 28, 14, 39, 12, 38, 41, 13,
		37, 48, 7, 16, 24, 55, 40, 61, 26, 17, 0, 1, 60, 51, 30, 4,
		22, 25, 54, 21, 56, 59, 6, 63, 57, 62, 11, 36, 20, 34, 44, 52,
	}
	errLiveDecompressLimit = errors.New("bili live: decompressed payload exceeds 4 MiB limit")
)

type liveFrame struct {
	protoVer uint16
	op       uint32
	body     []byte
}

func encodeLivePacket(protoVer uint16, op uint32, body []byte) []byte {
	pkt := make([]byte, liveHeaderLen+len(body))
	binary.BigEndian.PutUint32(pkt[0:4], uint32(len(pkt)))
	binary.BigEndian.PutUint16(pkt[4:6], liveHeaderLen)
	binary.BigEndian.PutUint16(pkt[6:8], protoVer)
	binary.BigEndian.PutUint32(pkt[8:12], op)
	binary.BigEndian.PutUint32(pkt[12:16], 1)
	copy(pkt[liveHeaderLen:], body)
	return pkt
}

func readLiveBounded(r io.Reader, budget *int) ([]byte, error) {
	if *budget <= 0 {
		return nil, errLiveDecompressLimit
	}
	limit := *budget
	inflated, err := io.ReadAll(io.LimitReader(r, int64(limit)+1))
	if len(inflated) > limit {
		*budget = 0
		return nil, errLiveDecompressLimit
	}
	if err != nil {
		return nil, err
	}
	*budget -= len(inflated)
	return inflated, nil
}

func decodeLiveFrames(raw []byte) ([]liveFrame, error) {
	budget := liveMaxDecompressBytes
	return decodeLiveFramesDepth(raw, 0, &budget)
}

func decodeLiveFramesDepth(raw []byte, depth int, budget *int) ([]liveFrame, error) {
	if depth > 4 {
		return nil, errors.New("bili live: packet nesting too deep")
	}
	var out []liveFrame
	pos := 0
	for pos+liveHeaderLen <= len(raw) {
		pktLen := int(binary.BigEndian.Uint32(raw[pos : pos+4]))
		hdrLen := int(binary.BigEndian.Uint16(raw[pos+4 : pos+6]))
		protoVer := binary.BigEndian.Uint16(raw[pos+6 : pos+8])
		op := binary.BigEndian.Uint32(raw[pos+8 : pos+12])
		if pktLen < liveHeaderLen || hdrLen < liveHeaderLen || hdrLen > pktLen || pos+pktLen > len(raw) {
			break
		}
		body := raw[pos+hdrLen : pos+pktLen]
		pos += pktLen

		switch protoVer {
		case liveProtoZlib:
			zr, err := zlib.NewReader(bytes.NewReader(body))
			if err != nil {
				continue
			}
			inflated, rerr := readLiveBounded(zr, budget)
			_ = zr.Close()
			if errors.Is(rerr, errLiveDecompressLimit) {
				return nil, rerr
			}
			if rerr != nil {
				continue
			}
			nested, nerr := decodeLiveFramesDepth(inflated, depth+1, budget)
			if errors.Is(nerr, errLiveDecompressLimit) {
				return nil, nerr
			}
			out = append(out, nested...)
		case liveProtoBrotli:
			br := brotli.NewReader(bytes.NewReader(body))
			inflated, rerr := readLiveBounded(br, budget)
			if errors.Is(rerr, errLiveDecompressLimit) {
				return nil, rerr
			}
			if rerr != nil {
				continue
			}
			nested, nerr := decodeLiveFramesDepth(inflated, depth+1, budget)
			if errors.Is(nerr, errLiveDecompressLimit) {
				return nil, nerr
			}
			out = append(out, nested...)
		default:
			out = append(out, liveFrame{protoVer: protoVer, op: op, body: body})
		}
	}
	return out, nil
}

func (p *Provider) getWithCookie(ctx context.Context, rawURL, referer, cookie string) ([]byte, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, rawURL, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("User-Agent", live.DesktopUA)
	if referer != "" {
		req.Header.Set("Referer", referer)
	}
	if cookie != "" {
		req.Header.Set("Cookie", cookie)
	}
	req.Header.Set("Accept", "application/json, text/plain, */*")
	resp, err := p.hc.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("bilibili: HTTP %d", resp.StatusCode)
	}
	return io.ReadAll(io.LimitReader(resp.Body, maxBodyBytes))
}

func (p *Provider) fetchBuvid3(ctx context.Context) (string, error) {
	body, err := p.getWithCookie(ctx, spiURL, "https://www.bilibili.com/", "")
	if err != nil {
		return "", err
	}
	var resp struct {
		Code int `json:"code"`
		Data struct {
			B3 string `json:"b_3"`
		} `json:"data"`
	}
	if err := json.Unmarshal(body, &resp); err != nil {
		return "", err
	}
	if resp.Data.B3 == "" {
		return "", errors.New("bilibili: empty buvid3")
	}
	return strings.TrimSpace(resp.Data.B3), nil
}

func extractWBIStem(rawURL string) string {
	u, err := url.Parse(rawURL)
	if err != nil {
		return ""
	}
	base := path.Base(u.Path)
	if dot := strings.LastIndexByte(base, '.'); dot > 0 {
		return base[:dot]
	}
	return base
}

func getMixinKey(orig string) string {
	var b strings.Builder
	b.Grow(32)
	for _, idx := range wbiMixinKeyEncTab {
		if idx < len(orig) {
			b.WriteByte(orig[idx])
			if b.Len() == 32 {
				break
			}
		}
	}
	return b.String()
}

func filterWBIValue(s string) string {
	var b strings.Builder
	b.Grow(len(s))
	for i := 0; i < len(s); i++ {
		switch s[i] {
		case '!', '\'', '(', ')', '*':
			continue
		default:
			b.WriteByte(s[i])
		}
	}
	return b.String()
}

func (p *Provider) fetchWBIKeys(ctx context.Context, buvid3 string) (string, error) {
	cookie := ""
	if buvid3 != "" {
		cookie = "buvid3=" + buvid3
	}
	body, err := p.getWithCookie(ctx, navURL, "https://www.bilibili.com/", cookie)
	if err != nil {
		return "", err
	}
	var resp struct {
		Data struct {
			WBIImg struct {
				ImgURL string `json:"img_url"`
				SubURL string `json:"sub_url"`
			} `json:"wbi_img"`
		} `json:"data"`
	}
	if err := json.Unmarshal(body, &resp); err != nil {
		return "", err
	}
	imgKey := extractWBIStem(resp.Data.WBIImg.ImgURL)
	subKey := extractWBIStem(resp.Data.WBIImg.SubURL)
	if imgKey == "" || subKey == "" {
		return "", errors.New("bilibili: missing wbi keys")
	}
	return getMixinKey(imgKey + subKey), nil
}

func signWBI(params url.Values, mixinKey string) string {
	clean := url.Values{}
	for k, vals := range params {
		if len(vals) > 0 {
			clean.Set(k, filterWBIValue(vals[0]))
		}
	}
	clean.Set("wts", strconv.FormatInt(time.Now().Unix(), 10))
	encoded := clean.Encode()
	// url.Values.Encode encodes keys sorted alphabetically.
	sum := md5.Sum([]byte(encoded + mixinKey))
	return encoded + "&w_rid=" + hex.EncodeToString(sum[:])
}

type danmuHost struct {
	Host    string `json:"host"`
	WSSPort int    `json:"wss_port"`
}

func (p *Provider) fetchDanmuInfo(ctx context.Context, realRoomID int64, buvid3 string) (string, []danmuHost, error) {
	mixinKey, err := p.fetchWBIKeys(ctx, buvid3)
	if err != nil {
		return "", nil, err
	}
	params := url.Values{}
	params.Set("id", strconv.FormatInt(realRoomID, 10))
	params.Set("type", "0")
	params.Set("web_location", "444.8")
	signedQuery := signWBI(params, mixinKey)

	ref := fmt.Sprintf("https://live.bilibili.com/%d", realRoomID)
	cookie := ""
	if buvid3 != "" {
		cookie = "buvid3=" + buvid3
	}
	body, err := p.getWithCookie(ctx, danmuInfoURL+"?"+signedQuery, ref, cookie)
	if err != nil {
		return "", nil, err
	}
	var resp struct {
		Code    int    `json:"code"`
		Message string `json:"message"`
		Data    struct {
			Token    string      `json:"token"`
			HostList []danmuHost `json:"host_list"`
		} `json:"data"`
	}
	if err := json.Unmarshal(body, &resp); err != nil {
		return "", nil, err
	}
	if resp.Code != 0 {
		msg := resp.Message
		if msg == "" {
			msg = fmt.Sprintf("code %d", resp.Code)
		}
		return "", nil, fmt.Errorf("bilibili getDanmuInfo: %s", msg)
	}
	hosts := resp.Data.HostList
	if len(hosts) == 0 {
		hosts = []danmuHost{{Host: "broadcastlv.chat.bilibili.com", WSSPort: 443}}
	}
	return strings.TrimSpace(resp.Data.Token), hosts, nil
}

func parseBiliCommand(body []byte) (live.DanmakuMsg, bool) {
	var head struct {
		Cmd  string            `json:"cmd"`
		Info []json.RawMessage `json:"info"`
		Data json.RawMessage   `json:"data"`
	}
	if err := json.Unmarshal(body, &head); err != nil {
		return live.DanmakuMsg{}, false
	}

	if head.Cmd == "DANMU_MSG" || strings.HasPrefix(head.Cmd, "DANMU_MSG:") {
		if len(head.Info) < 3 {
			return live.DanmakuMsg{}, false
		}
		var text string
		if json.Unmarshal(head.Info[1], &text) != nil {
			return live.DanmakuMsg{}, false
		}
		text = strings.TrimSpace(text)
		if text == "" {
			return live.DanmakuMsg{}, false
		}
		var user string
		var uArr []json.RawMessage
		if json.Unmarshal(head.Info[2], &uArr) == nil && len(uArr) >= 2 {
			_ = json.Unmarshal(uArr[1], &user)
		}
		var color uint32 = 0xFFFFFF
		var metaArr []json.RawMessage
		if json.Unmarshal(head.Info[0], &metaArr) == nil && len(metaArr) >= 4 {
			var c uint32
			if json.Unmarshal(metaArr[3], &c) == nil && c > 0 {
				color = c & 0xFFFFFF
			}
		}
		return live.DanmakuMsg{
			Platform: live.PlatformBili,
			User:     strings.TrimSpace(user),
			Text:     text,
			Color:    color,
			At:       time.Now(),
		}, true
	}

	if head.Cmd == "SUPER_CHAT_MESSAGE" || head.Cmd == "SUPER_CHAT_MESSAGE_JPN" {
		var d struct {
			ID       json.RawMessage `json:"id"`
			Message  string          `json:"message"`
			Price    float64         `json:"price"`
			UserInfo struct {
				Uname string `json:"uname"`
			} `json:"user_info"`
		}
		if json.Unmarshal(head.Data, &d) != nil || strings.TrimSpace(d.Message) == "" {
			return live.DanmakuMsg{}, false
		}
		return live.DanmakuMsg{
			ID:        "bili-sc-" + strings.Trim(string(d.ID), `"`),
			Platform:  live.PlatformBili,
			User:      strings.TrimSpace(d.UserInfo.Uname),
			Text:      strings.TrimSpace(d.Message),
			SuperChat: true,
			PriceCNY:  d.Price,
			At:        time.Now(),
		}, true
	}

	return live.DanmakuMsg{}, false
}

func biliAuthReplyOK(body []byte) bool {
	b := bytes.TrimSpace(body)
	if len(b) == 0 {
		return true
	}
	var reply struct {
		Code int `json:"code"`
	}
	if json.Unmarshal(b, &reply) != nil {
		return true
	}
	return reply.Code == 0
}

func biliReconnectDelay(attempt int) time.Duration {
	if attempt < 0 {
		attempt = 0
	}
	d := float64(3*time.Second) * math.Pow(1.6, float64(attempt))
	if d >= float64(30*time.Second) || math.IsNaN(d) || math.IsInf(d, 0) {
		return 30 * time.Second
	}
	return time.Duration(math.Round(d))
}

func (p *Provider) connectDanmakuOnce(ctx context.Context, realRoomID int64, buvid3 string, onMsg func(live.DanmakuMsg)) error {
	token, hosts, err := p.fetchDanmuInfo(ctx, realRoomID, buvid3)
	if err != nil {
		return err
	}

	var conn *websocket.Conn
	var dialErr error
	headers := http.Header{}
	headers.Set("User-Agent", live.DesktopUA)
	headers.Set("Origin", "https://live.bilibili.com")

	for _, h := range hosts {
		port := h.WSSPort
		if port <= 0 {
			port = 443
		}
		wsURL := fmt.Sprintf("wss://%s:%d/sub", h.Host, port)
		dctx, cancel := context.WithTimeout(ctx, 8*time.Second)
		conn, _, dialErr = websocket.Dial(dctx, wsURL, &websocket.DialOptions{HTTPHeader: headers})
		cancel()
		if dialErr == nil {
			break
		}
	}
	if conn == nil {
		if dialErr != nil {
			return dialErr
		}
		return errors.New("bilibili: no reachable danmaku host")
	}
	defer conn.CloseNow()
	conn.SetReadLimit(liveMaxDecompressBytes)

	authPayload, _ := json.Marshal(map[string]any{
		"uid":      0,
		"roomid":   realRoomID,
		"protover": 3,
		"buvid":    buvid3,
		"platform": "web",
		"type":     2,
		"key":      token,
	})
	wctx, wcancel := context.WithTimeout(ctx, 6*time.Second)
	err = conn.Write(wctx, websocket.MessageBinary, encodeLivePacket(liveProtoInt, liveOpAuth, authPayload))
	wcancel()
	if err != nil {
		return err
	}

	// Wait for auth reply before starting heartbeat & marking online.
	actx, acancel := context.WithTimeout(ctx, 8*time.Second)
	_, rawAuth, err := conn.Read(actx)
	acancel()
	if err != nil {
		return err
	}
	if frames, ferr := decodeLiveFrames(rawAuth); ferr == nil {
		for _, f := range frames {
			if f.op == liveOpAuthReply && !biliAuthReplyOK(f.body) {
				return fmt.Errorf("bilibili danmaku auth rejected: %s", string(f.body))
			}
		}
	}

	live.NotifyDanmakuStatus(ctx, true, nil)

	// Start 30s heartbeat goroutine.
	hbCtx, hbCancel := context.WithCancel(ctx)
	defer hbCancel()
	hbDone := make(chan struct{})
	go func() {
		defer close(hbDone)
		ticker := time.NewTicker(liveHeartbeatInterval)
		defer ticker.Stop()
		sendHB := func() error {
			hctx, cancel := context.WithTimeout(hbCtx, 5*time.Second)
			defer cancel()
			return conn.Write(hctx, websocket.MessageBinary, encodeLivePacket(liveProtoInt, liveOpHeartbeat, []byte("[object Object]")))
		}
		_ = sendHB()
		for {
			select {
			case <-hbCtx.Done():
				return
			case <-ticker.C:
				if err := sendHB(); err != nil {
					return
				}
			}
		}
	}()
	defer func() {
		hbCancel()
		<-hbDone
	}()

	var seq uint64
	for {
		_, data, err := conn.Read(ctx)
		if err != nil {
			return err
		}
		frames, ferr := decodeLiveFrames(data)
		if ferr != nil {
			continue
		}
		for _, f := range frames {
			if f.op != liveOpCommand {
				continue
			}
			msg, ok := parseBiliCommand(f.body)
			if !ok {
				continue
			}
			if msg.ID == "" {
				seq++
				msg.ID = fmt.Sprintf("bili-%d", seq)
			}
			if onMsg != nil {
				onMsg(msg)
			}
		}
	}
}

func (p *Provider) ConnectDanmaku(ctx context.Context, roomID string, onMsg func(live.DanmakuMsg)) error {
	info, err := p.fetchRoomInfo(ctx, roomID)
	if err != nil {
		return err
	}
	realRoomID := info.Data.RoomID
	if realRoomID <= 0 {
		parsed, perr := strconv.ParseInt(strings.TrimSpace(roomID), 10, 64)
		if perr != nil || parsed <= 0 {
			return errors.New("bilibili: invalid room id")
		}
		realRoomID = parsed
	}

	buvid3, _ := p.fetchBuvid3(ctx)

	attempt := 0
	for {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		err := p.connectDanmakuOnce(ctx, realRoomID, buvid3, onMsg)
		if ctx.Err() != nil {
			return ctx.Err()
		}
		live.NotifyDanmakuStatus(ctx, false, err)
		delay := biliReconnectDelay(attempt)
		attempt++
		t := time.NewTimer(delay)
		select {
		case <-ctx.Done():
			t.Stop()
			return ctx.Err()
		case <-t.C:
		}
	}
}
