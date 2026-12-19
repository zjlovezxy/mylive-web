package live

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"time"
	"unicode/utf8"
)

const BackupSchema = "yourown-live-backup-v1"

var DefaultGroups = []string{"全部", "LOL", "王者", "户外", "娱乐", "综合"}

type Channel struct {
	Programme, Artwork string `json:"-"`
	// FromAccount marks a room a signed-in platform account follows, shown
	// beside the subscriptions but never saved with them.
	FromAccount  bool     `json:"-"`
	ID           string   `json:"id"`
	Platform     Platform `json:"platform"`
	RoomID       string   `json:"roomId"`
	Name         string   `json:"name"`
	Group        string   `json:"group"`
	URL          string   `json:"url"`
	Pinned       bool     `json:"pinned"`
	RemarkLocked bool     `json:"remarkLocked,omitempty"`
	GroupLocked  bool     `json:"groupLocked,omitempty"`
	CreatedAt    int64    `json:"createdAt"`
}

type groupSynonymRule struct {
	groupAliases    *regexp.Regexp
	contentPatterns *regexp.Regexp
}

var groupSynonymRules = []groupSynonymRule{
	{
		groupAliases:    regexp.MustCompile(`(?i)^(lol|英雄联盟|lpl|联盟)$`),
		contentPatterns: regexp.MustCompile(`(?i)(英雄联盟|\blol\b|\blpl\b|\blck\b|\bmsi\b|云顶之弈|金铲铲|峡谷之巅|召唤师峡谷|世界赛|全球总决赛)`),
	},
	{
		groupAliases:    regexp.MustCompile(`(?i)^(王者|王者荣耀|kpl|农药)$`),
		contentPatterns: regexp.MustCompile(`(?i)(王者荣耀|\bkpl\b|王者峡谷|巅峰赛|农药)`),
	},
	{
		groupAliases:    regexp.MustCompile(`(?i)^(户外|生活|美食|旅游|钓鱼)$`),
		contentPatterns: regexp.MustCompile(`(?i)(户外|美食|探店|旅游|旅行|赶海|钓鱼|骑行|自驾|日常|生活分享|运动|健身|萌宠)`),
	},
	{
		groupAliases:    regexp.MustCompile(`(?i)^(娱乐|星秀|颜值|唱歌|音乐|舞蹈|一起看|影视|脱口秀|聊天)$`),
		contentPatterns: regexp.MustCompile(`(?i)(娱乐|星秀|颜值|唱歌|音乐|歌会|电台|舞蹈|一起看|影视|电影|脱口秀|相声|聊天|交友|配音|助眠)`),
	},
	{
		groupAliases:    regexp.MustCompile(`(?i)^(dota2?|刀塔)$`),
		contentPatterns: regexp.MustCompile(`(?i)(dota\s*2|dota|刀塔|ti\d+|中单|天梯)`),
	},
	{
		groupAliases:    regexp.MustCompile(`(?i)^(cs2?|csgo|反恐精英)$`),
		contentPatterns: regexp.MustCompile(`(?i)(\bcs2\b|\bcsgo\b|反恐精英|完美平台|faceit|major)`),
	},
	{
		groupAliases:    regexp.MustCompile(`(?i)^(瓦|无畏契约|valorant)$`),
		contentPatterns: regexp.MustCompile(`(?i)(无畏契约|valorant|瓦罗兰特|\bvct\b)`),
	},
	{
		groupAliases:    regexp.MustCompile(`(?i)^(fps|射击|枪战)$`),
		contentPatterns: regexp.MustCompile(`(?i)(\bfps\b|射击|cs2|csgo|无畏契约|valorant|绝地求生|pubg|apex|三角洲|穿越火线|\bcf\b|逃离塔科夫|和平精英|守望先锋|使命召唤|暗区突围)`),
	},
	{
		groupAliases:    regexp.MustCompile(`(?i)^(吃鸡|pubg|绝地求生|和平精英)$`),
		contentPatterns: regexp.MustCompile(`(?i)(绝地求生|\bpubg\b|和平精英|吃鸡)`),
	},
	{
		groupAliases:    regexp.MustCompile(`(?i)^(三角洲|三角洲行动)$`),
		contentPatterns: regexp.MustCompile(`(?i)(三角洲行动|三角洲)`),
	},
	{
		groupAliases:    regexp.MustCompile(`(?i)^(apex)$`),
		contentPatterns: regexp.MustCompile(`(?i)(\bapex\b|apex英雄)`),
	},
	{
		groupAliases:    regexp.MustCompile(`(?i)^(二次元|虚拟|vtb|vup|虚拟主播)$`),
		contentPatterns: regexp.MustCompile(`(?i)(虚拟主播|虚拟偶像|\bvtuber\b|\bvup\b|二次元|原神|星穹铁道|崩坏|鸣潮|绝区零|明日方舟|碧蓝航线)`),
	},
	{
		groupAliases:    regexp.MustCompile(`(?i)^(单机|主机|steam|独立游戏)$`),
		contentPatterns: regexp.MustCompile(`(?i)(单机|主机|steam|黑神话|艾尔登|塞尔达|恐怖游戏|我的世界|minecraft|\bgta\b|饥荒|泰拉瑞亚|博德之门|怪物猎人|魂系)`),
	},
	{
		groupAliases:    regexp.MustCompile(`(?i)^(赛事|比赛|电竞)$`),
		contentPatterns: regexp.MustCompile(`(?i)(游戏赛事|官方赛事|总决赛|\blpl\b|\blck\b|\bkpl\b|major|锦标赛)`),
	},
	{
		groupAliases:    regexp.MustCompile(`(?i)^(棋牌|麻将|卡牌|桌游)$`),
		contentPatterns: regexp.MustCompile(`(?i)(棋牌|斗地主|麻将|象棋|围棋|炉石传说|三国杀|狼人杀|雀魂|鹅鸭杀)`),
	},
	{
		groupAliases:    regexp.MustCompile(`(?i)^(体育|足球|篮球|nba)$`),
		contentPatterns: regexp.MustCompile(`(?i)(体育|\bnba\b|足球|篮球|英超|欧冠|中超|网球|乒乓球|羽毛球|f1|斯诺克)`),
	},
}

