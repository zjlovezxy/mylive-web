package live

import (
	"fmt"
	"math"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode"
)

const (
	MaxSuperChatRunes          = 240
	MaxRoomSuperChats          = 50
	DefaultSuperChatDurationSc = 60
	maxSuperChatTrackedIDs     = 256
)

// SuperChatItem represents one active paid super chat / message-board card in a live room.
type SuperChatItem struct {
	ID          string
	Platform    Platform
	User        string
	Text        string
	PriceCNY    float64
	DurationSec int
	HeaderColor uint32
	BgColor     uint32
	At          time.Time
	ExpiresAt   time.Time
	Seq         uint64
}

// NormalizeSuperChatPrice rounds positive prices to 2 decimal places; non-positive or NaN returns 0.
func NormalizeSuperChatPrice(v float64) float64 {
	if math.IsNaN(v) || math.IsInf(v, 0) || v <= 0 {
		return 0
	}
	return math.Round(v*100) / 100
}

// FormatSuperChatPrice returns a concise Chinese Yuan badge label such as "¥50", "¥19.9", or "SC".
func FormatSuperChatPrice(price float64) string {
	p := NormalizeSuperChatPrice(price)
	if p <= 0 {
		return "SC"
	}
	if math.Abs(p-math.Round(p)) < 1e-9 {
		return fmt.Sprintf("¥%d", int64(math.Round(p)))
	}
	return "¥" + strconv.FormatFloat(p, 'f', -1, 64)
}

// NormalizeSuperChatText collapses whitespace and caps text at MaxSuperChatRunes.
func NormalizeSuperChatText(raw string) string {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return ""
	}
	var b strings.Builder
	b.Grow(min(len(trimmed), 256))
	inWS := false
	runes := 0
	for _, r := range trimmed {
		if unicode.IsSpace(r) {
			if runes > 0 {
				inWS = true
			}
			continue
		}
		if inWS {
			if runes+1 >= MaxSuperChatRunes {
				break
			}
			b.WriteByte(' ')
			runes++
			inWS = false
		}
		b.WriteRune(r)
		runes++
		if runes >= MaxSuperChatRunes {
			break
		}
	}
	return strings.TrimSpace(b.String())
}

// SuperChatColors returns (headerRGB, bgRGB, accentRGB) by price tier, respecting custom colors when provided.
func SuperChatColors(price float64, customHeader, customBg uint32) (header, bg, accent uint32) {
	p := NormalizeSuperChatPrice(price)
	switch {
	case p >= 1000:
		header, bg, accent = 0xb91c1c, 0x991b1b, 0xfca5a5
	case p >= 500:
		header, bg, accent = 0xbe185d, 0x9d174d, 0xf9a8d4
	case p >= 100:
		header, bg, accent = 0xc2410c, 0x9a3412, 0xfdba74
	case p >= 50:
		header, bg, accent = 0x0f766e, 0x115e59, 0x5eead4
	case p >= 30:
		header, bg, accent = 0x1d4ed8, 0x1e40af, 0x93c5fd
	case p > 0:
		header, bg, accent = 0x0369a1, 0x075985, 0x7dd3fc
	default:
		header, bg, accent = 0xb45309, 0x92400e, 0xfcd34d
	}
	if customHeader != 0 {
		header = customHeader & 0x00ffffff
	}
	if customBg != 0 {
		bg = customBg & 0x00ffffff
	}
	return header, bg, accent
}

// SyntheticSuperChatID builds a deterministic deduplication key when a platform omits an explicit ID.
func SyntheticSuperChatID(platform Platform, user, text string, at time.Time, price float64) string {
	uRunes := []rune(strings.TrimSpace(user))
	if len(uRunes) > 24 {
		uRunes = uRunes[:24]
	}
	tRunes := []rune(strings.TrimSpace(text))
	if len(tRunes) > 32 {
		tRunes = tRunes[:32]
	}
	return fmt.Sprintf("%s:syn:%d:%s:%s:%s", platform, at.Unix(), strconv.FormatFloat(NormalizeSuperChatPrice(price), 'f', -1, 64), string(uRunes), string(tRunes))
}

// SuperChatStore holds one live room's active super chats with deduplication,
// deletion, expiration pruning, and local clear support.
type SuperChatStore struct {
	seq      uint64
	items    []SuperChatItem
	revoked  map[string]time.Time
	cleared  map[string]time.Time
	clearSeq uint64
}

// Reset empties all state when switching rooms or clearing a pane.
func (s *SuperChatStore) Reset() {
	s.seq = 0
	s.items = nil
	s.revoked = nil
	s.cleared = nil
	s.clearSeq = 0
}

