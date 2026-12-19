package huya

import (
	"bytes"
	"context"
	"encoding/binary"
	"fmt"
	"io"
	"net/http"
	"regexp"
	"strconv"
	"strings"
	"time"

	"mylive-web/internal/live"
)

const (
	huyaURI1400Danmaku      = 1400
	huyaURI2001314MsgBoard  = 2001314
	huyaSuperChatColor      = 0xfbbf24
	huyaMaxSuperChatsPacket = 50
	huyaBoardRefreshMinGap  = 5 * time.Second
)

var huyaHeadlineSCRe = regexp.MustCompile(`[（(]来自.+上头条[）)]`)

// tarsReadListBytes reads the raw element slices (struct bodies or byte vectors)
// of the first Tars list (type 9) found at targetTag inside buf.
func tarsReadListBytes(buf []byte, targetTag byte) ([][]byte, bool) {
	pos := 0
	for pos < len(buf) {
		t, tag, ok := tarsReadHead(buf, &pos)
		if !ok || t == 11 {
			break
		}
		if tag == targetTag && t == 9 {
			st, _, ok := tarsReadHead(buf, &pos)
			if !ok {
				return nil, false
			}
			count, ok := tarsReadInt(buf, &pos, st)
			if !ok || count < 0 || count > MaxTarsCollectionLen {
				return nil, false
			}
			items := make([][]byte, 0, min(int(count), 64))
			for i := 0; i < int(count) && pos < len(buf); i++ {
				et, _, ok := tarsReadHead(buf, &pos)
				if !ok {
					return nil, false
				}
				switch et {
				case 10:
					subStart := pos
					depth := 1
					endOfBody := pos
					for pos < len(buf) && depth > 0 {
						before := pos
						ht, _, ok := tarsReadHead(buf, &pos)
						if !ok {
							return nil, false
						}
						switch ht {
						case 10:
							depth++
							if depth > MaxTarsDepth {
								return nil, false
							}
						case 11:
							depth--
							if depth == 0 {
								endOfBody = before
							}
						default:
							if !tarsSkipField(buf, &pos, ht, depth) {
								return nil, false
							}
						}
					}
					if depth != 0 {
						return nil, false
					}
					items = append(items, buf[subStart:endOfBody])
				case 13:
					if _, _, ok := tarsReadHead(buf, &pos); !ok {
						return nil, false
					}
					lt, _, ok := tarsReadHead(buf, &pos)
					if !ok {
						return nil, false
					}
					length, ok := tarsReadInt(buf, &pos, lt)
					if !ok || length < 0 || length > int64(len(buf)-pos) {
						return nil, false
					}
					items = append(items, buf[pos:pos+int(length)])
					pos += int(length)
				default:
					if !tarsSkipField(buf, &pos, et, 1) {
						return nil, false
					}
				}
			}
			return items, true
		}
		if !tarsSkipField(buf, &pos, t, 0) {
			break
		}
	}
	return nil, false
}

