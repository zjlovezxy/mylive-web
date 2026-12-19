package douyu

import (
	"context"
	"crypto/md5"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/coder/websocket"

	"mylive-web/internal/live"
)

// DefaultChatWSURL is the signed-in edge the Douyu web page speaks through
// (wsproxy): chatmessage only goes out there, never on the anonymous
// danmuproxy edge ConnectDanmaku reads.
const DefaultChatWSURL = "wss://wsproxy.douyu.com:6672/"

const (
	chatSendTimeout = 12 * time.Second
	// vkSalt signs loginreq: vk = md5(rt + vkSalt + devid), as the web page does.
	vkSalt = "r5*^5;}2#${XF[h+;'./.Q'1;,-]f'p["
)

// chatAuth is what loginreq needs from the saved www.douyu.com cookies.
type chatAuth struct {
	username, ltkid, stk, biz, ct, devid string
}

func parseChatAuth(cookie string) (chatAuth, bool) {
	var a chatAuth
	for part := range strings.SplitSeq(cookie, ";") {
		k, v, ok := strings.Cut(strings.TrimSpace(part), "=")
		if !ok {
			continue
		}
		v = strings.Trim(strings.TrimSpace(v), `"`)
		switch strings.TrimSpace(k) {
		case "acf_username":
			a.username = v
		case "acf_ltkid":
			a.ltkid = v
		case "acf_stk":
			a.stk = v
		case "acf_biz":
			a.biz = v
		case "acf_ct":
			a.ct = v
		case "dy_did":
			a.devid = v
		case "acf_did":
			if a.devid == "" {
				a.devid = v
			}
		}
	}
	return a, a.username != "" && a.ltkid != "" && a.stk != ""
}

// CanChat reports whether the saved cookies carry the login chat needs.
func (c *Client) CanChat() bool {
	_, ok := parseChatAuth(c.cookie())
	return ok
}

// sttEscape escapes one STT key or value: '@' as "@A", '/' as "@S".
func sttEscape(s string) string {
	return strings.ReplaceAll(strings.ReplaceAll(s, "@", "@A"), "/", "@S")
}

// sttBody encodes key/value pairs, in order, as one STT message body.
func sttBody(kv ...string) string {
	var b strings.Builder
	for i := 0; i+1 < len(kv); i += 2 {
		b.WriteString(sttEscape(kv[i]))
		b.WriteString("@=")
		b.WriteString(sttEscape(kv[i+1]))
		b.WriteByte('/')
	}
	return b.String()
}

func chatLoginBody(rid string, a chatAuth, rt int64) string {
	ts := strconv.FormatInt(rt, 10)
	sum := md5.Sum([]byte(ts + vkSalt + a.devid))
	return sttBody(
		"type", "loginreq",
		"roomid", rid,
		"username", a.username,
		"password", "",
		"ltkid", a.ltkid,
		"biz", a.biz,
		"stk", a.stk,
		"devid", a.devid,
		"ct", firstNonEmptyStr(a.ct, "0"),
		"pt", "2",
		"cvr", "0",
		"tvr", "7",
		"apd", "",
		"rt", ts,
		"vk", hex.EncodeToString(sum[:]),
		"ver", "20220825",
		"aver", "218101901",
		"dmbt", "chrome",
		"dmbv", "136",
	)
}

func chatCheckBody(rid string, now time.Time) string {
	return sttBody("type", "h5ckreq", "rid", rid, "ti", "2501"+now.Format("20060102"))
}

func chatMessageBody(text string, now time.Time) string {
	return sttBody(
		"type", "chatmessage",
		"receiver", "0",
		"content", text,
		"scope", "",
		"col", "0",
		"pid", "",
		"p2p", "0",
		"nc", "0",
		"rev", "0",
		"hg", "0",
		"ifs", "0",
		"sid", "",
		"lid", "0",
		"cst", strconv.FormatInt(now.UnixMilli(), 10),
	)
}