func MatchGroup(category, title, anchor string, availableGroups []string) string {
	candidates := make([]string, 0, len(availableGroups))
	for _, g := range availableGroups {
		if g != "" && g != "全部" && g != "综合" && g != "未分组" {
			candidates = append(candidates, g)
		}
	}
	if len(candidates) == 0 {
		return ""
	}

	category = strings.TrimSpace(category)
	title = strings.TrimSpace(title)
	anchor = strings.TrimSpace(anchor)

	var parts []string
	if category != "" {
		parts = append(parts, category)
	}
	if title != "" {
		parts = append(parts, title)
	}
	if anchor != "" {
		parts = append(parts, anchor)
	}
	combined := strings.Join(parts, " ")
	if combined == "" {
		return ""
	}

	catLower := strings.ToLower(category)
	combinedLower := strings.ToLower(combined)

	if catLower != "" {
		for _, g := range candidates {
			if strings.EqualFold(g, category) {
				return g
			}
		}
		for _, g := range candidates {
			if utf8.RuneCountInString(g) >= 2 {
				gLower := strings.ToLower(g)
				if strings.Contains(catLower, gLower) || strings.Contains(gLower, catLower) {
					return g
				}
			}
		}
	}

	texts := []string{combined}
	if category != "" {
		texts = []string{category, combined}
	}
	for _, text := range texts {
		for _, rule := range groupSynonymRules {
			if !rule.contentPatterns.MatchString(text) {
				continue
			}
			for _, g := range candidates {
				if rule.groupAliases.MatchString(strings.TrimSpace(g)) {
					return g
				}
			}
		}
	}

	for _, g := range candidates {
		if utf8.RuneCountInString(g) >= 2 && strings.Contains(combinedLower, strings.ToLower(g)) {
			return g
		}
	}
	return ""
}

