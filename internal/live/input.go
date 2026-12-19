package live

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"time"
	"unicode/utf8"
)

var (
	ErrEmptyInput    = errors.New("live: empty input")
	ErrNeedsPlatform = errors.New("live: bare room id requires platform")
	ErrInvalidInput  = errors.New("live: unrecognized live url or room id")
)

const (
	maxShortLinkHops  = 8
	maxShortHTMLBytes = 2 << 20
	douyinReflowAPI   = "https://webcast.amemv.com/webcast/room/reflow/info/"
)

type ParsedInput struct {
	OK                bool     `json:"ok"`
	Platform          Platform `json:"platform,omitempty"`
	RoomID            string   `json:"roomId,omitempty"`
	VideoID           string   `json:"videoId,omitempty"`
	URL               string   `json:"url,omitempty"`
	SuggestedName     string   `json:"suggestedName,omitempty"`
	SuggestedCategory string   `json:"suggestedCategory,omitempty"`
	NeedsPlatform     bool     `json:"needsPlatform,omitempty"`
	NeedsShortResolve bool     `json:"needsShortResolve,omitempty"`
	ShortURL          string   `json:"shortUrl,omitempty"`
	PlatformHint      Platform `json:"platformHint,omitempty"`
	Reason            string   `json:"reason,omitempty"`
}

var (
	bareDomainRe = regexp.MustCompile(`(?i)^(?:www\.)?[a-z0-9-]+(?:\.[a-z0-9-]+)*\.(?:com|cn|net|org|tv|io|me|cc|co|app|dev|xyz|top|vip|gov|edu|hk|tw|jp|uk|de|fr|be|ai|gg|fm|ly|im|live|video|news|wiki|info|biz|pro|site|online|club|fun)(?::\d{2,5})?(?:[/?#][^\s"'<>]*)?$`)
	localhostRe  = regexp.MustCompile(`(?i)^(?:localhost|127\.0\.0\.1)(?::\d{2,5})?(?:[/?#][^\s"'<>]*)?$`)
	httpURLRe    = regexp.MustCompile(`(?i)https?://[^\s"'<>，。；！]+`)
	embeddedRe   = regexp.MustCompile(`(?i)(?:[a-z0-9-]+\.)?(?:huya\.com|douyu\.com|douyucdn\.cn|live\.bilibili\.com|bilibili\.com|b23\.tv|live\.douyin\.com|v\.douyin\.com|douyin\.com|iesdouyin\.com|webcast\.amemv\.com)[^\s"'<>，。；！]*`)
	shareTitleRe = regexp.MustCompile(`【([^【】]{1,28})】`)
	shareCleanRe = regexp.MustCompile(`(?i)的(?:斗鱼|虎牙|抖音|B站)?直播间?$`)
	prefixCmdRe  = regexp.MustCompile(`(?i)^(huya|hy|虎牙|douyu|dy|斗鱼|bilibili|bl|b站|bili|douyin|dyin|抖音|twitch|ttv|tw)(?:直播间?|房间号?|房号)?(?:[\s:：/#]+([a-zA-Z0-9_.-]+)|([0-9][a-zA-Z0-9_.-]*))$`)
	bareRoomIDRe = regexp.MustCompile(`^[0-9]{1,20}$`)

	// Match a complete host at the start of a token, never a suffix of a lookalike domain.
	channelURLRe       = regexp.MustCompile(`(?i)(?:^|[\s"'<>，。；！【】（(：])((?:(?:www\.|m\.)?youtube\.com|(?:www\.)?youtu\.be)/[^\s"'<>，。；！]*)`)
	channelCmdRe       = regexp.MustCompile(`(?i)^(yt|youtube)[:：]\s*(\S*)$`)
	youTubeChannelIDRe = regexp.MustCompile(`^UC[A-Za-z0-9_-]{22}$`)
	youTubeVideoIDRe   = regexp.MustCompile(`^[A-Za-z0-9_-]{11}$`)
	youTubeHandleRe    = regexp.MustCompile(`^@[\p{L}\p{N}](?:[\p{L}\p{N}\p{M}._·-]{0,28}[\p{L}\p{N}\p{M}])?$`)

	douyuURLRidRe   = regexp.MustCompile(`[?&](?:rid|roomId|room_id)=(\d+)`)
	douyuHTMLRid1Re = regexp.MustCompile(`"rid"\s*:\s*(\d+)`)
	douyuHTMLRid2Re = regexp.MustCompile(`room_id["']?\s*[:=]\s*["']?(\d+)`)
	douyuHTMLRid3Re = regexp.MustCompile(`\$ROOM\.room_id\s*=\s*(\d+)`)

	douyinWebRidParamRe = regexp.MustCompile(`[?&]web_rid=(\d+)`)
	douyinLivePathRidRe = regexp.MustCompile(`live\.douyin\.com/(\d+)`)
	douyinReflowRidRe   = regexp.MustCompile(`/reflow/(\d+)`)
	douyinShareRidRe    = regexp.MustCompile(`/share/live/(\d+)`)
	douyinRoomIDParamRe = regexp.MustCompile(`[?&]room_id=(\d+)`)
	douyinHTMLWebRid1Re = regexp.MustCompile(`"web_rid"\s*:\s*"(\d+)"`)
	douyinHTMLWebRid2Re = regexp.MustCompile(`web_rid=(\d+)`)
	douyinPlazaRootRe   = regexp.MustCompile(`(?i)live\.douyin\.com/?(?:\?|$)`)
)