// DecodeMessageBoardPanel decodes a Huya HeadLineMessageBoard panel Tars struct into SuperChat messages.
func DecodeMessageBoardPanel(payload []byte, now time.Time) (hasPanel bool, items []live.DanmakuMsg) {
	rawList, ok := tarsReadListBytes(payload, 1)
	if !ok {
		return false, nil
	}
	out := make([]live.DanmakuMsg, 0, min(len(rawList), huyaMaxSuperChatsPacket))
	for _, itemBuf := range rawList {
		if len(out) >= huyaMaxSuperChatsPacket {
			break
		}
		var info tarsFields
		tarsReadFields(itemBuf, &info)
		rawContent, ok := info.getStr(1)
		if !ok {
			continue
		}
		content := live.NormalizeSuperChatText(rawContent)
		if content == "" {
			continue
		}

		var nick string
		if userBuf, ok := info.getBytes(0); ok {
			var uf tarsFields
			tarsReadFields(userBuf, &uf)
			if s, ok := uf.getStr(1); ok && strings.TrimSpace(s) != "" {
				nick = strings.TrimSpace(s)
			} else if s, ok := uf.getStr(2); ok {
				nick = strings.TrimSpace(s)
			}
		}

		totalSec, _ := info.getInt(4)
		countDown, _ := info.getInt(5)
		remainSec := countDown
		if remainSec <= 0 {
			remainSec = totalSec
		}
		if remainSec <= 0 {
			remainSec = live.DefaultSuperChatDurationSc
		}
		if totalSec <= 0 {
			totalSec = remainSec
		}

		var price float64
		if costYuan, ok := info.getInt(2); ok && costYuan > 0 {
			price = live.NormalizeSuperChatPrice(float64(costYuan))
		}
		if price <= 0 {
			if costPayFen, ok := info.getInt(12); ok && costPayFen > 0 {
				price = live.NormalizeSuperChatPrice(float64(costPayFen) / 100.0)
			}
		}

		var msgID string
		if idNum, ok := info.getInt(9); ok && idNum > 0 {
			msgID = "huya:" + strconv.FormatInt(idNum, 10)
		}

		expiresAt := now.Add(time.Duration(remainSec) * time.Second)
		startedAt := expiresAt.Add(-time.Duration(totalSec) * time.Second)
		if startedAt.IsZero() {
			startedAt = now
		}

		out = append(out, live.DanmakuMsg{
			ID:          msgID,
			Platform:    live.PlatformHuya,
			User:        nick,
			Text:        content,
			Color:       huyaSuperChatColor,
			SuperChat:   true,
			Price:       int(price),
			PriceCNY:    price,
			DurationSec: int(totalSec),
			ExpiresAt:   expiresAt,
			At:          startedAt,
		})
	}
	return true, out
}

func decodeHuyaURIPayload(uri int64, rawPayload []byte, protoType int64, now time.Time, out []live.DanmakuMsg) ([]live.DanmakuMsg, bool) {
	if uri != huyaURI1400Danmaku && uri != huyaURI2001314MsgBoard {
		return out, false
	}
	if len(rawPayload) == 0 {
		return out, uri == huyaURI2001314MsgBoard
	}

	payload := rawPayload
	if protoType == 1 {
		zbuf := zlibBufPool.Get().(*bytes.Buffer)
		defer func() {
			if zbuf.Cap() <= 64<<10 {
				zlibBufPool.Put(zbuf)
			}
		}()
		inflated, ok := inflateBoundedZlib(rawPayload, zbuf)
		if !ok {
			return out, false
		}
		payload = inflated
	}

	if uri == huyaURI1400Danmaku {
		var notice tarsFields
		tarsReadFields(payload, &notice)
		rawContent, ok := notice.getStr(3)
		if !ok {
			return out, false
		}
		clean := normalizeText(rawContent)
		if clean == "" {
			return out, false
		}

		var nick string
		if userBuf, ok := notice.getBytes(0); ok {
			var uf tarsFields
			tarsReadFields(userBuf, &uf)
			if s, ok := uf.getStr(2); ok {
				nick = strings.TrimSpace(s)
			}
		}
		if nick == "系统消息" {
			return out, false
		}

		var color uint32
		if fmtBuf, ok := notice.getBytes(6); ok {
			var ff tarsFields
			tarsReadFields(fmtBuf, &ff)
			if c, ok := ff.getInt(0); ok && c > 0 && c != 0xffffff {
				color = uint32(c) & 0x00ffffff
			}
		}
		out = append(out, live.DanmakuMsg{
			Platform: live.PlatformHuya,
			User:     nick,
			Text:     clean,
			Color:    color,
			At:       now,
		})
		return out, huyaHeadlineSCRe.MatchString(clean)
	}

	hasPanel, scItems := DecodeMessageBoardPanel(payload, now)
	if !hasPanel {
		return out, true
	}
	out = append(out, scItems...)
	return out, false
}