func FallbackGroup(selectableGroups []string) string {
	for _, g := range selectableGroups {
		if g == "综合" {
			return "综合"
		}
	}
	if len(selectableGroups) > 0 && selectableGroups[0] != "" {
		return selectableGroups[0]
	}
	return "未分组"
}

func VisibleGroups(customGroups, hiddenDefaultGroups []string, channels []Channel) []string {
	hidden := make(map[string]struct{}, len(hiddenDefaultGroups))
	for _, g := range hiddenDefaultGroups {
		if g != "" && g != "全部" {
			hidden[g] = struct{}{}
		}
	}
	seen := map[string]struct{}{"全部": {}}
	out := []string{"全部"}
	add := func(g string) {
		if g == "" || g == "全部" {
			return
		}
		if _, ok := seen[g]; ok {
			return
		}
		seen[g] = struct{}{}
		out = append(out, g)
	}
	for _, g := range DefaultGroups {
		if _, isHidden := hidden[g]; !isHidden {
			add(g)
		}
	}
	for _, g := range customGroups {
		add(g)
	}
	for _, ch := range channels {
		if _, isHidden := hidden[ch.Group]; !isHidden {
			add(ch.Group)
		}
	}
	return out
}

func NormalizeWebDedupURL(rawURL string) string {
	trimmed := strings.TrimSpace(rawURL)
	if trimmed == "" {
		return ""
	}
	var parsed *url.URL
	if hasHTTPScheme(trimmed) {
		if u, err := url.Parse(trimmed); err == nil && u.Hostname() != "" {
			scheme := strings.ToLower(u.Scheme)
			if scheme == "http" || scheme == "https" {
				parsed = u
			}
		}
	}
	if parsed == nil {
		norm := NormalizeWebURL(trimmed)
		if norm == "" {
			return ""
		}
		u, err := url.Parse(norm)
		if err != nil {
			return ""
		}
		parsed = u
	}

	scheme := strings.ToLower(parsed.Scheme)
	host := normalizeHostPort(scheme, parsed.Host)
	auth := ""
	if parsed.User != nil && parsed.User.Username() != "" {
		if pw, ok := parsed.User.Password(); ok && pw != "" {
			auth = parsed.User.Username() + ":" + pw + "@"
		} else {
			auth = parsed.User.Username() + "@"
		}
	}
	normPath := strings.TrimRight(parsed.Path, "/")
	if normPath == "" {
		normPath = "/"
	}
	var b strings.Builder
	b.WriteString(scheme)
	b.WriteString("://")
	b.WriteString(auth)
	b.WriteString(host)
	b.WriteString(normPath)
	if parsed.RawQuery != "" {
		b.WriteByte('?')
		b.WriteString(parsed.RawQuery)
	}
	if parsed.Fragment != "" {
		b.WriteByte('#')
		b.WriteString(parsed.Fragment)
	}
	return b.String()
}

// followTarget applies the same identity rules to new follows and restored backups.
func followTarget(platform Platform, roomID, rawURL string) (string, string, error) {
	roomID, rawURL = strings.TrimSpace(roomID), strings.TrimSpace(rawURL)
	if platform == PlatformYouTube {
		// A saved channel must not point at one particular broadcast or an arbitrary host.
		parsed := parseChannelInput(platform, roomID, "")
		if !parsed.OK {
			return "", "", errFromParsedInput(parsed)
		}
		if parsed.VideoID != "" {
			return "", "", errors.New("live: YouTube 订阅需要频道 ID 或 @用户名")
		}
		return parsed.RoomID, parsed.URL, nil
	}
	if rawURL == "" && IsLivePlatform(platform) && roomID != "" {
		rawURL = CanonicalURL(platform, roomID)
	}
	if roomID == "" && platform == PlatformWeb && rawURL != "" {
		roomID = BuildWebRoomID(rawURL)
	}
	if roomID == "" || rawURL == "" {
		return "", "", errors.New("live: channel requires roomId and url")
	}
	return roomID, rawURL, nil
}