func IsYouTubeChannelID(s string) bool { return youTubeChannelIDRe.MatchString(s) }
func IsYouTubeVideoID(s string) bool   { return youTubeVideoIDRe.MatchString(s) }
func IsYouTubeHandle(s string) bool    { return youTubeHandleRe.MatchString(s) }

func trimTrailingURLPunct(s string) string {
	return strings.TrimRight(s, "),.;!?，。；！？")
}

func NormalizeWebURL(raw string) string {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return ""
	}
	candidate := trimmed
	if m := httpURLRe.FindString(trimmed); m != "" {
		candidate = trimTrailingURLPunct(m)
	}
	lower := strings.ToLower(candidate)
	if !strings.HasPrefix(lower, "http://") && !strings.HasPrefix(lower, "https://") {
		switch {
		case localhostRe.MatchString(candidate):
			candidate = "http://" + candidate
		case bareDomainRe.MatchString(candidate):
			candidate = "https://" + candidate
		default:
			return ""
		}
	}
	u, err := url.Parse(candidate)
	if err != nil {
		return ""
	}
	scheme := strings.ToLower(u.Scheme)
	if scheme != "http" && scheme != "https" {
		return ""
	}
	hostname := strings.ToLower(u.Hostname())
	if hostname == "" || (!strings.Contains(hostname, ".") && hostname != "localhost") {
		return ""
	}
	u.Scheme = scheme
	u.Host = normalizeHostPort(scheme, u.Host)
	if u.Path == "" {
		u.Path = "/"
	}
	return u.String()
}

func normalizeHostPort(scheme, hostport string) string {
	h, p, err := net.SplitHostPort(hostport)
	if err != nil {
		return strings.ToLower(hostport)
	}
	h = strings.ToLower(h)
	if (scheme == "http" && p == "80") || (scheme == "https" && p == "443") {
		if strings.Contains(h, ":") {
			return "[" + h + "]"
		}
		return h
	}
	return net.JoinHostPort(h, p)
}

func BuildWebRoomID(rawURL string) string {
	u, err := url.Parse(rawURL)
	if err != nil || u.Host == "" {
		if len(rawURL) > 64 {
			return rawURL[:64]
		}
		return rawURL
	}
	host := normalizeHostPort(strings.ToLower(u.Scheme), u.Host)
	path := strings.TrimRight(u.Path, "/")
	search := ""
	if u.RawQuery != "" && len(u.RawQuery)+1 <= 48 {
		search = "?" + u.RawQuery
	}
	combined := host + path + search
	if len(combined) > 72 {
		return combined[:72]
	}
	return combined
}

func SuggestWebSiteName(rawURL string) string {
	u, err := url.Parse(rawURL)
	if err != nil || u.Hostname() == "" {
		return "自由网页"
	}
	host := strings.TrimPrefix(strings.ToLower(u.Hostname()), "www.")
	path := strings.ToLower(u.Path)
	switch {
	case host == "douyin.com" || strings.HasSuffix(host, ".douyin.com"):
		if strings.HasPrefix(path, "/video/") {
			return "抖音视频"
		}
		if strings.HasPrefix(path, "/user/") {
			return "抖音主页"
		}
		return "抖音"
	case host == "bilibili.com" || strings.HasSuffix(host, ".bilibili.com"):
		if strings.HasPrefix(path, "/video/") {
			return "B站视频"
		}
		if strings.HasPrefix(host, "space.") {
			return "B站空间"
		}
		if strings.HasPrefix(host, "search.") {
			return "B站搜索"
		}
		return "B站"
	case strings.Contains(host, "xiaohongshu.com"):
		return "小红书"
	case strings.Contains(host, "weibo.com") || strings.Contains(host, "weibo.cn"):
		return "微博"
	case strings.Contains(host, "zhihu.com"):
		return "知乎"
	case host == "youtube.com" || strings.HasSuffix(host, ".youtube.com") || host == "youtu.be":
		return "YouTube"
	case strings.Contains(host, "twitch.tv"):
		return "Twitch"
	case strings.Contains(host, "tieba.baidu.com"):
		return "贴吧"
	case strings.Contains(host, "douban.com"):
		return "豆瓣"
	case strings.Contains(host, "nga.cn") || strings.Contains(host, "ngabbs.com"):
		return "NGA"
	case strings.Contains(host, "hupu.com"):
		return "虎扑"
	case host == "x.com" || strings.Contains(host, "twitter.com"):
		return "X"
	case strings.Contains(host, "github.com"):
		return "GitHub"
	default:
		return host
	}
}

