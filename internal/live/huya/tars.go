package huya

import (
	"bytes"
	"compress/zlib"
	"encoding/binary"
	"io"
	"strings"
	"sync"
	"unicode"
	"unicode/utf8"

	"mylive-web/internal/live"
)

const (
	MaxTarsDepth         = 16
	MaxTarsCollectionLen = 4096
	MaxDecompressedBytes = 4 << 20
)

const (
	tarsValNone uint8 = iota
	tarsValInt
	tarsValStr
	tarsValBytes
)

type tarsVal struct {
	kind     uint8
	intVal   int64
	bytesVal []byte
}

type tarsFields struct {
	inline  [16]tarsVal
	present uint16
	extra   map[byte]tarsVal
}

func (f *tarsFields) set(tag byte, v tarsVal) {
	if tag < 16 {
		f.inline[tag] = v
		f.present |= 1 << tag
		return
	}
	if f.extra == nil {
		f.extra = make(map[byte]tarsVal, 4)
	}
	f.extra[tag] = v
}

func (f *tarsFields) get(tag byte) (tarsVal, bool) {
	if tag < 16 {
		if (f.present & (1 << tag)) == 0 {
			return tarsVal{}, false
		}
		return f.inline[tag], true
	}
	if f.extra == nil {
		return tarsVal{}, false
	}
	v, ok := f.extra[tag]
	return v, ok
}

func (f *tarsFields) getInt(tag byte) (int64, bool) {
	v, ok := f.get(tag)
	if !ok || v.kind != tarsValInt {
		return 0, false
	}
	return v.intVal, true
}

func (f *tarsFields) getBytes(tag byte) ([]byte, bool) {
	v, ok := f.get(tag)
	if !ok || v.kind != tarsValBytes {
		return nil, false
	}
	return v.bytesVal, true
}

func (f *tarsFields) getStr(tag byte) (string, bool) {
	v, ok := f.get(tag)
	if !ok || v.kind != tarsValStr {
		return "", false
	}
	return string(v.bytesVal), true
}

func TarsWriteHead(dst []byte, tarsType, tag byte) []byte {
	if tag < 15 {
		return append(dst, (tag<<4)|(tarsType&0x0f))
	}
	return append(dst, (15<<4)|(tarsType&0x0f), tag)
}

func TarsWriteInt(dst []byte, tag byte, val int64) []byte {
	switch {
	case val == 0:
		return TarsWriteHead(dst, 12, tag)
	case val >= -128 && val <= 127:
		dst = TarsWriteHead(dst, 0, tag)
		return append(dst, byte(int8(val)))
	case val >= -32_768 && val <= 32_767:
		dst = TarsWriteHead(dst, 1, tag)
		return binary.BigEndian.AppendUint16(dst, uint16(int16(val)))
	case val >= -2_147_483_648 && val <= 2_147_483_647:
		dst = TarsWriteHead(dst, 2, tag)
		return binary.BigEndian.AppendUint32(dst, uint32(int32(val)))
	default:
		dst = TarsWriteHead(dst, 3, tag)
		return binary.BigEndian.AppendUint64(dst, uint64(val))
	}
}

func TarsWriteStr(dst []byte, tag byte, s string) []byte {
	if len(s) < 256 {
		dst = TarsWriteHead(dst, 6, tag)
		dst = append(dst, byte(len(s)))
		return append(dst, s...)
	}
	dst = TarsWriteHead(dst, 7, tag)
	dst = binary.BigEndian.AppendUint32(dst, uint32(len(s)))
	return append(dst, s...)
}

func TarsWriteBytes(dst []byte, tag byte, payload []byte) []byte {
	dst = TarsWriteHead(dst, 13, tag)
	dst = TarsWriteHead(dst, 0, 0)
	dst = TarsWriteInt(dst, 0, int64(len(payload)))
	return append(dst, payload...)
}