func ChannelDedupKey(ch Channel) string {
	if ch.Platform == PlatformWeb {
		norm := NormalizeWebDedupURL(ch.URL)
		if norm == "" {
			norm = NormalizeWebDedupURL(ch.RoomID)
		}
		if norm != "" {
			return "web:" + norm
		}
		fb := strings.TrimSpace(ch.URL)
		if fb == "" {
			fb = strings.ToLower(strings.TrimSpace(ch.RoomID))
		}
		return "web:" + fb
	}
	return string(ch.Platform) + ":" + roomIDKey(ch.Platform, ch.RoomID)
}

func createUniqueChannelID(platform Platform, roomID string, existingIDs map[string]struct{}, preferredID string, nowMs int64) string {
	if pref := strings.TrimSpace(preferredID); pref != "" {
		if _, exists := existingIDs[pref]; !exists {
			return pref
		}
	}
	base := fmt.Sprintf("%s-%s-%d", platform, roomID, nowMs)
	if _, exists := existingIDs[base]; !exists {
		return base
	}
	for seq := 1; ; seq++ {
		cand := fmt.Sprintf("%s-%d", base, seq)
		if _, exists := existingIDs[cand]; !exists {
			return cand
		}
	}
}

type MergeResult struct {
	ToAdd   []Channel `json:"toAdd"`
	Added   int       `json:"added"`
	Skipped int       `json:"skipped"`
}

func MergeImported(existing, imported []Channel, nowMs int64) MergeResult {
	if nowMs <= 0 {
		nowMs = time.Now().UnixMilli()
	}
	existingKeys := make(map[string]struct{}, len(existing)+len(imported))
	existingIDs := make(map[string]struct{}, len(existing)+len(imported))
	for _, c := range existing {
		existingKeys[ChannelDedupKey(c)] = struct{}{}
		if c.ID != "" {
			existingIDs[c.ID] = struct{}{}
		}
	}

	var toAdd []Channel
	skipped := 0
	for _, ch := range imported {
		key := ChannelDedupKey(ch)
		if _, dup := existingKeys[key]; dup {
			skipped++
			continue
		}
		existingKeys[key] = struct{}{}
		nextID := createUniqueChannelID(ch.Platform, ch.RoomID, existingIDs, ch.ID, nowMs)
		existingIDs[nextID] = struct{}{}
		ch.ID = nextID
		toAdd = append(toAdd, ch)
	}
	return MergeResult{
		ToAdd:   toAdd,
		Added:   len(toAdd),
		Skipped: skipped,
	}
}

type BackupPayload struct {
	Schema       string    `json:"schema"`
	ExportedAt   string    `json:"exportedAt"`
	CustomGroups []string  `json:"customGroups,omitempty"`
	Channels     []Channel `json:"channels"`
}

type rawBackupChannel struct {
	ID              string   `json:"id"`
	Platform        Platform `json:"platform"`
	RoomID          string   `json:"roomId"`
	RoomIDSnake     string   `json:"room_id"`
	Name            string   `json:"name"`
	Group           string   `json:"group"`
	URL             string   `json:"url"`
	Pinned          bool     `json:"pinned"`
	RemarkLocked    bool     `json:"remarkLocked"`
	RemarkLockSnake bool     `json:"remark_locked"`
	GroupLocked     bool     `json:"groupLocked"`
	GroupLockSnake  bool     `json:"group_locked"`
	CreatedAt       *int64   `json:"createdAt"`
	CreatedAtSnake  *int64   `json:"created_at"`
}