func FormatWebURLLabel(rawURL string) string {
	u, err := url.Parse(rawURL)
	if err != nil || u.Hostname() == "" {
		return rawURL
	}
	host := strings.TrimPrefix(u.Hostname(), "www.")
	path := strings.TrimRight(u.Path, "/")
	text := host + path
	if utf8.RuneCountInString(text) > 36 {
		runes := []rune(text)
		return string(runes[:35]) + "…"
	}
	return text
}

func extractEmbeddedURL(input string) string {
	if m := httpURLRe.FindString(input); m != "" {
		return trimTrailingURLPunct(m)
	}
	if m := channelURLRe.FindStringSubmatch(input); m != nil {
		return "https://" + trimTrailingURLPunct(m[1])
	}
	if m := embeddedRe.FindString(input); m != "" {
		return "https://" + trimTrailingURLPunct(m)
	}
	return ""
}

func splitPathSegments(p string) []string {
	trimmed := strings.Trim(p, "/")
	if trimmed == "" {
		return nil
	}
	parts := strings.Split(trimmed, "/")
	out := parts[:0]
	for _, seg := range parts {
		if seg != "" {
			out = append(out, seg)
		}
	}
	return out
}

func isAllDigits(s string) bool {
	if s == "" {
		return false
	}
	for i := 0; i < len(s); i++ {
		if s[i] < '0' || s[i] > '9' {
			return false
		}
	}
	return true
}

func mapPrefixPlatform(rawPrefix string) Platform {
	switch strings.ToLower(rawPrefix) {
	case "huya", "hy", "虎牙":
		return PlatformHuya
	case "douyu", "dy", "斗鱼":
		return PlatformDouyu
	case "bilibili", "bl", "b站", "bili":
		return PlatformBili
	case "douyin", "dyin", "抖音":
		return PlatformDouyin
	case "twitch", "ttv", "tw":
		return PlatformTwitch
	default:
		return PlatformHuya
	}
}

func parseChannelInput(platform Platform, id, name string) ParsedInput {
	var videoID string
	switch platform {
	case PlatformYouTube:
		if IsYouTubeVideoID(id) {
			videoID = id
		} else if !IsYouTubeChannelID(id) && !IsYouTubeHandle(id) {
			return ParsedInput{Reason: "请输入有效的 YouTube 频道 ID、@用户名或视频 ID"}
		}
	default:
		return ParsedInput{}
	}
	return ParsedInput{OK: true, Platform: platform, RoomID: id, VideoID: videoID, URL: CanonicalURL(platform, id), SuggestedName: name}
}

func parseChannelURL(u *url.URL, host, name string) ParsedInput {
	if u.User != nil || strings.Contains(strings.ToLower(u.RawPath), "%2f") {
		return ParsedInput{}
	}
	path := strings.TrimSuffix(strings.TrimPrefix(u.Path, "/"), "/")
	var videoID string
	switch host {
	case "youtu.be", "www.youtu.be":
		videoID = path
	case "youtube.com", "www.youtube.com", "m.youtube.com":
		switch {
		case path == "watch":
			videoID = u.Query().Get("v")
		case strings.HasPrefix(path, "live/"):
			videoID = strings.TrimPrefix(path, "live/")
		default:
			channel := strings.TrimSuffix(path, "/live")
			if IsYouTubeHandle(channel) {
				return parseChannelInput(PlatformYouTube, channel, name)
			}
			if id, ok := strings.CutPrefix(channel, "channel/"); ok && IsYouTubeChannelID(id) {
				return parseChannelInput(PlatformYouTube, id, name)
			}
		}
	}
	if IsYouTubeVideoID(videoID) {
		return parseChannelInput(PlatformYouTube, videoID, name)
	}
	return ParsedInput{}
}

