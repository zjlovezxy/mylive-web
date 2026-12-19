package douyu

import (
	"context"
	"errors"
	"math"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/coder/websocket"

	"mylive-web/internal/live"
)

const (
	defaultHeartbeatInterval = 45 * time.Second
	wsDialTimeout            = 10 * time.Second
	wsWriteTimeout           = 8 * time.Second
	wsMaxReadBytes           = 4 << 20

	reconnectBaseDelay = 3 * time.Second
	reconnectMaxDelay  = 30 * time.Second
	reconnectFactor    = 1.6
)

// ConnectDanmaku connects to Douyu's STT binary WebSocket stream for roomID,
// sending loginreq, joingroup (gid=-9999), and 45s mrkl heartbeats, and
// automatically reconnecting with exponential backoff (3s * 1.6^n capped at 30s)
// until ctx is canceled.
func (c *Client) ConnectDanmaku(ctx context.Context, roomID string, onMsg func(DanmakuMsg)) error {
	clean := strings.TrimSpace(roomID)
	if clean == "" {
		return errors.New("douyu: empty room id")
	}
	if err := ctx.Err(); err != nil {
		return err
	}

	realRID, err := c.ResolveRealRID(ctx, clean)
	if err != nil {
		if ctxErr := ctx.Err(); ctxErr != nil {
			return ctxErr
		}
		realRID = clean
	}

	attempt := 0
	for ctx.Err() == nil {
		receivedAny, sessErr := c.runDanmakuSession(ctx, realRID, onMsg)
		if ctxErr := ctx.Err(); ctxErr != nil {
			return ctxErr
		}
		live.NotifyDanmakuStatus(ctx, false, sessErr)
		if receivedAny {
			attempt = 0
		}
		delay := reconnectBackoff(attempt)
		attempt++
		if serr := c.sleep(ctx, delay); serr != nil {
			return serr
		}
	}
	return ctx.Err()
}

func reconnectBackoff(attempt int) time.Duration {
	if attempt <= 0 {
		return reconnectBaseDelay
	}
	if attempt >= 5 {
		return reconnectMaxDelay
	}
	scaled := float64(reconnectBaseDelay) * math.Pow(reconnectFactor, float64(attempt))
	d := time.Duration(math.Round(scaled))
	if d > reconnectMaxDelay {
		return reconnectMaxDelay
	}
	return d
}

func (c *Client) sleep(ctx context.Context, d time.Duration) error {
	if c.sleepFn != nil {
		return c.sleepFn(ctx, d)
	}
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		return nil
	}
}

func (c *Client) wsHTTPClient() *http.Client {
	if c.httpClient == nil {
		return nil
	}
	if c.httpClient.Timeout == 0 {
		return c.httpClient
	}
	return &http.Client{
		Transport:     c.httpClient.Transport,
		CheckRedirect: c.httpClient.CheckRedirect,
		Jar:           c.httpClient.Jar,
	}
}

func (c *Client) runDanmakuSession(ctx context.Context, realRID string, onMsg func(DanmakuMsg)) (bool, error) {
	dialCtx, cancelDial := context.WithTimeout(ctx, wsDialTimeout)
	conn, _, err := websocket.Dial(dialCtx, c.wsEndpoint(), &websocket.DialOptions{
		HTTPClient: c.wsHTTPClient(),
		HTTPHeader: http.Header{
			"User-Agent": {DesktopUA},
			"Origin":     {"https://www.douyu.com"},
		},
	})
	cancelDial()
	if err != nil {
		return false, err
	}
	conn.SetReadLimit(wsMaxReadBytes)
	defer func() {
		_ = conn.CloseNow()
	}()

	loginPkt := EncodeSTT("type@=loginreq/roomid@=" + realRID + "/")
	if err := c.writeWSFrame(ctx, conn, loginPkt); err != nil {
		return false, err
	}
	joinPkt := EncodeSTT("type@=joingroup/rid@=" + realRID + "/gid@=-9999/")
	if err := c.writeWSFrame(ctx, conn, joinPkt); err != nil {
		return false, err
	}
	live.NotifyDanmakuStatus(ctx, true, nil)

	sessCtx, cancelSess := context.WithCancel(ctx)
	defer cancelSess()

	hbInterval := c.heartbeatInterval
	if hbInterval <= 0 {
		hbInterval = defaultHeartbeatInterval
	}
	hbPkt := EncodeSTT("type@=mrkl/")

	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		tk := time.NewTicker(hbInterval)
		defer tk.Stop()
		for {
			select {
			case <-sessCtx.Done():
				return
			case <-tk.C:
				if err := c.writeWSFrame(sessCtx, conn, hbPkt); err != nil {
					cancelSess()
					return
				}
			}
		}
	}()

	receivedAny := false
	for {
		_, data, rerr := conn.Read(sessCtx)
		if rerr != nil {
			cancelSess()
			wg.Wait()
			return receivedAny, rerr
		}
		receivedAny = true
		msgs := decodeSTTFramesAt(data, c.now())
		if onMsg != nil {
			for _, m := range msgs {
				onMsg(m)
			}
		}
	}
}

func (c *Client) writeWSFrame(ctx context.Context, conn *websocket.Conn, pkt []byte) error {
	wctx, cancel := context.WithTimeout(ctx, wsWriteTimeout)
	defer cancel()
	return conn.Write(wctx, websocket.MessageBinary, pkt)
}