func ParseBackup(data []byte, nowMs int64) ([]Channel, []string, error) {
	if nowMs <= 0 {
		nowMs = time.Now().UnixMilli()
	}
	trimmed := bytes.TrimSpace(data)
	if len(trimmed) == 0 {
		return nil, nil, errors.New("live: empty backup json")
	}

	var rawItems []json.RawMessage
	var customGroups []string

	switch trimmed[0] {
	case '[':
		if err := json.Unmarshal(trimmed, &rawItems); err != nil {
			return nil, nil, err
		}
	case '{':
		var env struct {
			Channels          []json.RawMessage `json:"channels"`
			CustomGroups      []string          `json:"customGroups"`
			CustomGroupsSnake []string          `json:"custom_groups"`
			Settings          struct {
				CustomGroups []string `json:"customGroups"`
			} `json:"settings"`
		}
		if err := json.Unmarshal(trimmed, &env); err != nil {
			return nil, nil, err
		}
		rawItems = env.Channels
		switch {
		case len(env.CustomGroups) > 0:
			customGroups = env.CustomGroups
		case len(env.CustomGroupsSnake) > 0:
			customGroups = env.CustomGroupsSnake
		case len(env.Settings.CustomGroups) > 0:
			customGroups = env.Settings.CustomGroups
		}
	default:
		return nil, nil, errors.New("live: invalid backup json format")
	}

	out := make([]Channel, 0, len(rawItems))
	for idx, rawMsg := range rawItems {
		if len(bytes.TrimSpace(rawMsg)) == 0 || rawMsg[0] != '{' {
			continue
		}
		var rc rawBackupChannel
		if err := json.Unmarshal(rawMsg, &rc); err != nil {
			continue
		}
		if !IsValidPlatform(rc.Platform) {
			continue
		}
		roomID, u, err := followTarget(rc.Platform, firstNonEmpty(rc.RoomID, rc.RoomIDSnake), rc.URL)
		if err != nil {
			continue
		}

		id := strings.TrimSpace(rc.ID)
		if id == "" {
			id = fmt.Sprintf("%s-%s-%d-%d", rc.Platform, roomID, nowMs, idx)
		}
		name := strings.TrimSpace(rc.Name)
		if name == "" {
			if rc.Platform == PlatformWeb {
				name = FormatWebURLLabel(u)
			} else {
				name = fmt.Sprintf("%s %s", rc.Platform, roomID)
			}
		}
		group := strings.TrimSpace(rc.Group)
		if group == "" {
			group = "综合"
		}
		createdAt := nowMs - int64(idx)
		if rc.CreatedAt != nil {
			createdAt = *rc.CreatedAt
		} else if rc.CreatedAtSnake != nil {
			createdAt = *rc.CreatedAtSnake
		}

		out = append(out, Channel{
			ID:           id,
			Platform:     rc.Platform,
			RoomID:       roomID,
			Name:         name,
			Group:        group,
			URL:          u,
			Pinned:       rc.Pinned,
			RemarkLocked: rc.RemarkLocked || rc.RemarkLockSnake,
			GroupLocked:  rc.GroupLocked || rc.GroupLockSnake,
			CreatedAt:    createdAt,
		})
	}

	cleanGroups := dedupGroups(customGroups)
	return out, cleanGroups, nil
}

func ExportBackup(channels []Channel, customGroups []string) ([]byte, error) {
	if channels == nil {
		channels = []Channel{}
	}
	payload := BackupPayload{
		Schema:       BackupSchema,
		ExportedAt:   time.Now().UTC().Format(time.RFC3339),
		CustomGroups: dedupGroups(customGroups),
		Channels:     channels,
	}
	return json.MarshalIndent(payload, "", "  ")
}

type followStoreFile struct {
	Channels            []Channel `json:"channels"`
	CustomGroups        []string  `json:"customGroups,omitempty"`
	HiddenDefaultGroups []string  `json:"hiddenDefaultGroups,omitempty"`
}