func ParseInput(raw string, fallback Platform) ParsedInput {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return ParsedInput{
			OK:     false,
			Reason: "请输入直播间链接、房间号或任意网址",
		}
	}

	var suggestedName string
	if m := shareTitleRe.FindStringSubmatch(trimmed); len(m) > 1 {
		suggestedName = strings.TrimSpace(shareCleanRe.ReplaceAllString(m[1], ""))
	}

	if fallback == PlatformWeb {
		normalized := NormalizeWebURL(trimmed)
		if normalized == "" {
			return ParsedInput{
				OK:     false,
				Reason: "请输入有效网址，例如 https://www.douyin.com 或 bilibili.com",
			}
		}
		name := suggestedName
		if name == "" {
			name = SuggestWebSiteName(normalized)
		}
		return ParsedInput{
			OK:            true,
			Platform:      PlatformWeb,
			RoomID:        BuildWebRoomID(normalized),
			URL:           normalized,
			SuggestedName: name,
		}
	}

	cmdCandidate := trimmed
	if suggestedName != "" && !strings.Contains(trimmed, "://") {
		if stripped := strings.TrimSpace(shareTitleRe.ReplaceAllString(trimmed, "")); stripped != "" {
			cmdCandidate = stripped
		}
	}
	if m := channelCmdRe.FindStringSubmatch(cmdCandidate); m != nil {
		return parseChannelInput(PlatformYouTube, m[2], suggestedName)
	}
	if m := prefixCmdRe.FindStringSubmatch(cmdCandidate); len(m) == 4 {
		platform := mapPrefixPlatform(m[1])
		roomID := m[2]
		if roomID == "" {
			roomID = m[3]
		}
		if platform == PlatformTwitch {
			roomID = strings.ToLower(roomID)
		}
		return ParsedInput{
			OK:            true,
			Platform:      platform,
			RoomID:        roomID,
			URL:           CanonicalURL(platform, roomID),
			SuggestedName: suggestedName,
		}
	}

	extractedURL := extractEmbeddedURL(trimmed)
	if extractedURL == "" {
		extractedURL = NormalizeWebURL(trimmed)
	}
	if extractedURL != "" {
		u, err := url.Parse(extractedURL)
		if err != nil || u.Hostname() == "" {
			return ParsedInput{OK: false, Reason: "链接格式无效"}
		}
		host := strings.ToLower(u.Hostname())
		if parsed := parseChannelURL(u, host, suggestedName); parsed.OK {
			return parsed
		}
		segments := splitPathSegments(u.Path)

		if strings.Contains(host, "huya.com") {
			if len(segments) == 0 {
				return ParsedInput{
					OK:            true,
					Platform:      PlatformWeb,
					RoomID:        BuildWebRoomID(extractedURL),
					URL:           extractedURL,
					SuggestedName: orFallback(suggestedName, "虎牙首页"),
				}
			}
			roomID := segments[0]
			return ParsedInput{
				OK:            true,
				Platform:      PlatformHuya,
				RoomID:        roomID,
				URL:           CanonicalURL(PlatformHuya, roomID),
				SuggestedName: suggestedName,
			}
		}

		if host == "c.douyu.com" || host == "v.douyu.com" || strings.Contains(host, "wxshare.douyucdn.cn") {
			return ParsedInput{
				OK:                false,
				NeedsShortResolve: true,
				ShortURL:          extractedURL,
				PlatformHint:      PlatformDouyu,
				SuggestedName:     suggestedName,
				Reason:            "正在解析斗鱼分享短链...",
			}
		}

		if strings.Contains(host, "douyu.com") || strings.Contains(host, "douyucdn.cn") {
			q := u.Query()
			roomID := firstNonEmpty(q.Get("rid"), q.Get("roomId"), q.Get("room_id"))
			if roomID == "" && len(segments) > 0 {
				first := strings.ToLower(segments[0])
				switch {
				case first == "beta" && len(segments) >= 2:
					roomID = segments[1]
				case first == "room" && len(segments) >= 3 && strings.ToLower(segments[1]) == "share":
					roomID = segments[2]
				case first == "room" && len(segments) >= 2:
					roomID = segments[1]
				case first == "topic":
					return ParsedInput{
						OK:                false,
						NeedsShortResolve: true,
						ShortURL:          extractedURL,
						PlatformHint:      PlatformDouyu,
						SuggestedName:     suggestedName,
						Reason:            "正在解析斗鱼专题直播间...",
					}
				case !isDouyuNonRoomPath(first):
					roomID = segments[0]
				}
			}
			if roomID == "" {
				return ParsedInput{
					OK:            true,
					Platform:      PlatformWeb,
					RoomID:        BuildWebRoomID(extractedURL),
					URL:           extractedURL,
					SuggestedName: orFallback(suggestedName, "斗鱼网页"),
				}
			}
			return ParsedInput{
				OK:            true,
				Platform:      PlatformDouyu,
				RoomID:        roomID,
				URL:           CanonicalURL(PlatformDouyu, roomID),
				SuggestedName: suggestedName,
			}
		}

		if host == "twitch.tv" || strings.HasSuffix(host, ".twitch.tv") {
			if login := twitchLogin(host, segments, u.Query()); login != "" {
				return ParsedInput{
					OK:            true,
					Platform:      PlatformTwitch,
					RoomID:        login,
					URL:           CanonicalURL(PlatformTwitch, login),
					SuggestedName: suggestedName,
				}
			}
			return ParsedInput{
				OK:            true,
				Platform:      PlatformWeb,
				RoomID:        BuildWebRoomID(extractedURL),
				URL:           extractedURL,
				SuggestedName: orFallback(suggestedName, "Twitch"),
			}
		}

		if host == "b23.tv" || strings.HasSuffix(host, ".b23.tv") {
			return ParsedInput{
				OK:                false,
				NeedsShortResolve: true,
				ShortURL:          extractedURL,
				PlatformHint:      PlatformBili,
				SuggestedName:     suggestedName,
				Reason:            "正在解析B站短链接...",
			}
		}

		if strings.Contains(host, "live.bilibili.com") {
			var roomID string
			if len(segments) > 0 {
				first := strings.ToLower(segments[0])
				if (first == "blanc" || first == "h5") && len(segments) >= 2 {
					roomID = segments[1]
				} else {
					roomID = segments[0]
				}
			}
			if !isAllDigits(roomID) {
				return ParsedInput{
					OK:            true,
					Platform:      PlatformWeb,
					RoomID:        BuildWebRoomID(extractedURL),
					URL:           extractedURL,
					SuggestedName: orFallback(suggestedName, "B站直播广场"),
				}
			}
			return ParsedInput{
				OK:            true,
				Platform:      PlatformBili,
				RoomID:        roomID,
				URL:           CanonicalURL(PlatformBili, roomID),
				SuggestedName: suggestedName,
			}
		}

		if host == "bilibili.com" || strings.HasSuffix(host, ".bilibili.com") {
			return ParsedInput{
				OK:            true,
				Platform:      PlatformWeb,
				RoomID:        BuildWebRoomID(extractedURL),
				URL:           extractedURL,
				SuggestedName: orFallback(suggestedName, SuggestWebSiteName(extractedURL)),
			}
		}

		if host == "v.douyin.com" || strings.HasSuffix(host, ".v.douyin.com") ||
			strings.Contains(host, "iesdouyin.com") || strings.Contains(host, "webcast.amemv.com") {
			return ParsedInput{
				OK:                false,
				NeedsShortResolve: true,
				ShortURL:          extractedURL,
				PlatformHint:      PlatformDouyin,
				SuggestedName:     suggestedName,
				Reason:            "正在解析抖音分享短链...",
			}
		}

		if strings.Contains(host, "douyin.com") {
			q := u.Query()
			queryRoomID := firstNonEmpty(q.Get("web_rid"), q.Get("room_id"), q.Get("roomId"))
			if strings.Contains(host, "live.douyin.com") {
				if len(segments) >= 3 && segments[0] == "webcast" && segments[1] == "reflow" {
					return ParsedInput{
						OK:                false,
						NeedsShortResolve: true,
						ShortURL:          extractedURL,
						PlatformHint:      PlatformDouyin,
						SuggestedName:     suggestedName,
						Reason:            "正在解析抖音直播间地址...",
					}
				}
				roomID := ""
				if len(segments) > 0 {
					roomID = segments[0]
				}
				if roomID == "" {
					roomID = queryRoomID
				}
				if roomID == "" {
					roomID = "home"
				}
				name := suggestedName
				if roomID == "home" && name == "" {
					name = "抖音直播广场"
				}
				return ParsedInput{
					OK:            true,
					Platform:      PlatformDouyin,
					RoomID:        roomID,
					URL:           CanonicalURL(PlatformDouyin, roomID),
					SuggestedName: name,
				}
			}

			for i := 0; i+1 < len(segments); i++ {
				if segments[i] == "live" && segments[i+1] != "" {
					roomID := segments[i+1]
					return ParsedInput{
						OK:            true,
						Platform:      PlatformDouyin,
						RoomID:        roomID,
						URL:           CanonicalURL(PlatformDouyin, roomID),
						SuggestedName: suggestedName,
					}
				}
			}
			if queryRoomID != "" {
				return ParsedInput{
					OK:            true,
					Platform:      PlatformDouyin,
					RoomID:        queryRoomID,
					URL:           CanonicalURL(PlatformDouyin, queryRoomID),
					SuggestedName: suggestedName,
				}
			}
			return ParsedInput{
				OK:            true,
				Platform:      PlatformWeb,
				RoomID:        BuildWebRoomID(extractedURL),
				URL:           extractedURL,
				SuggestedName: orFallback(suggestedName, SuggestWebSiteName(extractedURL)),
			}
		}

		return ParsedInput{
			OK:            true,
			Platform:      PlatformWeb,
			RoomID:        BuildWebRoomID(extractedURL),
			URL:           extractedURL,
			SuggestedName: orFallback(suggestedName, SuggestWebSiteName(extractedURL)),
		}
	}

	// A plain login or eleven-letter search term is ambiguous even with a platform filter.
	if fallback == PlatformYouTube && (IsYouTubeHandle(cmdCandidate) || IsYouTubeChannelID(cmdCandidate)) {
		return parseChannelInput(fallback, cmdCandidate, suggestedName)
	}
	if bareRoomIDRe.MatchString(cmdCandidate) {
		if IsDesktopOnly(fallback) {
			return parseChannelInput(fallback, cmdCandidate, suggestedName)
		}
		if IsLivePlatform(fallback) {
			return ParsedInput{
				OK:            true,
				Platform:      fallback,
				RoomID:        cmdCandidate,
				URL:           CanonicalURL(fallback, cmdCandidate),
				SuggestedName: suggestedName,
			}
		}
		return ParsedInput{
			OK:            false,
			NeedsPlatform: true,
			RoomID:        cmdCandidate,
			SuggestedName: suggestedName,
			Reason:        "检测到纯房间号，请点击下方对应平台按钮添加",
		}
	}

	return ParsedInput{
		OK:     false,
		Reason: "无法识别的链接或房间号",
	}
}

