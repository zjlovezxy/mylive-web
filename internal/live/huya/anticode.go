package huya

import (
	"crypto/md5"
	"encoding/hex"
	"strconv"
	"strings"
	"unicode/utf8"
)

const huyaSDKVersion = "2401090219"

// BuildAnticode signs a Huya stream anti-code query string.
func BuildAnticode(streamName, rawAntiCode, ratioBitrate, codec string, nowMs int64, randOffset uint32) string {
	normalized := rawAntiCode
	if strings.Contains(rawAntiCode, "&amp;") {
		normalized = strings.ReplaceAll(rawAntiCode, "&amp;", "&")
	}

	var (
		ctypeVal, tVal, fsVal, wsSecretVal, fmVal         string
		seenCtype, seenT, seenFs, seenWsSecret, seenFmKey bool
	)

	rem := normalized
	for rem != "" {
		var pair string
		if idx := strings.IndexByte(rem, '&'); idx >= 0 {
			pair = rem[:idx]
			rem = rem[idx+1:]
		} else {
			pair = rem
			rem = ""
		}
		if pair == "" {
			continue
		}
		kRaw, vRaw, _ := strings.Cut(pair, "=")
		switch percentDecodeForm(kRaw) {
		case "ctype":
			if !seenCtype {
				seenCtype = true
				ctypeVal = percentDecodeForm(vRaw)
			}
		case "t":
			if !seenT {
				seenT = true
				tVal = percentDecodeForm(vRaw)
			}
		case "fs":
			if !seenFs {
				seenFs = true
				fsVal = percentDecodeForm(vRaw)
			}
		case "wsSecret":
			if !seenWsSecret {
				seenWsSecret = true
				wsSecretVal = percentDecodeForm(vRaw)
			}
		case "fm":
			if !seenFmKey {
				seenFmKey = true
				fmVal = percentDecodeForm(vRaw)
			}
		}
	}

	var numBuf [32]byte
	wsTime := string(strconv.AppendInt(numBuf[:0], (nowMs/1000)+21600, 16))
	uidNum := int64(1_460_000_000_000) + int64(randOffset%100_000_000)
	uid := string(strconv.AppendInt(numBuf[:0], uidNum, 10))
	seqid := string(strconv.AppendInt(numBuf[:0], uidNum+nowMs, 10))
	sdkSid := string(strconv.AppendInt(numBuf[:0], nowMs, 10))

	ctype := ctypeVal
	if ctype == "" {
		ctype = "huya_live"
	}
	t := tVal
	if t == "" {
		t = "100"
	}
	fs := fsVal
	if fs == "" {
		fs = "bgct"
	}

	wsSecret := wsSecretVal
	if fmVal != "" {
		fmDecoded, ok := decodeURIComponentStrict(fmVal)
		if !ok {
			fmDecoded = fmVal
		}
		var b64Stack [96]byte
		decodedBytes := decodeNodeBase64(fmDecoded, b64Stack[:0])
		fmStr := fromUTF8Lossy(decodedBytes)
		prefix, _, _ := strings.Cut(fmStr, "_")

		var hashInput [256]byte
		hi := hashInput[:0]
		hi = append(hi, seqid...)
		hi = append(hi, '|')
		hi = append(hi, ctype...)
		hi = append(hi, '|')
		hi = append(hi, t...)
		ssSum := md5.Sum(hi)
		var ssHex [32]byte
		hex.Encode(ssHex[:], ssSum[:])

		hi = hashInput[:0]
		hi = append(hi, prefix...)
		hi = append(hi, '_')
		hi = append(hi, uid...)
		hi = append(hi, '_')
		hi = append(hi, streamName...)
		hi = append(hi, '_')
		hi = append(hi, ssHex[:]...)
		hi = append(hi, '_')
		hi = append(hi, wsTime...)
		wsSum := md5.Sum(hi)
		var wsHex [32]byte
		hex.Encode(wsHex[:], wsSum[:])
		wsSecret = string(wsHex[:])
	}

	codecVal := codec
	if codecVal == "" {
		codecVal = "264"
	}

	var out strings.Builder
	out.Grow(240)
	writeFormKV(&out, "wsSecret", wsSecret, true)
	writeFormKV(&out, "wsTime", wsTime, false)
	writeFormKV(&out, "seqid", seqid, false)
	writeFormKV(&out, "ctype", ctype, false)
	writeFormKV(&out, "ver", "1", false)
	writeFormKV(&out, "fs", fs, false)
	writeFormKV(&out, "u", uid, false)
	writeFormKV(&out, "t", t, false)
	writeFormKV(&out, "sv", huyaSDKVersion, false)
	writeFormKV(&out, "sdk_sid", sdkSid, false)
	writeFormKV(&out, "codec", codecVal, false)
	if ratioBitrate != "" && ratioBitrate != "0" {
		writeFormKV(&out, "ratio", ratioBitrate, false)
	}
	return out.String()
}

func writeFormKV(b *strings.Builder, k, v string, first bool) {
	if !first {
		b.WriteByte('&')
	}
	writeFormComponent(b, k)
	b.WriteByte('=')
	writeFormComponent(b, v)
}

func writeFormComponent(b *strings.Builder, input string) {
	const hexUpper = "0123456789ABCDEF"
	for i := 0; i < len(input); i++ {
		c := input[i]
		switch {
		case (c >= 'A' && c <= 'Z') || (c >= 'a' && c <= 'z') || (c >= '0' && c <= '9') ||
			c == '-' || c == '_' || c == '.' || c == '*':
			b.WriteByte(c)
		case c == ' ':
			b.WriteByte('+')
		default:
			b.WriteByte('%')
			b.WriteByte(hexUpper[c>>4])
			b.WriteByte(hexUpper[c&0x0f])
		}
	}
}