// Upsert inserts or refreshes an active SC item. It returns true when a new visible item was added.
func (s *SuperChatStore) Upsert(msg DanmakuMsg, now time.Time) bool {
	if !msg.SuperChat || msg.SuperChatDelete {
		return false
	}
	text := NormalizeSuperChatText(stripSCPrefix(msg.Text))
	if text == "" {
		return false
	}
	at := msg.At
	if at.IsZero() {
		at = now
	}
	price := NormalizeSuperChatPrice(msg.PriceCNY)
	if price <= 0 && msg.Price > 0 {
		price = float64(msg.Price)
	}
	durSec := msg.DurationSec
	if durSec <= 0 {
		durSec = DefaultSuperChatDurationSc
	}
	expiresAt := msg.ExpiresAt
	if expiresAt.IsZero() {
		expiresAt = at.Add(time.Duration(durSec) * time.Second)
	}
	if !expiresAt.After(now) {
		return false
	}
	id := strings.TrimSpace(msg.ID)
	if id == "" {
		id = SyntheticSuperChatID(msg.Platform, msg.User, text, at, price)
	}
	if _, dead := s.revoked[id]; dead {
		return false
	}

	s.seq++
	item := SuperChatItem{
		ID:          id,
		Platform:    msg.Platform,
		User:        strings.TrimSpace(msg.User),
		Text:        text,
		PriceCNY:    price,
		DurationSec: durSec,
		HeaderColor: msg.HeaderColor & 0x00ffffff,
		BgColor:     msg.BgColor & 0x00ffffff,
		At:          at,
		ExpiresAt:   expiresAt,
		Seq:         s.seq,
	}

	existed := false
	for i := range s.items {
		if s.items[i].ID == id {
			existed = true
			if !msg.SuperChatBackfill {
				item.Seq = s.items[i].Seq
				s.items[i] = item
			}
			break
		}
	}
	if !existed {
		s.items = append(s.items, item)
	}
	s.Prune(now)
	slices.SortFunc(s.items, func(a, b SuperChatItem) int {
		if !a.At.Equal(b.At) {
			if a.At.After(b.At) {
				return -1
			}
			return 1
		}
		return strings.Compare(b.ID, a.ID)
	})
	if len(s.items) > MaxRoomSuperChats {
		s.items = s.items[:MaxRoomSuperChats]
	}
	if existed {
		return false
	}
	if exp, hidden := s.cleared[id]; hidden && exp.After(now) {
		return false
	}
	return true
}

// Delete revokes an SC item by ID (e.g. Bilibili SUPER_CHAT_MESSAGE_DELETE).
func (s *SuperChatStore) Delete(id string) bool {
	id = strings.TrimSpace(id)
	if id == "" {
		return false
	}
	if s.revoked == nil {
		s.revoked = make(map[string]time.Time, 8)
	}
	expiry := time.Now().Add(2 * time.Hour)
	for _, it := range s.items {
		if it.ID == id && it.ExpiresAt.After(expiry) {
			expiry = it.ExpiresAt
			break
		}
	}
	s.revoked[id] = expiry
	trimSuperChatIDMap(s.revoked, maxSuperChatTrackedIDs)
	before := len(s.items)
	s.items = slices.DeleteFunc(s.items, func(it SuperChatItem) bool { return it.ID == id })
	return len(s.items) != before
}

// Prune removes expired SC items and expired tracking tombstones at now.
func (s *SuperChatStore) Prune(now time.Time) bool {
	for id, exp := range s.cleared {
		if !exp.After(now) {
			delete(s.cleared, id)
		}
	}
	for id, exp := range s.revoked {
		if !exp.After(now) {
			delete(s.revoked, id)
		}
	}
	if len(s.items) == 0 {
		return false
	}
	before := len(s.items)
	s.items = slices.DeleteFunc(s.items, func(it SuperChatItem) bool {
		return !it.ExpiresAt.After(now)
	})
	return len(s.items) != before
}

// ClearLocal hides all currently stored SC items without blocking newly arriving SC items.
func (s *SuperChatStore) ClearLocal() {
	if len(s.items) == 0 {
		return
	}
	if s.cleared == nil {
		s.cleared = make(map[string]time.Time, len(s.items))
	}
	for _, it := range s.items {
		s.cleared[it.ID] = it.ExpiresAt
		if it.Seq > s.clearSeq {
			s.clearSeq = it.Seq
		}
	}
	trimSuperChatIDMap(s.cleared, maxSuperChatTrackedIDs)
}

func trimSuperChatIDMap(m map[string]time.Time, limit int) {
	if len(m) <= limit {
		return
	}
	type pair struct {
		id  string
		exp time.Time
	}
	entries := make([]pair, 0, len(m))
	for k, v := range m {
		entries = append(entries, pair{id: k, exp: v})
	}
	slices.SortFunc(entries, func(a, b pair) int {
		if a.exp.Before(b.exp) {
			return -1
		}
		if a.exp.After(b.exp) {
			return 1
		}
		return strings.Compare(a.id, b.id)
	})
	for _, e := range entries[:len(entries)-limit] {
		delete(m, e.id)
	}
}

// Visible returns active, non-cleared SC items (newest first) and prunes expired ones.
func (s *SuperChatStore) Visible(now time.Time) []SuperChatItem {
	s.Prune(now)
	if len(s.items) == 0 {
		return nil
	}
	if len(s.cleared) == 0 && s.clearSeq == 0 {
		return s.items
	}
	out := make([]SuperChatItem, 0, len(s.items))
	for _, it := range s.items {
		if _, hidden := s.cleared[it.ID]; hidden {
			continue
		}
		if s.clearSeq > 0 && it.Seq <= s.clearSeq {
			continue
		}
		out = append(out, it)
	}
	return out
}

// NextExpiry returns the earliest remaining duration among visible SC items, or 0 if none.
func (s *SuperChatStore) NextExpiry(now time.Time) time.Duration {
	items := s.Visible(now)
	if len(items) == 0 {
		return 0
	}
	var soonest time.Duration
	for _, it := range items {
		d := it.ExpiresAt.Sub(now)
		if d <= 0 {
			return time.Millisecond
		}
		if soonest == 0 || d < soonest {
			soonest = d
		}
	}
	return soonest
}

func stripSCPrefix(text string) string {
	s := strings.TrimSpace(text)
	if !strings.HasPrefix(s, "[SC") {
		return s
	}
	if end := strings.IndexByte(s, ']'); end > 0 && end < 24 {
		if rest := strings.TrimSpace(s[end+1:]); rest != "" {
			return rest
		}
	}
	return s
}
