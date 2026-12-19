package huya

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"path"
	"regexp"
	"strconv"
	"strings"

	"mylive-web/internal/live"
)

var huyaHTMLTagRe = regexp.MustCompile(`<[^>]*>`)

// SetSearchAPIURL overrides the Huya search endpoint (used in tests).
func (p *Provider) SetSearchAPIURL(raw string) {
	p.searchAPIURL = strings.TrimSpace(raw)
}

type huyaSearchDoc struct {
	RoomID           json.Number `json:"room_id"`
	GameNick         string      `json:"game_nick"`
	LiveIntro        string      `json:"live_intro"`
	GameIntroduction string      `json:"game_introduction"`
	RecommendedText  string      `json:"recommended_text"`
	GameName         string      `json:"game_name"`
	RecGameName      string      `json:"rec_game_name"`
	Avatar180        string      `json:"game_avatarUrl180"`
	Screenshot       string      `json:"game_screenshot"`
	LiveLink         string      `json:"game_liveLink"`
	GameLiveOn       bool        `json:"gameLiveOn"`
	ActivityCount    int64       `json:"game_activityCount"`
	TotalCount       int64       `json:"game_total_count"`
}

func stripHuyaHTML(s string) string {
	if !strings.Contains(s, "<") {
		return strings.TrimSpace(s)
	}
	return strings.TrimSpace(huyaHTMLTagRe.ReplaceAllString(s, ""))
}

func roomSlugFromLink(raw string) string {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return ""
	}
	u, err := url.Parse(raw)
	if err != nil {
		return ""
	}
	seg := strings.Trim(path.Clean(u.Path), "/")
	if seg == "" || seg == "." || strings.Contains(seg, "/") {
		return ""
	}
	return seg
}

// SearchRooms queries Huya's public live search CDN for anchors and rooms matching keyword.
func (p *Provider) SearchRooms(ctx context.Context, keyword string, limit int) ([]live.SearchRoom, error) {
	kw := strings.TrimSpace(keyword)
	if kw == "" {
		return nil, nil
	}
	if limit <= 0 || limit > 30 {
		limit = 12
	}
	base := strings.TrimSpace(p.searchAPIURL)
	if base == "" {
		base = defaultSearchAPIURL
	}
	u, err := url.Parse(base)
	if err != nil {
		return nil, err
	}
	q := u.Query()
	q.Set("m", "Search")
	q.Set("do", "getSearchContent")
	q.Set("q", kw)
	q.Set("uid", "0")
	q.Set("v", "4")
	q.Set("typ", "-5")
	q.Set("livestate", "0")
	q.Set("rows", strconv.Itoa(limit))
	q.Set("start", "0")
	u.RawQuery = q.Encode()

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u.String(), nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("User-Agent", live.DesktopUA)
	req.Header.Set("Referer", huyaReferer)

	resp, err := p.client.Do(req)
	if err != nil {
		return nil, err
	}
	body, rerr := io.ReadAll(io.LimitReader(resp.Body, maxPageBytes))
	_ = resp.Body.Close()
	if rerr != nil {
		return nil, rerr
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, fmt.Errorf("huya: search HTTP %d", resp.StatusCode)
	}

	var payload struct {
		Response map[string]json.RawMessage `json:"response"`
	}
	if err := json.Unmarshal(body, &payload); err != nil {
		return nil, err
	}

	seen := map[string]bool{}
	var out []live.SearchRoom
	appendDocs := func(sectionKey string, forceLive bool) {
		rawSec, ok := payload.Response[sectionKey]
		if !ok || len(rawSec) == 0 {
			return
		}
		var sec struct {
			Docs []huyaSearchDoc `json:"docs"`
		}
		if json.Unmarshal(rawSec, &sec) != nil {
			return
		}
		for _, d := range sec.Docs {
			rid := strings.TrimSpace(d.RoomID.String())
			if rid == "" || rid == "0" {
				rid = roomSlugFromLink(d.LiveLink)
			}
			if rid == "" || rid == "0" || seen[rid] {
				continue
			}
			seen[rid] = true
			anchor := stripHuyaHTML(d.GameNick)
			title := stripHuyaHTML(firstNonEmpty(d.LiveIntro, d.GameIntroduction, d.RecommendedText, anchor))
			cat := stripHuyaHTML(firstNonEmpty(d.GameName, d.RecGameName))
			cover := upgradeHTTPS(strings.TrimSpace(firstNonEmpty(d.Screenshot, d.Avatar180)))
			avatar := upgradeHTTPS(strings.TrimSpace(d.Avatar180))
			online := d.TotalCount
			if online <= 0 {
				online = d.ActivityCount
			}
			state := live.StateOffline
			if forceLive || d.GameLiveOn {
				state = live.StateLive
			}
			out = append(out, live.SearchRoom{
				Platform: live.PlatformHuya,
				RoomID:   rid,
				Title:    title,
				Anchor:   anchor,
				Category: cat,
				Cover:    cover,
				Avatar:   avatar,
				Online:   online,
				State:    state,
			})
			if len(out) >= limit {
				return
			}
		}
	}

	appendDocs("1", false)
	if len(out) < limit {
		appendDocs("3", true)
	}
	return out, nil
}
