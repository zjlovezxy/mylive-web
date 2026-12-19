package twitch

import (
	"context"
	"errors"
	"fmt"
	"math"
	"math/rand/v2"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/coder/websocket"

	"mylive-web/internal/live"
)

// ircLine is one IRC message as Twitch sends it:
// "@tags :nick!nick@host COMMAND #channel :text".
type ircLine struct {
	tags    map[string]string
	nick    string
	command string
	params  []string // the trailing ":text" last
}

func parseIRC(raw string) (ircLine, bool) {
	var m ircLine
	s := strings.TrimRight(raw, "\r")
	if strings.HasPrefix(s, "@") {
		tags, rest, _ := strings.Cut(s[1:], " ")
		m.tags = map[string]string{}
		for kv := range strings.SplitSeq(tags, ";") {
			k, v, _ := strings.Cut(kv, "=")
			m.tags[k] = unescapeTag(v)
		}
		s = rest
	}
	if strings.HasPrefix(s, ":") {
		prefix, rest, _ := strings.Cut(s[1:], " ")
		m.nick, _, _ = strings.Cut(prefix, "!")
		s = rest
	}
	head, trailing, hasTrailing := strings.Cut(s, " :")
	fields := strings.Fields(head)
	if len(fields) == 0 {
		return m, false
	}
	m.command, m.params = fields[0], fields[1:]
	if hasTrailing {
		m.params = append(m.params, trailing)
	}
	return m, true
}

// unescapeTag undoes IRCv3 tag escaping.
func unescapeTag(v string) string {
	if !strings.Contains(v, `\`) {
		return v
	}
	var b strings.Builder
	for i := 0; i < len(v); i++ {
		if v[i] != '\\' || i+1 == len(v) {
			b.WriteByte(v[i])
			continue
		}
		i++
		switch v[i] {
		case 's':
			b.WriteByte(' ')
		case ':':
			b.WriteByte(';')
		case 'r':
			b.WriteByte('\r')
		case 'n':
			b.WriteByte('\n')
		default:
			b.WriteByte(v[i])
		}
	}
	return b.String()
}

// chatMessage is a PRIVMSG as the room's danmaku, ok false for anything else.
func (m ircLine) chatMessage(at time.Time) (live.DanmakuMsg, bool) {
	if m.command != "PRIVMSG" || len(m.params) < 2 {
		return live.DanmakuMsg{}, false
	}
	text := m.params[len(m.params)-1]
	if strings.HasPrefix(text, "\x01ACTION ") {
		text = strings.TrimSuffix(strings.TrimPrefix(text, "\x01ACTION "), "\x01")
	}
	text = strings.TrimSpace(text)
	if text == "" {
		return live.DanmakuMsg{}, false
	}
	msg := live.DanmakuMsg{
		ID:       m.tags["id"],
		Platform: live.PlatformTwitch,
		User:     strings.TrimSpace(m.tags["display-name"]),
		Text:     text,
		At:       at,
	}
	if msg.User == "" {
		msg.User = m.nick
	}
	if c := strings.TrimPrefix(m.tags["color"], "#"); len(c) == 6 {
		if n, err := strconv.ParseUint(c, 16, 32); err == nil {
			msg.Color = uint32(n)
		}
	}
	return msg, true
}

// ConnectDanmaku reads roomID's chat anonymously (a justinfan login needs
// no account), reconnecting with backoff until ctx ends.
func (c *Client) ConnectDanmaku(ctx context.Context, roomID string, onMsg func(live.DanmakuMsg)) error {
	login, ok := NormalizeLogin(roomID)
	if !ok {
		return ErrChannelNotFound
	}
	attempt := 0
	for ctx.Err() == nil {
		got, err := c.chatSession(ctx, login, onMsg)
		if ctx.Err() != nil {
			break
		}
		live.NotifyDanmakuStatus(ctx, false, err)
		if got {
			attempt = 0
		}
		delay := time.Duration(float64(c.backoffBase) * math.Pow(1.6, float64(min(attempt, 5))))
		attempt++
		t := time.NewTimer(min(delay, 30*time.Second))
		select {
		case <-ctx.Done():
			t.Stop()
		case <-t.C:
		}
	}
	return ctx.Err()
}

var errReconnect = errors.New("twitch: chat asked to reconnect")

func (c *Client) chatSession(ctx context.Context, login string, onMsg func(live.DanmakuMsg)) (bool, error) {
	dialCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
	conn, _, err := websocket.Dial(dialCtx, c.IRCURL, &websocket.DialOptions{
		HTTPClient: &http.Client{Transport: c.hc.Transport},
		HTTPHeader: http.Header{"User-Agent": {live.DesktopUA}, "Origin": {"https://www.twitch.tv"}},
	})
	cancel()
	if err != nil {
		return false, err
	}
	defer conn.CloseNow()
	conn.SetReadLimit(1 << 20)

	send := func(line string) error {
		wctx, cancel := context.WithTimeout(ctx, 8*time.Second)
		defer cancel()
		return conn.Write(wctx, websocket.MessageText, []byte(line+"\r\n"))
	}
	for _, line := range []string{
		"CAP REQ :twitch.tv/tags twitch.tv/commands",
		"PASS SCHMOOPIIE",
		fmt.Sprintf("NICK justinfan%d", 10000+rand.IntN(89999)),
		"JOIN #" + login,
	} {
		if err := send(line); err != nil {
			return false, err
		}
	}
	got := false
	for {
		_, data, err := conn.Read(ctx)
		if err != nil {
			return got, err
		}
		for raw := range strings.SplitSeq(string(data), "\n") {
			m, ok := parseIRC(raw)
			if !ok {
				continue
			}
			switch m.command {
			case "PING":
				if err := send("PONG :" + strings.Join(m.params, " ")); err != nil {
					return got, err
				}
			case "RECONNECT":
				return got, errReconnect
			case "JOIN":
				if !got {
					got = true
					live.NotifyDanmakuStatus(ctx, true, nil)
				}
			default:
				if msg, ok := m.chatMessage(time.Now()); ok && onMsg != nil {
					onMsg(msg)
				}
			}
		}
	}
}