type FollowStore struct {
	mu                  sync.RWMutex
	path                string
	channels            []Channel
	customGroups        []string
	hiddenDefaultGroups []string
}

func NewFollowStore(path string) (*FollowStore, error) {
	st := &FollowStore{path: path}
	if path != "" {
		if err := st.Load(); err != nil && !errors.Is(err, os.ErrNotExist) {
			return nil, err
		}
	}
	return st, nil
}

func (st *FollowStore) Load() error {
	st.mu.Lock()
	defer st.mu.Unlock()
	if st.path == "" {
		return nil
	}
	data, err := os.ReadFile(st.path)
	if err != nil {
		return err
	}
	channels, groups, err := ParseBackup(data, time.Now().UnixMilli())
	if err != nil {
		return err
	}
	var raw followStoreFile
	if trimmed := bytes.TrimSpace(data); len(trimmed) > 0 && trimmed[0] == '{' {
		_ = json.Unmarshal(trimmed, &raw)
	}
	st.channels = channels
	st.customGroups = groups
	st.hiddenDefaultGroups = dedupGroups(raw.HiddenDefaultGroups)
	return nil
}

func (st *FollowStore) Save() error {
	st.mu.RLock()
	snapshot := followStoreFile{
		Channels:            append([]Channel(nil), st.channels...),
		CustomGroups:        append([]string(nil), st.customGroups...),
		HiddenDefaultGroups: append([]string(nil), st.hiddenDefaultGroups...),
	}
	path := st.path
	st.mu.RUnlock()
	return writeFollowFileAtomic(path, snapshot)
}

func (st *FollowStore) saveLocked() error {
	if st.path == "" {
		return nil
	}
	snapshot := followStoreFile{
		Channels:            st.channels,
		CustomGroups:        st.customGroups,
		HiddenDefaultGroups: st.hiddenDefaultGroups,
	}
	return writeFollowFileAtomic(st.path, snapshot)
}

func writeFollowFileAtomic(path string, snapshot followStoreFile) error {
	if path == "" {
		return nil
	}
	if snapshot.Channels == nil {
		snapshot.Channels = []Channel{}
	}
	data, err := json.MarshalIndent(snapshot, "", "  ")
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return err
	}
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, data, 0o600); err != nil {
		return err
	}
	if err := os.Rename(tmp, path); err != nil {
		return errors.Join(err, os.Remove(tmp))
	}
	return nil
}

func (st *FollowStore) List() []Channel {
	st.mu.RLock()
	defer st.mu.RUnlock()
	out := make([]Channel, len(st.channels))
	copy(out, st.channels)
	return out
}

func (st *FollowStore) Groups() []string {
	st.mu.RLock()
	defer st.mu.RUnlock()
	return VisibleGroups(st.customGroups, st.hiddenDefaultGroups, st.channels)
}

func (st *FollowStore) CustomGroups() []string {
	st.mu.RLock()
	defer st.mu.RUnlock()
	out := make([]string, len(st.customGroups))
	copy(out, st.customGroups)
	return out
}

func (st *FollowStore) SetCustomGroups(groups []string) error {
	st.mu.Lock()
	defer st.mu.Unlock()
	st.customGroups = dedupGroups(groups)
	return st.saveLocked()
}