// DecodeFrameWithSC decodes one Huya WebSocket Tars frame (cmdType 7 or 22),
// returning normal danmaku (uri 1400), SuperChat panel items (uri 2001314),
// and whether the message board should be refreshed via HTTP WUP.
func DecodeFrameWithSC(buf []byte, now time.Time) ([]live.DanmakuMsg, bool) {
	var cf tarsFields
	tarsReadFields(buf, &cf)

	cmdType, ok := cf.getInt(0)
	if !ok {
		return nil, false
	}
	vData, ok := cf.getBytes(1)
	if !ok {
		return nil, false
	}

	var out []live.DanmakuMsg
	refresh := false
	switch cmdType {
	case 7:
		var pf tarsFields
		tarsReadFields(vData, &pf)
		uri, _ := pf.getInt(1)
		rawPayload, ok := pf.getBytes(2)
		if !ok {
			return nil, false
		}
		protoType, ok4 := pf.getInt(4)
		if !ok4 || protoType == 0 {
			protoType, _ = pf.getInt(3)
		}
		out, refresh = decodeHuyaURIPayload(uri, rawPayload, protoType, now, out)

	case 22:
		if items, ok := tarsReadListBytes(vData, 1); ok {
			for _, itemBuf := range items {
				var item tarsFields
				tarsReadFields(itemBuf, &item)
				uri, _ := item.getInt(0)
				rawPayload, ok := item.getBytes(1)
				if !ok {
					continue
				}
				var r bool
				out, r = decodeHuyaURIPayload(uri, rawPayload, 0, now, out)
				refresh = refresh || r
			}
		} else {
			// Fallback for single-message cmdType=22 payloads using HYPushMessage layout.
			var pf tarsFields
			tarsReadFields(vData, &pf)
			uri, _ := pf.getInt(1)
			rawPayload, ok := pf.getBytes(2)
			if !ok {
				return nil, false
			}
			protoType, ok4 := pf.getInt(4)
			if !ok4 || protoType == 0 {
				protoType, _ = pf.getInt(3)
			}
			out, refresh = decodeHuyaURIPayload(uri, rawPayload, protoType, now, out)
		}
	}
	return out, refresh
}

// --- Huya WUP HTTP Message Board (wupui.getHeadLineMessageBoard) ---

func tarsWriteMapStrBytes(dst []byte, tag byte, entries [][2][]byte) []byte {
	dst = TarsWriteHead(dst, 8, tag)
	dst = TarsWriteInt(dst, 0, int64(len(entries)))
	for _, kv := range entries {
		dst = TarsWriteStr(dst, 0, string(kv[0]))
		dst = TarsWriteBytes(dst, 1, kv[1])
	}
	return dst
}

// EncodeMessageBoardWUPRequest builds a length-prefixed WUP v3 request for wupui.getHeadLineMessageBoard.
func EncodeMessageBoardWUPRequest(presenterUID int64) []byte {
	userID := TarsWriteStr(nil, 4, "webh5&2501010000&websocket")
	var reqBody []byte
	reqBody = TarsWriteInt(reqBody, 0, presenterUID)
	reqBody = TarsWriteStr(reqBody, 1, "")
	reqBody = tarsWriteStruct(reqBody, 2, userID)
	reqBody = TarsWriteInt(reqBody, 3, 0)
	reqBody = TarsWriteInt(reqBody, 4, huyaMaxSuperChatsPacket)

	sBuf := tarsWriteMapStrBytes(nil, 0, [][2][]byte{
		{[]byte("tReq"), tarsWriteStruct(nil, 0, reqBody)},
	})

	var pkt []byte
	pkt = TarsWriteInt(pkt, 1, 3) // iVersion = 3 (WUP v3)
	pkt = TarsWriteInt(pkt, 2, 0)
	pkt = TarsWriteInt(pkt, 3, 0)
	pkt = TarsWriteInt(pkt, 4, 0)
	pkt = TarsWriteStr(pkt, 5, "wupui")
	pkt = TarsWriteStr(pkt, 6, "getHeadLineMessageBoard")
	pkt = TarsWriteBytes(pkt, 7, sBuf)
	pkt = TarsWriteInt(pkt, 8, 0)
	pkt = tarsWriteMapStrBytes(pkt, 9, nil)
	pkt = tarsWriteMapStrBytes(pkt, 10, nil)

	frame := make([]byte, 4+len(pkt))
	binary.BigEndian.PutUint32(frame[0:4], uint32(len(frame)))
	copy(frame[4:], pkt)
	return frame
}

