package huya

import (
	"context"
	"encoding/binary"
	"errors"
	"net/http"
	"strconv"
	"strings"
	"sync/atomic"
	"time"

	"github.com/coder/websocket"

	"mylive-web/internal/live"
)

// The Huya web socket commands a send speaks (HUYA.EWebSocketCommandType).
const (
	wsCmdWupReq          = 3
	wsCmdWupRsp          = 4
	wsCmdVerifyCookieReq = 10
	wsCmdVerifyCookieRsp = 11
)

const (
	chatSendTimeout = 12 * time.Second
	chatHuyaUA      = "webh5&2106011457&websocket"
	chatAppSrc      = "HUYA&ZH&2052"
)

var chatRequestID atomic.Int32

// chatAuth is what a Huya send needs from the saved www.huya.com cookies:
// the account's uid and the whole cookie, which the socket verifies.
type chatAuth struct {
	uid    int64
	guid   string
	cookie string
}

func parseChatAuth(cookie string) (chatAuth, bool) {
	a := chatAuth{cookie: strings.TrimSpace(cookie)}
	var signed bool
	for part := range strings.SplitSeq(cookie, ";") {
		k, v, ok := strings.Cut(strings.TrimSpace(part), "=")
		if !ok {
			continue
		}
		v = strings.Trim(strings.TrimSpace(v), `"`)
		switch strings.TrimSpace(k) {
		case "yyuid", "udb_uid":
			if n, err := strconv.ParseInt(v, 10, 64); err == nil && n > 0 && a.uid == 0 {
				a.uid = n
			}
		case "udb_passdata", "udb_biztoken", "udb_l", "udb_n":
			signed = signed || v != ""
		case "guid":
			a.guid = v
		}
	}
	return a, a.uid > 0 && signed
}

// CanChat reports whether the saved cookies carry the login a send needs.
func (p *Provider) CanChat() bool {
	if p.cookieFunc == nil {
		return false
	}
	_, ok := parseChatAuth(p.cookieFunc())
	return ok
}

// Tars writing beyond tars.go's scalars: structs, lists and maps.

func tarsWriteStruct(dst []byte, tag byte, body []byte) []byte {
	dst = TarsWriteHead(dst, 10, tag)
	dst = append(dst, body...)
	return TarsWriteHead(dst, 11, 0)
}

func tarsWriteStructList(dst []byte, tag byte, items ...[]byte) []byte {
	dst = TarsWriteHead(dst, 9, tag)
	dst = TarsWriteInt(dst, 0, int64(len(items)))
	for _, it := range items {
		dst = tarsWriteStruct(dst, 0, it)
	}
	return dst
}

func tarsWriteBytesMap(dst []byte, tag byte, key string, val []byte) []byte {
	dst = TarsWriteHead(dst, 8, tag)
	dst = TarsWriteInt(dst, 0, 1)
	dst = TarsWriteStr(dst, 0, key)
	return TarsWriteBytes(dst, 1, val)
}

func tarsWriteEmptyMap(dst []byte, tag byte) []byte {
	dst = TarsWriteHead(dst, 8, tag)
	return TarsWriteInt(dst, 0, 0)
}

func wsCommand(cmd int64, data []byte) []byte {
	out := TarsWriteInt(nil, 0, cmd)
	return TarsWriteBytes(out, 1, data)
}

// encodeVerifyCookie is the socket's login: WSVerifyCookieReq.
func encodeVerifyCookie(a chatAuth) []byte {
	var req []byte
	req = TarsWriteInt(req, 0, a.uid)
	req = TarsWriteStr(req, 1, chatHuyaUA)
	req = TarsWriteStr(req, 2, a.cookie)
	req = TarsWriteStr(req, 3, a.guid)
	req = TarsWriteInt(req, 4, 0)
	req = TarsWriteStr(req, 5, chatAppSrc)
	return wsCommand(wsCmdVerifyCookieReq, req)
}