func EncodeJoin(ayyuid string) []byte {
	groupReq := make([]byte, 0, 32+2*len(ayyuid))
	groupReq = TarsWriteHead(groupReq, 9, 0)
	groupReq = TarsWriteInt(groupReq, 0, 2)
	groupReq = TarsWriteStr(groupReq, 0, "live:"+ayyuid)
	groupReq = TarsWriteStr(groupReq, 0, "chat:"+ayyuid)
	groupReq = TarsWriteStr(groupReq, 1, "")

	cmd := make([]byte, 0, 12+len(groupReq))
	cmd = TarsWriteInt(cmd, 0, 16)
	cmd = TarsWriteBytes(cmd, 1, groupReq)
	return cmd
}

func EncodeHeartbeat() []byte {
	cmd := make([]byte, 0, 8)
	cmd = TarsWriteInt(cmd, 0, 1)
	cmd = TarsWriteBytes(cmd, 1, nil)
	return cmd
}

func tarsReadHead(buf []byte, pos *int) (tarsType, tag byte, ok bool) {
	if *pos >= len(buf) {
		return 0, 0, false
	}
	b := buf[*pos]
	*pos++
	t := b & 0x0f
	tg := (b & 0xf0) >> 4
	if tg == 15 {
		if *pos >= len(buf) {
			return 0, 0, false
		}
		tg = buf[*pos]
		*pos++
	}
	return t, tg, true
}

func tarsReadInt(buf []byte, pos *int, t byte) (int64, bool) {
	rem := len(buf) - *pos
	switch t {
	case 12:
		return 0, true
	case 0:
		if rem < 1 {
			return 0, false
		}
		v := int64(int8(buf[*pos]))
		*pos++
		return v, true
	case 1:
		if rem < 2 {
			return 0, false
		}
		v := int64(int16(binary.BigEndian.Uint16(buf[*pos : *pos+2])))
		*pos += 2
		return v, true
	case 2:
		if rem < 4 {
			return 0, false
		}
		v := int64(int32(binary.BigEndian.Uint32(buf[*pos : *pos+4])))
		*pos += 4
		return v, true
	case 3:
		if rem < 8 {
			return 0, false
		}
		v := int64(binary.BigEndian.Uint64(buf[*pos : *pos+8]))
		*pos += 8
		return v, true
	default:
		return 0, false
	}
}

func tarsSkipField(buf []byte, pos *int, t byte, depth int) bool {
	if depth > MaxTarsDepth {
		return false
	}
	rem := len(buf) - *pos
	switch t {
	case 12, 11:
		return true
	case 0:
		if rem < 1 {
			return false
		}
		*pos++
		return true
	case 1:
		if rem < 2 {
			return false
		}
		*pos += 2
		return true
	case 2, 4:
		if rem < 4 {
			return false
		}
		*pos += 4
		return true
	case 3, 5:
		if rem < 8 {
			return false
		}
		*pos += 8
		return true
	case 6:
		if rem < 1 {
			return false
		}
		l := int(buf[*pos])
		if rem-1 < l {
			return false
		}
		*pos += 1 + l
		return true
	case 7:
		if rem < 4 {
			return false
		}
		l := uint64(binary.BigEndian.Uint32(buf[*pos : *pos+4]))
		if l > uint64(rem-4) {
			return false
		}
		*pos += 4 + int(l)
		return true
	case 8:
		st, _, ok := tarsReadHead(buf, pos)
		if !ok {
			return false
		}
		size, ok := tarsReadInt(buf, pos, st)
		if !ok || size < 0 || size > MaxTarsCollectionLen {
			return false
		}
		count := int(size) * 2
		for i := 0; i < count; i++ {
			ft, _, ok := tarsReadHead(buf, pos)
			if !ok || !tarsSkipField(buf, pos, ft, depth+1) {
				return false
			}
		}
		return true
	case 9:
		st, _, ok := tarsReadHead(buf, pos)
		if !ok {
			return false
		}
		length, ok := tarsReadInt(buf, pos, st)
		if !ok || length < 0 || length > MaxTarsCollectionLen {
			return false
		}
		count := int(length)
		for i := 0; i < count; i++ {
			ft, _, ok := tarsReadHead(buf, pos)
			if !ok || !tarsSkipField(buf, pos, ft, depth+1) {
				return false
			}
		}
		return true
	case 10:
		for *pos < len(buf) {
			ft, _, ok := tarsReadHead(buf, pos)
			if !ok {
				return false
			}
			if ft == 11 {
				return true
			}
			if !tarsSkipField(buf, pos, ft, depth+1) {
				return false
			}
		}
		return false
	case 13:
		if _, _, ok := tarsReadHead(buf, pos); !ok {
			return false
		}
		lt, _, ok := tarsReadHead(buf, pos)
		if !ok {
			return false
		}
		length, ok := tarsReadInt(buf, pos, lt)
		if !ok || length < 0 || length > int64(len(buf)-*pos) {
			return false
		}
		*pos += int(length)
		return true
	default:
		return false
	}
}