func extractWUPMapEntry(sBuf []byte, targetKey string) []byte {
	pos := 0
	t, _, ok := tarsReadHead(sBuf, &pos)
	if !ok || t != 8 {
		return nil
	}
	ct, _, ok := tarsReadHead(sBuf, &pos)
	if !ok {
		return nil
	}
	count, ok := tarsReadInt(sBuf, &pos, ct)
	if !ok || count < 0 || count > 256 {
		return nil
	}
	for i := 0; i < int(count) && pos < len(sBuf); i++ {
		kt, _, ok := tarsReadHead(sBuf, &pos)
		if !ok || (kt != 6 && kt != 7) {
			return nil
		}
		var klen int
		if kt == 6 {
			if pos >= len(sBuf) {
				return nil
			}
			klen = int(sBuf[pos])
			pos++
		} else {
			if pos+4 > len(sBuf) {
				return nil
			}
			klen = int(binary.BigEndian.Uint32(sBuf[pos : pos+4]))
			pos += 4
		}
		if klen < 0 || pos+klen > len(sBuf) {
			return nil
		}
		key := string(sBuf[pos : pos+klen])
		pos += klen

		vt, _, ok := tarsReadHead(sBuf, &pos)
		if !ok || vt != 13 {
			return nil
		}
		if _, _, ok := tarsReadHead(sBuf, &pos); !ok {
			return nil
		}
		lt, _, ok := tarsReadHead(sBuf, &pos)
		if !ok {
			return nil
		}
		vlen, ok := tarsReadInt(sBuf, &pos, lt)
		if !ok || vlen < 0 || vlen > int64(len(sBuf)-pos) {
			return nil
		}
		val := sBuf[pos : pos+int(vlen)]
		pos += int(vlen)
		if key == targetKey {
			return val
		}
	}
	return nil
}

// DecodeMessageBoardWUPResponse decodes the WUP HTTP response from wup.huya.com into SuperChat messages.
func DecodeMessageBoardWUPResponse(buf []byte, now time.Time) []live.DanmakuMsg {
	if len(buf) <= 4 {
		return nil
	}
	declaredLen := int(binary.BigEndian.Uint32(buf[0:4]))
	body := buf[4:]
	if declaredLen >= 4 && declaredLen <= len(buf) {
		body = buf[4:declaredLen]
	}
	var pkt tarsFields
	tarsReadFields(body, &pkt)
	sBuf, ok := pkt.getBytes(7)
	if !ok {
		return nil
	}
	tRsp := extractWUPMapEntry(sBuf, "tRsp")
	if len(tRsp) == 0 {
		return nil
	}
	var wrapped tarsFields
	tarsReadFields(tRsp, &wrapped)
	rspStruct, ok := wrapped.getBytes(0)
	if !ok {
		return nil
	}
	var rspFields tarsFields
	tarsReadFields(rspStruct, &rspFields)
	panelBuf, ok := rspFields.getBytes(1)
	if !ok {
		return nil
	}
	_, items := DecodeMessageBoardPanel(panelBuf, now)
	return items
}

// FetchMessageBoard queries Huya's HTTP WUP endpoint for active room SuperChats (message board).
func (p *Provider) FetchMessageBoard(ctx context.Context, presenterUID int64) ([]live.DanmakuMsg, error) {
	if presenterUID <= 0 || p.client == nil {
		return nil, nil
	}
	endpoint := p.wupURL
	if endpoint == "" {
		endpoint = defaultWUPURL
	}
	if endpoint == defaultWUPURL && p.wsURL != "" && p.wsURL != defaultDanmakuWSURL {
		// Avoid hitting live wup.huya.com when tests point wsURL at a local mock server.
		return nil, nil
	}
	reqFrame := EncodeMessageBoardWUPRequest(presenterUID)
	rctx, cancel := context.WithTimeout(ctx, 4*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(rctx, http.MethodPost, endpoint, bytes.NewReader(reqFrame))
	if err != nil {
		return nil, err
	}
	req.Header.Set("User-Agent", live.DesktopUA)
	req.Header.Set("Content-Type", "application/octet-stream")
	req.Header.Set("Origin", "https://www.huya.com")
	req.Header.Set("Referer", huyaReferer)
	resp, err := p.client.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("huya wup http %d", resp.StatusCode)
	}
	raw, err := io.ReadAll(io.LimitReader(resp.Body, MaxDecompressedBytes))
	if err != nil {
		return nil, err
	}
	return DecodeMessageBoardWUPResponse(raw, p.now()), nil
}
