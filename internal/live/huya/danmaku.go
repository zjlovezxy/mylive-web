package huya

import (
	"context"
	"errors"
	"fmt"
	"math"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/coder/websocket"

	"mylive-web/internal/live"
)

var ErrMissingAnchorUID = errors.New("huya: missing anchor uid")

const maxDanmakuReconnects = 20

func (p *Provider) ConnectDanmaku(ctx context.Context, roomID string, onMsg func(live.DanmakuMsg)) error {
	cleanID := strings.TrimSpace(roomID)
	if cleanID == "" {
		return errors.New("huya: empty room id")
	}

	presenter, err := p.presenterUID(ctx, cleanID)
	if err != nil {
		return err
	}

	joinPayload := EncodeJoin(strconv.FormatInt(presenter, 10))
	hbPayload := EncodeHeartbeat()

	var msgSeq atomic.Uint64
	retries := 0

	for {
		if err := ctx.Err(); err != nil {
			return err
		}

		opened, connErr := p.runSingleDanmakuSession(ctx, presenter, joinPayload, hbPayload, &msgSeq, onMsg)
		if ctxErr := ctx.Err(); ctxErr != nil {
			return ctxErr
		}
		live.NotifyDanmakuStatus(ctx, false, connErr)
		if opened {
			retries = 0
		}
		retries++
		if retries > maxDanmakuReconnects {
			if connErr != nil {
				return fmt.Errorf("huya: danmaku reconnect limit exceeded: %w", connErr)
			}
			return errors.New("huya: danmaku reconnect limit exceeded")
		}

		delay := p.reconnectDelay(retries)
		timer := time.NewTimer(delay)
		select {
		case <-ctx.Done():
			timer.Stop()
			return ctx.Err()
		case <-timer.C:
		}
	}
}

func (p *Provider) reconnectDelay(attempt int) time.Duration {
	base := p.backoffBase
	if base <= 0 {
		base = 3 * time.Second
	}
	exp := attempt - 1
	if exp < 0 {
		exp = 0
	}
	if exp > 5 {
		exp = 5
	}
	d := time.Duration(float64(base) * math.Pow(1.6, float64(exp)))
	maxDelay := 10 * base
	if maxDelay > 30*time.Second && base >= time.Second {
		maxDelay = 30 * time.Second
	}
	if d > maxDelay {
		d = maxDelay
	}
	return d
}

func (p *Provider) wsHTTPClient() *http.Client {
	if p.client == nil {
		return nil
	}
	return &http.Client{
		Transport: p.client.Transport,
		Jar:       p.client.Jar,
	}
}

func (p *Provider) runSingleDanmakuSession(
	ctx context.Context,
	presenter int64,
	joinPayload []byte,
	hbPayload []byte,
	msgSeq *atomic.Uint64,
	onMsg func(live.DanmakuMsg),
) (opened bool, err error) {
	dialCtx, dialCancel := context.WithTimeout(ctx, 10*time.Second)
	conn, _, err := websocket.Dial(dialCtx, p.wsURL, &websocket.DialOptions{
		HTTPClient: p.wsHTTPClient(),
		HTTPHeader: http.Header{
			"User-Agent": {live.DesktopUA},
			"Origin":     {"https://www.huya.com"},
		},
	})
	dialCancel()
	if err != nil {
		return false, err
	}
	conn.SetReadLimit(MaxDecompressedBytes)

	sessCtx, sessCancel := context.WithCancel(ctx)
	var wg sync.WaitGroup
	var emitMu sync.Mutex
	emit := func(m live.DanmakuMsg) {
		if onMsg == nil {
			return
		}
		emitMu.Lock()
		defer emitMu.Unlock()
		if sessCtx.Err() != nil {
			return
		}
		onMsg(m)
	}

	var boardMu sync.Mutex
	var lastBoardFetch time.Time
	var pendingTimer *time.Timer
	defer func() {
		sessCancel()
		boardMu.Lock()
		if pendingTimer != nil {
			pendingTimer.Stop()
			pendingTimer = nil
		}
		boardMu.Unlock()
		_ = conn.Close(websocket.StatusNormalClosure, "")
		wg.Wait()
	}()

	writeCtx, writeCancel := context.WithTimeout(sessCtx, 8*time.Second)
	err = conn.Write(writeCtx, websocket.MessageBinary, joinPayload)
	writeCancel()
	if err != nil {
		return false, err
	}
	opened = true
	live.NotifyDanmakuStatus(ctx, true, nil)

	var startBoardFetch func(backfill bool)
	startBoardFetch = func(backfill bool) {
		if onMsg == nil || presenter <= 0 || sessCtx.Err() != nil {
			return
		}
		now := p.now()
		boardMu.Lock()
		if !backfill && !lastBoardFetch.IsZero() {
			elapsed := now.Sub(lastBoardFetch)
			if elapsed < huyaBoardRefreshMinGap {
				if pendingTimer == nil {
					wait := huyaBoardRefreshMinGap - elapsed
					pendingTimer = time.AfterFunc(wait, func() {
						boardMu.Lock()
						pendingTimer = nil
						boardMu.Unlock()
						startBoardFetch(false)
					})
				}
				boardMu.Unlock()
				return
			}
		}
		lastBoardFetch = now
		boardMu.Unlock()

		wg.Add(1)
		go func() {
			defer wg.Done()
			items, ferr := p.FetchMessageBoard(sessCtx, presenter)
			if ferr != nil || sessCtx.Err() != nil {
				return
			}
			for _, it := range items {
				if sessCtx.Err() != nil {
					return
				}
				it.SuperChatBackfill = backfill
				emit(it)
			}
		}()
	}
	startBoardFetch(true)

	hbInterval := p.heartbeatInterval
	if hbInterval <= 0 {
		hbInterval = 55 * time.Second
	}
	go func() {
		tk := time.NewTicker(hbInterval)
		defer tk.Stop()
		for {
			select {
			case <-sessCtx.Done():
				return
			case <-tk.C:
				wctx, wcancel := context.WithTimeout(sessCtx, 8*time.Second)
				werr := conn.Write(wctx, websocket.MessageBinary, hbPayload)
				wcancel()
				if werr != nil {
					sessCancel()
					return
				}
			}
		}
	}()

	for {
		typ, data, rerr := conn.Read(sessCtx)
		if rerr != nil {
			return opened, rerr
		}
		if typ != websocket.MessageBinary {
			continue
		}
		now := p.now()
		batch, refreshBoard := DecodeFrameWithSC(data, now)
		if refreshBoard {
			startBoardFetch(false)
		}
		if len(batch) == 0 || onMsg == nil {
			continue
		}
		for i := range batch {
			if !batch[i].SuperChat && batch[i].ID == "" {
				seq := msgSeq.Add(1)
				batch[i].ID = "huya-" + strconv.FormatUint(seq, 10)
			}
			if batch[i].At.IsZero() {
				batch[i].At = now
			}
			emit(batch[i])
		}
	}
}