func tarsReadFields(buf []byte, dst *tarsFields) {
	pos := 0
	for pos < len(buf) {
		t, tag, ok := tarsReadHead(buf, &pos)
		if !ok || t == 11 {
			break
		}
		switch t {
		case 0, 1, 2, 3, 12:
			v, ok := tarsReadInt(buf, &pos, t)
			if !ok {
				return
			}
			dst.set(tag, tarsVal{kind: tarsValInt, intVal: v})
		case 6:
			if pos >= len(buf) {
				return
			}
			l := int(buf[pos])
			pos++
			if len(buf)-pos < l {
				return
			}
			slice := buf[pos : pos+l]
			pos += l
			if utf8.Valid(slice) {
				dst.set(tag, tarsVal{kind: tarsValStr, bytesVal: slice})
			}
		case 7:
			if len(buf)-pos < 4 {
				return
			}
			l := uint64(binary.BigEndian.Uint32(buf[pos : pos+4]))
			pos += 4
			if l > uint64(len(buf)-pos) {
				return
			}
			slice := buf[pos : pos+int(l)]
			pos += int(l)
			if utf8.Valid(slice) {
				dst.set(tag, tarsVal{kind: tarsValStr, bytesVal: slice})
			}
		case 13:
			if _, _, ok := tarsReadHead(buf, &pos); !ok {
				return
			}
			lt, _, ok := tarsReadHead(buf, &pos)
			if !ok {
				return
			}
			length, ok := tarsReadInt(buf, &pos, lt)
			if !ok || length < 0 || length > int64(len(buf)-pos) {
				return
			}
			slice := buf[pos : pos+int(length)]
			pos += int(length)
			dst.set(tag, tarsVal{kind: tarsValBytes, bytesVal: slice})
		case 10:
			subStart := pos
			depth := 1
			lastStructEnd := pos
			valid := true
			for pos < len(buf) && depth > 0 {
				beforeHead := pos
				ht, _, ok := tarsReadHead(buf, &pos)
				if !ok {
					valid = false
					break
				}
				switch ht {
				case 10:
					depth++
					if depth > MaxTarsDepth {
						valid = false
					}
				case 11:
					depth--
					if depth == 0 {
						lastStructEnd = beforeHead
					}
				default:
					if !tarsSkipField(buf, &pos, ht, depth) {
						valid = false
					}
				}
				if !valid {
					break
				}
			}
			if !valid || depth != 0 || lastStructEnd < subStart || lastStructEnd > len(buf) {
				return
			}
			dst.set(tag, tarsVal{kind: tarsValBytes, bytesVal: buf[subStart:lastStructEnd]})
		default:
			if !tarsSkipField(buf, &pos, t, 0) {
				return
			}
		}
	}
}

var (
	zlibReaderPool sync.Pool
	zlibBufPool    = sync.Pool{
		New: func() any {
			return bytes.NewBuffer(make([]byte, 0, 4096))
		},
	}
)