// sttMessages splits concatenated STT frames into their top-level fields.
func sttMessages(buf []byte) []map[string]string {
	var out []map[string]string
	for off := 0; off+sttHeaderSize <= len(buf); {
		n := int(binary.LittleEndian.Uint32(buf[off : off+4]))
		if n < 9 || n > len(buf)-off-4 {
			break
		}
		body := buf[off+sttHeaderSize : off+4+n]
		off += 4 + n
		body = []byte(strings.TrimRight(string(body), "\x00"))
		fields := map[string]string{}
		for item := range strings.SplitSeq(string(body), "/") {
			k, v, ok := strings.Cut(item, "@=")
			if ok {
				fields[unescapeSTTBytes([]byte(k))] = unescapeSTTBytes([]byte(v))
			}
		}
		if fields["type"] != "" {
			out = append(out, fields)
		}
	}
	return out
}

// SendChat posts text to roomID as the signed-in user over Douyu's chat
// edge: loginreq with the saved login; once loginres accepts it, h5ckreq and
// chatmessage go out together, and chatres (or the room's own copy of the
// message under our uid) confirms it. The message comes back in the room's
// push, so the returned message carries no ID.
func (c *Client) SendChat(ctx context.Context, roomID, text string) (DanmakuMsg, error) {
	auth, ok := parseChatAuth(c.cookie())
	if !ok {
		return DanmakuMsg{}, live.ErrChatSignedOut
	}
	text = strings.TrimSpace(text)
	if text == "" {
		return DanmakuMsg{}, errors.New("douyu: empty message")
	}
	if auth.devid == "" {
		auth.devid = DefaultDID
	}
	rid, err := c.ResolveRealRID(ctx, strings.TrimSpace(roomID))
	if err != nil {
		return DanmakuMsg{}, err
	}

	ctx, cancel := context.WithTimeout(ctx, chatSendTimeout)
	defer cancel()
	conn, _, err := websocket.Dial(ctx, c.chatEndpoint(), &websocket.DialOptions{
		HTTPClient: c.wsHTTPClient(),
		HTTPHeader: http.Header{
			"User-Agent": {DesktopUA},
			"Origin":     {"https://www.douyu.com"},
			"Cookie":     {c.cookie()},
		},
	})
	if err != nil {
		return DanmakuMsg{}, err
	}
	conn.SetReadLimit(wsMaxReadBytes)
	defer conn.CloseNow()

	now := c.now()
	if err := c.writeWSFrame(ctx, conn, EncodeSTT(chatLoginBody(rid, auth, now.Unix()))); err != nil {
		return DanmakuMsg{}, err
	}
	sent := false // loginres accepted and chatmessage written
	var uid, nick string
	for {
		_, data, err := conn.Read(ctx)
		if err != nil {
			if sent && ctx.Err() != nil {
				return DanmakuMsg{}, live.ErrChatNoReceipt
			}
			return DanmakuMsg{}, err
		}
		for _, m := range sttMessages(data) {
			switch m["type"] {
			case "error":
				if !sent {
					return DanmakuMsg{}, live.ErrChatLoginExpired
				}
				code, _ := strconv.Atoi(m["code"])
				return DanmakuMsg{}, &live.ChatRejected{Code: code}
			case "loginres":
				if sent {
					continue
				}
				if uid = m["userid"]; uid == "" || uid == "0" {
					return DanmakuMsg{}, live.ErrChatLoginExpired
				}
				nick = firstNonEmptyStr(m["nickname"], m["username"])
				for _, body := range []string{chatCheckBody(rid, c.now()), chatMessageBody(text, c.now())} {
					if err := c.writeWSFrame(ctx, conn, EncodeSTT(body)); err != nil {
						return DanmakuMsg{}, err
					}
				}
				sent = true
			case "chatres":
				if !sent {
					continue
				}
				if res, _ := strconv.Atoi(m["res"]); res != 0 {
					return DanmakuMsg{}, &live.ChatRejected{Code: res, Msg: firstNonEmptyStr(m["msg"], m["text"])}
				}
				return DanmakuMsg{User: nick, Text: text, At: c.now()}, nil
			case "chatmsg":
				// The room's own copy of the message, under our uid, is a receipt too.
				if sent && m["uid"] == uid {
					return DanmakuMsg{User: firstNonEmptyStr(m["nn"], nick), Text: text, At: c.now()}, nil
				}
			}
		}
	}
}

func (c *Client) chatEndpoint() string {
	if s := strings.TrimSpace(c.ChatWSURL); s != "" {
		return s
	}
	return DefaultChatWSURL
}

func firstNonEmptyStr(vals ...string) string {
	for _, v := range vals {
		if v = strings.TrimSpace(v); v != "" {
			return v
		}
	}
	return ""
}