var twitchLoginRe = regexp.MustCompile(`^[a-z0-9_]{1,25}$`)

// twitchLogin is the channel a twitch.tv link plays live: twitch.tv/<login>
// (and its /videos, /about… pages), m.twitch.tv/<login>,
// twitch.tv/popout/<login>/chat and player.twitch.tv/?channel=<login>. A
// site page (directory, videos/<id>, settings…) or a clip has none.
func twitchLogin(host string, segments []string, q url.Values) string {
	var login string
	switch {
	case strings.HasPrefix(host, "clips."):
		return ""
	case strings.HasPrefix(host, "player."):
		login = q.Get("channel")
	case len(segments) >= 2 && strings.EqualFold(segments[0], "popout"):
		login = segments[1]
	case len(segments) >= 1 && !isTwitchSitePath(strings.ToLower(segments[0])):
		login = segments[0]
	}
	login = strings.ToLower(strings.TrimSpace(login))
	if !twitchLoginRe.MatchString(login) {
		return ""
	}
	return login
}

func isTwitchSitePath(seg string) bool {
	switch seg {
	case "directory", "videos", "settings", "search", "downloads", "jobs", "turbo", "subscriptions",
		"inventory", "wallet", "friends", "messages", "p", "store", "prime", "drops", "login",
		"signup", "privacy", "legal", "team", "moderator", "u", "following", "broadcast":
		return true
	}
	return false
}