// encodeSendMessage is liveui.sendMessage(SendMessageReq) wrapped in a WUP
// (Tars RequestPacket, version 3) request command. lTid, lSid and lPid all
// name the presenter, as the web page sends them.
func encodeSendMessage(a chatAuth, presenter int64, text string, reqID int32) []byte {
	var user []byte
	user = TarsWriteInt(user, 0, a.uid)
	user = TarsWriteStr(user, 1, a.guid)
	user = TarsWriteStr(user, 2, "")
	user = TarsWriteStr(user, 3, chatHuyaUA)
	user = TarsWriteStr(user, 4, a.cookie)
	user = TarsWriteInt(user, 5, 0)
	user = TarsWriteStr(user, 6, "chrome")

	var format []byte // ContentFormat: default color and size
	format = TarsWriteInt(format, 0, -1)
	format = TarsWriteInt(format, 1, 4)
	format = TarsWriteInt(format, 2, 0)

	var bullet []byte // BulletFormat
	bullet = TarsWriteInt(bullet, 0, -1)
	bullet = TarsWriteInt(bullet, 1, 4)
	bullet = TarsWriteInt(bullet, 2, 0)
	bullet = TarsWriteInt(bullet, 3, 1)
	bullet = TarsWriteInt(bullet, 4, 0)

	var tagInfo []byte // MessageTagInfo{iAppId: 1}
	tagInfo = TarsWriteInt(tagInfo, 0, 1)
	tagInfo = TarsWriteStr(tagInfo, 1, "")

	var req []byte
	req = tarsWriteStruct(req, 0, user)
	req = TarsWriteInt(req, 1, presenter)
	req = TarsWriteInt(req, 2, presenter)
	req = TarsWriteStr(req, 3, text)
	req = TarsWriteInt(req, 4, 0)
	req = tarsWriteStruct(req, 5, format)
	req = tarsWriteStruct(req, 6, bullet)
	req = tarsWriteStructList(req, 7)
	req = TarsWriteInt(req, 8, presenter)
	req = tarsWriteStructList(req, 9, tagInfo)

	return wsCommand(wsCmdWupReq, encodeWup("liveui", "sendMessage", "tReq", tarsWriteStruct(nil, 0, req), reqID))
}

// encodeWup frames one call as Taf.Wup.encode does: a 4-byte big-endian
// length (itself included) before the RequestPacket.
func encodeWup(servant, fn, key string, arg []byte, reqID int32) []byte {
	var pkt []byte
	pkt = TarsWriteInt(pkt, 1, 3) // iVersion
	pkt = TarsWriteInt(pkt, 2, 0) // cPacketType
	pkt = TarsWriteInt(pkt, 3, 0) // iMessageType
	pkt = TarsWriteInt(pkt, 4, int64(reqID))
	pkt = TarsWriteStr(pkt, 5, servant)
	pkt = TarsWriteStr(pkt, 6, fn)
	pkt = TarsWriteBytes(pkt, 7, tarsWriteBytesMap(nil, 0, key, arg))
	pkt = TarsWriteInt(pkt, 8, 0)
	pkt = tarsWriteEmptyMap(pkt, 9)
	pkt = tarsWriteEmptyMap(pkt, 10)
	out := binary.BigEndian.AppendUint32(nil, uint32(4+len(pkt)))
	return append(out, pkt...)
}

// tarsReadBytesMap reads the map<string, bytes> at the start of buf (a WUP
// version 3 sBuffer).
func tarsReadBytesMap(buf []byte) map[string][]byte {
	pos := 0
	t, _, ok := tarsReadHead(buf, &pos)
	if !ok || t != 8 {
		return nil
	}
	st, _, ok := tarsReadHead(buf, &pos)
	if !ok {
		return nil
	}
	n, ok := tarsReadInt(buf, &pos, st)
	if !ok || n < 0 || n > MaxTarsCollectionLen {
		return nil
	}
	out := make(map[string][]byte, n)
	for range n {
		var kf, vf tarsFields
		start := pos
		kt, _, ok := tarsReadHead(buf, &pos)
		if !ok || !tarsSkipField(buf, &pos, kt, 0) {
			return out
		}
		tarsReadFields(buf[start:pos], &kf)
		start = pos
		vt, _, ok := tarsReadHead(buf, &pos)
		if !ok || !tarsSkipField(buf, &pos, vt, 0) {
			return out
		}
		tarsReadFields(buf[start:pos], &vf)
		k, _ := kf.getStr(0)
		v, _ := vf.getBytes(1)
		out[k] = v
	}
	return out
}

// sendReply is liveui.sendMessage's answer (SendMessageRsp).
type sendReply struct {
	status int
	toast  string
}