func inflateBoundedZlib(raw []byte, dst *bytes.Buffer) ([]byte, bool) {
	var br bytes.Reader
	br.Reset(raw)

	var zr io.ReadCloser
	if pooled := zlibReaderPool.Get(); pooled != nil {
		rc := pooled.(io.ReadCloser)
		if resetter, ok := rc.(zlib.Resetter); ok {
			if err := resetter.Reset(&br, nil); err != nil {
				return nil, false
			}
			zr = rc
		}
	}
	if zr == nil {
		rc, err := zlib.NewReader(&br)
		if err != nil {
			return nil, false
		}
		zr = rc
	}

	dst.Reset()
	_, rerr := dst.ReadFrom(io.LimitReader(zr, MaxDecompressedBytes+1))
	cerr := zr.Close()
	if rerr == nil && cerr == nil {
		zlibReaderPool.Put(zr)
	}
	if rerr != nil || dst.Len() > MaxDecompressedBytes {
		return nil, false
	}
	return dst.Bytes(), true
}

func DecodeFrame(buf []byte) []live.DanmakuMsg {
	return DecodeFrameInto(buf, nil)
}

func DecodeFrameInto(buf []byte, out []live.DanmakuMsg) []live.DanmakuMsg {
	var cf tarsFields
	tarsReadFields(buf, &cf)

	cmdType, ok := cf.getInt(0)
	if !ok || (cmdType != 7 && cmdType != 22) {
		return out
	}
	vData, ok := cf.getBytes(1)
	if !ok {
		return out
	}

	var pf tarsFields
	tarsReadFields(vData, &pf)
	uri, _ := pf.getInt(1)
	if uri != 1400 {
		return out
	}
	rawPayload, ok := pf.getBytes(2)
	if !ok {
		return out
	}
	protoType, _ := pf.getInt(4)

	payloadSlice := rawPayload
	if protoType == 1 {
		zbuf := zlibBufPool.Get().(*bytes.Buffer)
		defer func() {
			if zbuf.Cap() <= 64<<10 {
				zlibBufPool.Put(zbuf)
			}
		}()
		inflated, ok := inflateBoundedZlib(rawPayload, zbuf)
		if !ok {
			return out
		}
		payloadSlice = inflated
	}

	var notice tarsFields
	tarsReadFields(payloadSlice, &notice)
	rawContent, ok := notice.getStr(3)
	if !ok {
		return out
	}
	clean := normalizeText(rawContent)
	if clean == "" {
		return out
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
		return out
	}

	var color uint32
	if fmtBuf, ok := notice.getBytes(6); ok {
		var ff tarsFields
		tarsReadFields(fmtBuf, &ff)
		if c, ok := ff.getInt(0); ok && c > 0 && c != 0xffffff {
			color = uint32(c) & 0x00ffffff
		}
	}

	return append(out, live.DanmakuMsg{
		Platform: live.PlatformHuya,
		User:     nick,
		Text:     clean,
		Color:    color,
	})
}

func normalizeText(raw string) string {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return ""
	}
	if len(trimmed) <= 80 &&
		strings.IndexAny(trimmed, "\t\n\r") < 0 &&
		!strings.Contains(trimmed, "  ") {
		return trimmed
	}

	var out strings.Builder
	limit := len(trimmed)
	if limit > 120 {
		limit = 120
	}
	out.Grow(limit)

	inWS := false
	runeCount := 0
	for _, ch := range trimmed {
		if unicode.IsSpace(ch) {
			if runeCount > 0 {
				inWS = true
			}
			continue
		}
		if inWS {
			out.WriteByte(' ')
			runeCount++
			inWS = false
			if runeCount >= 80 {
				break
			}
		}
		out.WriteRune(ch)
		runeCount++
		if runeCount >= 80 {
			break
		}
	}
	return out.String()
}