func isDouyuNonRoomPath(seg string) bool {
	switch seg {
	case "", "directory", "pages", "cms", "search", "member", "follow":
		return true
	default:
		return false
	}
}

func errFromParsedInput(p ParsedInput) error {
	if strings.TrimSpace(p.Reason) == "请输入直播间链接、房间号或任意网址" {
		return ErrEmptyInput
	}
	if p.NeedsPlatform {
		return fmt.Errorf("%w: %s", ErrNeedsPlatform, p.RoomID)
	}
	if p.Reason != "" {
		return fmt.Errorf("%w: %s", ErrInvalidInput, p.Reason)
	}
	return ErrInvalidInput
}

func ResolveInput(ctx context.Context, client *http.Client, raw string, fallback Platform) (ParsedInput, error) {
	initial := ParseInput(raw, fallback)
	if initial.OK {
		return initial, nil
	}
	if !initial.NeedsShortResolve || initial.ShortURL == "" {
		return initial, errFromParsedInput(initial)
	}

	baseClient := client
	if baseClient == nil {
		baseClient = &http.Client{Timeout: 8 * time.Second}
	}
	noRedirect := *baseClient
	noRedirect.CheckRedirect = func(*http.Request, []*http.Request) error {
		return http.ErrUseLastResponse
	}

	rctx, cancel := context.WithTimeout(ctx, 8*time.Second)
	defer cancel()

	visitedURLs := []string{initial.ShortURL}
	currentURL := initial.ShortURL
	var htmlText string

	for hop := 0; hop < maxShortLinkHops; hop++ {
		req, err := http.NewRequestWithContext(rctx, http.MethodGet, currentURL, nil)
		if err != nil {
			return ParsedInput{OK: false, Reason: "链接格式无效"}, err
		}
		req.Header.Set("User-Agent", MobileUA)
		req.Header.Set("Accept", "text/html,application/xhtml+xml,application/xml;q=0.9,*/*;q=0.8")

		resp, err := noRedirect.Do(req)
		if err != nil {
			if hop == 0 {
				res := ParsedInput{
					OK:     false,
					Reason: "短链接解析超时或网络异常，可直接粘贴直播间链接或选择平台输入房间号",
				}
				return res, err
			}
			break
		}

		loc := strings.TrimSpace(resp.Header.Get("Location"))
		if resp.StatusCode >= 300 && resp.StatusCode < 400 && loc != "" {
			_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
			_ = resp.Body.Close()
			baseU, err1 := url.Parse(currentURL)
			nextU, err2 := url.Parse(loc)
			if err1 != nil || err2 != nil {
				break
			}
			resolved := baseU.ResolveReference(nextU).String()
			visitedURLs = append(visitedURLs, resolved)
			currentURL = resolved
			continue
		}

		body, _ := io.ReadAll(io.LimitReader(resp.Body, maxShortHTMLBytes))
		_ = resp.Body.Close()
		htmlText = string(body)
		break
	}

	finalURL := currentURL

	for i := len(visitedURLs) - 1; i >= 0; i-- {
		candidate := ParseInput(visitedURLs[i], initial.PlatformHint)
		if candidate.OK && IsLivePlatform(candidate.Platform) &&
			!(candidate.Platform == PlatformDouyin && candidate.RoomID == "home") {
			if candidate.SuggestedName == "" {
				candidate.SuggestedName = initial.SuggestedName
			}
			return candidate, nil
		}
	}

	if initial.PlatformHint == PlatformDouyu || anyURLContains(visitedURLs, "douyu.com", "douyucdn.cn") {
		rawRid := findFirstSubmatchInList(visitedURLs, douyuURLRidRe)
		if rawRid == "" && htmlText != "" {
			rawRid = firstNonEmpty(
				firstSubmatch(douyuHTMLRid1Re, htmlText),
				firstSubmatch(douyuHTMLRid2Re, htmlText),
				firstSubmatch(douyuHTMLRid3Re, htmlText),
			)
		}
		if rawRid != "" {
			return ParsedInput{
				OK:            true,
				Platform:      PlatformDouyu,
				RoomID:        rawRid,
				URL:           CanonicalURL(PlatformDouyu, rawRid),
				SuggestedName: initial.SuggestedName,
			}, nil
		}
		res := ParsedInput{
			OK:     false,
			Reason: "未能从该斗鱼链接解析出房间号，请直接粘贴直播间链接或输入斗鱼房间号",
		}
		return res, errFromParsedInput(res)
	}

	if initial.PlatformHint == PlatformDouyin || anyURLContains(visitedURLs, "douyin", "iesdouyin", "amemv") {
		var roomID, webRid string
		for _, u := range visitedURLs {
			if webRid == "" {
				webRid = firstNonEmpty(
					firstSubmatch(douyinWebRidParamRe, u),
					firstSubmatch(douyinLivePathRidRe, u),
				)
			}
			if roomID == "" {
				roomID = firstNonEmpty(
					firstSubmatch(douyinReflowRidRe, u),
					firstSubmatch(douyinShareRidRe, u),
					firstSubmatch(douyinRoomIDParamRe, u),
				)
			}
		}

		var nickname string
		if roomID != "" {
			if wr, nick := fetchDouyinReflowOwner(rctx, baseClient, roomID); wr != "" || nick != "" {
				if wr != "" {
					webRid = wr
				}
				nickname = nick
			}
		}
		if webRid == "" && htmlText != "" {
			webRid = firstNonEmpty(
				firstSubmatch(douyinHTMLWebRid1Re, htmlText),
				firstSubmatch(douyinHTMLWebRid2Re, htmlText),
			)
		}
		if webRid != "" {
			return ParsedInput{
				OK:            true,
				Platform:      PlatformDouyin,
				RoomID:        webRid,
				URL:           CanonicalURL(PlatformDouyin, webRid),
				SuggestedName: firstNonEmpty(nickname, initial.SuggestedName),
			}, nil
		}

		if hasHTTPScheme(finalURL) && !douyinPlazaRootRe.MatchString(finalURL) {
			return ParsedInput{
				OK:            true,
				Platform:      PlatformWeb,
				RoomID:        BuildWebRoomID(finalURL),
				URL:           finalURL,
				SuggestedName: orFallback(initial.SuggestedName, SuggestWebSiteName(finalURL)),
			}, nil
		}

		res := ParsedInput{
			OK:     false,
			Reason: "该抖音分享链接已失效或主播已下播未返回房间号，请粘贴 live.douyin.com/房间号",
		}
		return res, errFromParsedInput(res)
	}

	if hasHTTPScheme(finalURL) {
		return ParsedInput{
			OK:            true,
			Platform:      PlatformWeb,
			RoomID:        BuildWebRoomID(finalURL),
			URL:           finalURL,
			SuggestedName: orFallback(initial.SuggestedName, SuggestWebSiteName(finalURL)),
		}, nil
	}

	preview := finalURL
	if len(preview) > 48 {
		preview = preview[:48]
	}
	res := ParsedInput{
		OK:     false,
		Reason: fmt.Sprintf("短链接未能解析出有效直播间（落地点：%s），请直接粘贴直播间地址或房间号", preview),
	}
	return res, errFromParsedInput(res)
}