// decodeChatReply reads one socket command: whether it is the cookie
// verification's answer (and its iValidate) or sendMessage's answer.
func decodeChatReply(frame []byte) (verified *bool, sent *sendReply) {
	var cmd tarsFields
	tarsReadFields(frame, &cmd)
	typ, _ := cmd.getInt(0)
	data, _ := cmd.getBytes(1)
	switch typ {
	case wsCmdVerifyCookieRsp:
		var rsp tarsFields
		tarsReadFields(data, &rsp)
		v, _ := rsp.getInt(0)
		ok := v == 0
		return &ok, nil
	case wsCmdWupRsp:
		if len(data) < 4 {
			return nil, nil
		}
		var pkt tarsFields
		tarsReadFields(data[4:], &pkt)
		if fn, _ := pkt.getStr(6); fn != "sendMessage" {
			return nil, nil
		}
		buf, _ := pkt.getBytes(7)
		var wrap, rsp tarsFields
		tarsReadFields(tarsReadBytesMap(buf)["tRsp"], &wrap)
		body, _ := wrap.getBytes(0)
		tarsReadFields(body, &rsp)
		status, _ := rsp.getInt(0)
		toast, _ := rsp.getStr(2)
		return nil, &sendReply{status: int(status), toast: strings.TrimSpace(toast)}
	}
	return nil, nil
}

// SendChat posts text to roomID as the signed-in user over Huya's web
// socket: WSVerifyCookieReq with the saved cookies, then
// liveui.sendMessage, waiting for each answer. Huya's push carries no
// message ID, so the returned message has none.
func (p *Provider) SendChat(ctx context.Context, roomID, text string) (live.DanmakuMsg, error) {
	var cookie string
	if p.cookieFunc != nil {
		cookie = p.cookieFunc()
	}
	auth, ok := parseChatAuth(cookie)
	if !ok {
		return live.DanmakuMsg{}, live.ErrChatSignedOut
	}
	text = strings.TrimSpace(text)
	if text == "" {
		return live.DanmakuMsg{}, errors.New("huya: empty message")
	}
	presenter, err := p.presenterUID(ctx, roomID)
	if err != nil {
		return live.DanmakuMsg{}, err
	}

	ctx, cancel := context.WithTimeout(ctx, chatSendTimeout)
	defer cancel()
	conn, _, err := websocket.Dial(ctx, p.wsURL, &websocket.DialOptions{
		HTTPClient: p.wsHTTPClient(),
		HTTPHeader: http.Header{
			"User-Agent": {live.DesktopUA},
			"Origin":     {"https://www.huya.com"},
		},
	})
	if err != nil {
		return live.DanmakuMsg{}, err
	}
	conn.SetReadLimit(MaxDecompressedBytes)
	defer conn.CloseNow()

	if err := conn.Write(ctx, websocket.MessageBinary, encodeVerifyCookie(auth)); err != nil {
		return live.DanmakuMsg{}, err
	}
	sentMsg := false
	for {
		typ, data, err := conn.Read(ctx)
		if err != nil {
			if sentMsg && ctx.Err() != nil {
				return live.DanmakuMsg{}, live.ErrChatNoReceipt
			}
			return live.DanmakuMsg{}, err
		}
		if typ != websocket.MessageBinary {
			continue
		}
		verified, reply := decodeChatReply(data)
		switch {
		case verified != nil && !sentMsg:
			if !*verified {
				return live.DanmakuMsg{}, live.ErrChatLoginExpired
			}
			sentMsg = true
			pkt := encodeSendMessage(auth, presenter, text, chatRequestID.Add(1))
			if err := conn.Write(ctx, websocket.MessageBinary, pkt); err != nil {
				return live.DanmakuMsg{}, err
			}
		case reply != nil && sentMsg:
			if reply.status != 0 {
				return live.DanmakuMsg{}, &live.ChatRejected{Code: reply.status, Msg: reply.toast}
			}
			return live.DanmakuMsg{Platform: live.PlatformHuya, Text: text, At: p.now()}, nil
		}
	}
}

// presenterUID is the room's anchor uid, which Huya's chat addresses.
func (p *Provider) presenterUID(ctx context.Context, roomID string) (int64, error) {
	rid, err := p.ResolveNumericRID(ctx, strings.TrimSpace(roomID))
	if err != nil && rid == "" {
		return 0, err
	}
	d, err := p.fetchMobileRoom(ctx, rid)
	if err != nil {
		return 0, err
	}
	if d != nil {
		for _, s := range []flexString{d.LiveData.UID, d.ProfileInfo.UID} {
			if n, err := strconv.ParseInt(string(s), 10, 64); err == nil && n > 0 {
				return n, nil
			}
		}
	}
	return 0, ErrMissingAnchorUID
}