func unhex(c byte) (byte, bool) {
	switch {
	case c >= '0' && c <= '9':
		return c - '0', true
	case c >= 'a' && c <= 'f':
		return c - 'a' + 10, true
	case c >= 'A' && c <= 'F':
		return c - 'A' + 10, true
	default:
		return 0, false
	}
}

func percentDecodeForm(input string) string {
	if strings.IndexByte(input, '%') < 0 && strings.IndexByte(input, '+') < 0 {
		return input
	}
	var stack [128]byte
	var out []byte
	if len(input) <= len(stack) {
		out = stack[:0]
	} else {
		out = make([]byte, 0, len(input))
	}
	for i := 0; i < len(input); {
		c := input[i]
		if c == '%' && i+2 < len(input) {
			h, ok1 := unhex(input[i+1])
			l, ok2 := unhex(input[i+2])
			if ok1 && ok2 {
				out = append(out, (h<<4)|l)
				i += 3
				continue
			}
		} else if c == '+' {
			out = append(out, ' ')
			i++
			continue
		}
		out = append(out, c)
		i++
	}
	return fromUTF8Lossy(out)
}

func decodeURIComponentStrict(input string) (string, bool) {
	if strings.IndexByte(input, '%') < 0 {
		if !utf8.ValidString(input) {
			return "", false
		}
		return input, true
	}
	var stack [128]byte
	var out []byte
	if len(input) <= len(stack) {
		out = stack[:0]
	} else {
		out = make([]byte, 0, len(input))
	}
	for i := 0; i < len(input); {
		if input[i] == '%' {
			if i+2 >= len(input) {
				return "", false
			}
			h, ok1 := unhex(input[i+1])
			l, ok2 := unhex(input[i+2])
			if !ok1 || !ok2 {
				return "", false
			}
			out = append(out, (h<<4)|l)
			i += 3
		} else {
			out = append(out, input[i])
			i++
		}
	}
	if !utf8.Valid(out) {
		return "", false
	}
	return string(out), true
}

func decodeNodeBase64(input string, dst []byte) []byte {
	var sextetStack [128]byte
	var sextets []byte
	if len(input) <= len(sextetStack) {
		sextets = sextetStack[:0]
	} else {
		sextets = make([]byte, 0, len(input))
	}
	for i := 0; i < len(input); i++ {
		b := input[i]
		var val byte
		switch {
		case b == '=':
			i = len(input)
			continue
		case b >= 'A' && b <= 'Z':
			val = b - 'A'
		case b >= 'a' && b <= 'z':
			val = b - 'a' + 26
		case b >= '0' && b <= '9':
			val = b - '0' + 52
		case b == '+' || b == '-':
			val = 62
		case b == '/' || b == '_':
			val = 63
		default:
			continue
		}
		sextets = append(sextets, val)
	}

	needed := (len(sextets) * 3) / 4
	out := dst
	if cap(out) < needed {
		out = make([]byte, 0, needed)
	}
	n := len(sextets)
	full := (n / 4) * 4
	for i := 0; i < full; i += 4 {
		c0, c1, c2, c3 := sextets[i], sextets[i+1], sextets[i+2], sextets[i+3]
		out = append(out, (c0<<2)|(c1>>4), (c1<<4)|(c2>>2), (c2<<6)|c3)
	}
	rem := sextets[full:]
	switch len(rem) {
	case 2:
		out = append(out, (rem[0]<<2)|(rem[1]>>4))
	case 3:
		out = append(out, (rem[0]<<2)|(rem[1]>>4), (rem[1]<<4)|(rem[2]>>2))
	}
	return out
}

// fromUTF8Lossy matches WHATWG / Rust String::from_utf8_lossy maximal-subpart U+FFFD replacement.
func fromUTF8Lossy(b []byte) string {
	if utf8.Valid(b) {
		return string(b)
	}
	var sb strings.Builder
	sb.Grow(len(b) + 6)
	for i := 0; i < len(b); {
		r, size := utf8.DecodeRune(b[i:])
		if r != utf8.RuneError || size > 1 {
			sb.WriteRune(r)
			i += size
			continue
		}
		sb.WriteRune(utf8.RuneError)
		i += utf8MaximalInvalidSubpart(b[i:])
	}
	return sb.String()
}

func utf8MaximalInvalidSubpart(b []byte) int {
	if len(b) < 2 {
		return 1
	}
	b0, b1 := b[0], b[1]
	switch {
	case b0 == 0xE0:
		if b1 >= 0xA0 && b1 <= 0xBF {
			return 2
		}
	case b0 >= 0xE1 && b0 <= 0xEC, b0 >= 0xEE && b0 <= 0xEF:
		if b1 >= 0x80 && b1 <= 0xBF {
			return 2
		}
	case b0 == 0xED:
		if b1 >= 0x80 && b1 <= 0x9F {
			return 2
		}
	case b0 == 0xF0:
		if b1 >= 0x90 && b1 <= 0xBF {
			if len(b) >= 3 && b[2] >= 0x80 && b[2] <= 0xBF {
				return 3
			}
			return 2
		}
	case b0 >= 0xF1 && b0 <= 0xF3:
		if b1 >= 0x80 && b1 <= 0xBF {
			if len(b) >= 3 && b[2] >= 0x80 && b[2] <= 0xBF {
				return 3
			}
			return 2
		}
	case b0 == 0xF4:
		if b1 >= 0x80 && b1 <= 0x8F {
			if len(b) >= 3 && b[2] >= 0x80 && b[2] <= 0xBF {
				return 3
			}
			return 2
		}
	}
	return 1
}