func fetchDouyinReflowOwner(ctx context.Context, client *http.Client, internalRoomID string) (webRid, nickname string) {
	apiURL := douyinReflowAPI + "?type_id=0&live_id=1&room_id=" + url.QueryEscape(internalRoomID) + "&app_id=1128"
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, apiURL, nil)
	if err != nil {
		return "", ""
	}
	req.Header.Set("User-Agent", MobileUA)
	resp, err := client.Do(req)
	if err != nil {
		return "", ""
	}
	defer resp.Body.Close()

	var payload struct {
		Data struct {
			Room struct {
				Owner struct {
					WebRid   string `json:"web_rid"`
					Nickname string `json:"nickname"`
				} `json:"owner"`
			} `json:"room"`
		} `json:"data"`
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, 1<<20)).Decode(&payload); err != nil {
		return "", ""
	}
	return strings.TrimSpace(payload.Data.Room.Owner.WebRid), strings.TrimSpace(payload.Data.Room.Owner.Nickname)
}

func firstNonEmpty(vals ...string) string {
	for _, v := range vals {
		if v != "" {
			return v
		}
	}
	return ""
}

func orFallback(val, fallback string) string {
	if val != "" {
		return val
	}
	return fallback
}

func firstSubmatch(re *regexp.Regexp, s string) string {
	if m := re.FindStringSubmatch(s); len(m) > 1 {
		return m[1]
	}
	return ""
}