func (st *FollowStore) Add(ch Channel) (Channel, bool, error) {
	st.mu.Lock()
	defer st.mu.Unlock()

	if !IsValidPlatform(ch.Platform) {
		return Channel{}, false, fmt.Errorf("live: invalid platform %q", ch.Platform)
	}
	var err error
	ch.RoomID, ch.URL, err = followTarget(ch.Platform, ch.RoomID, ch.URL)
	if err != nil {
		return Channel{}, false, err
	}

	key := ChannelDedupKey(ch)
	for _, existing := range st.channels {
		if ChannelDedupKey(existing) == key {
			return existing, false, nil
		}
	}

	nowMs := time.Now().UnixMilli()
	if ch.CreatedAt == 0 {
		ch.CreatedAt = nowMs
	}
	if strings.TrimSpace(ch.Name) == "" {
		if ch.Platform == PlatformWeb {
			ch.Name = FormatWebURLLabel(ch.URL)
		} else {
			ch.Name = string(ch.Platform) + " " + ch.RoomID
		}
	}
	if strings.TrimSpace(ch.Group) == "" {
		ch.Group = "综合"
	}
	existingIDs := make(map[string]struct{}, len(st.channels))
	for _, existing := range st.channels {
		existingIDs[existing.ID] = struct{}{}
	}
	ch.ID = createUniqueChannelID(ch.Platform, ch.RoomID, existingIDs, ch.ID, nowMs)

	st.channels = append(st.channels, ch)
	if err := st.saveLocked(); err != nil {
		st.channels = st.channels[:len(st.channels)-1]
		return Channel{}, false, err
	}
	return ch, true, nil
}

func (st *FollowStore) Update(id string, fn func(*Channel)) (Channel, bool, error) {
	st.mu.Lock()
	defer st.mu.Unlock()
	for i := range st.channels {
		if st.channels[i].ID == id {
			prev := st.channels[i]
			next := prev
			fn(&next)
			next.ID = prev.ID
			if next.Platform == PlatformYouTube {
				var err error
				next.RoomID, next.URL, err = followTarget(next.Platform, next.RoomID, next.URL)
				if err != nil {
					return Channel{}, false, err
				}
			}
			st.channels[i] = next
			if err := st.saveLocked(); err != nil {
				st.channels[i] = prev
				return Channel{}, false, err
			}
			return next, true, nil
		}
	}
	return Channel{}, false, nil
}

func (st *FollowStore) Remove(id string) (bool, error) {
	st.mu.Lock()
	defer st.mu.Unlock()
	for i := range st.channels {
		if st.channels[i].ID == id {
			prev := append([]Channel(nil), st.channels...)
			st.channels = append(st.channels[:i], st.channels[i+1:]...)
			if err := st.saveLocked(); err != nil {
				st.channels = prev
				return false, err
			}
			return true, nil
		}
	}
	return false, nil
}

func (st *FollowStore) ImportBackup(data []byte) (MergeResult, error) {
	nowMs := time.Now().UnixMilli()
	imported, groups, err := ParseBackup(data, nowMs)
	if err != nil {
		return MergeResult{}, err
	}
	st.mu.Lock()
	defer st.mu.Unlock()

	res := MergeImported(st.channels, imported, nowMs)
	if res.Added == 0 && len(groups) == 0 {
		return res, nil
	}
	prevChannels := st.channels
	prevGroups := st.customGroups
	st.channels = append(append([]Channel(nil), st.channels...), res.ToAdd...)
	if len(groups) > 0 {
		st.customGroups = dedupGroups(append(append([]string(nil), st.customGroups...), groups...))
	}
	if err := st.saveLocked(); err != nil {
		st.channels = prevChannels
		st.customGroups = prevGroups
		return MergeResult{}, err
	}
	return res, nil
}

func (st *FollowStore) ExportBackup() ([]byte, error) {
	st.mu.RLock()
	channels := append([]Channel(nil), st.channels...)
	groups := append([]string(nil), st.customGroups...)
	st.mu.RUnlock()
	return ExportBackup(channels, groups)
}

func dedupGroups(groups []string) []string {
	if len(groups) == 0 {
		return nil
	}
	seen := make(map[string]struct{}, len(groups))
	out := make([]string, 0, len(groups))
	for _, g := range groups {
		g = strings.TrimSpace(g)
		if g == "" || g == "全部" {
			continue
		}
		if _, ok := seen[g]; ok {
			continue
		}
		seen[g] = struct{}{}
		out = append(out, g)
	}
	if len(out) == 0 {
		return nil
	}
	return out
}