func findFirstSubmatchInList(list []string, re *regexp.Regexp) string {
	for _, s := range list {
		if v := firstSubmatch(re, s); v != "" {
			return v
		}
	}
	return ""
}

func anyURLContains(urls []string, needles ...string) bool {
	for _, u := range urls {
		lower := strings.ToLower(u)
		for _, n := range needles {
			if strings.Contains(lower, n) {
				return true
			}
		}
	}
	return false
}

func hasHTTPScheme(u string) bool {
	lower := strings.ToLower(u)
	return strings.HasPrefix(lower, "http://") || strings.HasPrefix(lower, "https://")
}

// IsDirectLinkOrCommand reports whether raw looks like a direct live URL,
// share link, or prefixed room command (e.g. "hy:660000" or "虎牙:660000")
// rather than a plain search keyword.
func IsDirectLinkOrCommand(raw string) bool {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return false
	}
	if channelCmdRe.MatchString(trimmed) || prefixCmdRe.MatchString(trimmed) || extractEmbeddedURL(trimmed) != "" || NormalizeWebURL(trimmed) != "" {
		return true
	}
	low := strings.ToLower(trimmed)
	for _, pfx := range []string{
		"hy:", "huya:", "dy:", "douyu:", "bili:", "bilibili:", "douyin:", "twitch:", "ttv:", "tw:",
		"虎牙:", "虎牙：", "斗鱼:", "斗鱼：", "b站:", "b站：", "抖音:", "抖音：",
	} {
		if strings.HasPrefix(low, pfx) {
			return true
		}
	}
	return false
}
