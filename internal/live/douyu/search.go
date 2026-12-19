package douyu

import (
	"context"
	"encoding/json"
	"fmt"
	"net/url"
	"regexp"
	"strconv"
	"strings"

	"mylive-web/internal/live"
)

var douyuHTMLTagRe = regexp.MustCompile(`<[^>]*>`)

func stripDouyuHTML(s string) string {
	if !strings.Contains(s, "<") {
		return strings.TrimSpace(s)
	}
	return strings.TrimSpace(douyuHTMLTagRe.ReplaceAllString(s, ""))
}

// SearchRooms queries Douyu's web search API for live rooms and anchors matching keyword.
func (c *Client) SearchRooms(ctx context.Context, keyword string, limit int) ([]live.SearchRoom, error) {
	kw := strings.TrimSpace(keyword)
	if kw == "" {
		return nil, nil
	}
	if limit <= 0 || limit > 30 {
		limit = 12
	}
	endpoint := fmt.Sprintf("%s/japi/search/api/searchShow?kw=%s&page=1&pageSize=%d",
		c.webBase(), url.QueryEscape(kw), limit)
	raw, err := c.doGet(ctx, endpoint, DesktopUA, c.webBase()+"/search/", c.cookie())
	if err != nil {
		return nil, err
	}

	var resp struct {
		Error int `json:"error"`
		Data  struct {
			RelateShow []struct {
				RID      json.Number `json:"rid"`
				RoomName string      `json:"roomName"`
				NickName string      `json:"nickName"`
				CateName string      `json:"cateName"`
				RoomSrc  string      `json:"roomSrc"`
				Avatar   string      `json:"avatar"`
				Hot      string      `json:"hot"`
				IsLive   int         `json:"isLive"`
			} `json:"relateShow"`
		} `json:"data"`
	}
	if err := json.Unmarshal(raw, &resp); err != nil {
		return nil, fmt.Errorf("douyu: decode searchShow: %w", err)
	}

	seen := map[string]bool{}
	out := make([]live.SearchRoom, 0, len(resp.Data.RelateShow))
	for _, item := range resp.Data.RelateShow {
		rid := strings.TrimSpace(item.RID.String())
		if rid == "" || rid == "0" {
			continue
		}
		if _, err := strconv.ParseInt(rid, 10, 64); err != nil {
			continue
		}
		if seen[rid] {
			continue
		}
		seen[rid] = true
		anchor := stripDouyuHTML(item.NickName)
		title := stripDouyuHTML(item.RoomName)
		if title == "" {
			title = anchor
		}
		state := live.StateOffline
		if item.IsLive == 1 {
			state = live.StateLive
		}
		out = append(out, live.SearchRoom{
			Platform:   live.PlatformDouyu,
			RoomID:     rid,
			Title:      title,
			Anchor:     anchor,
			Category:   stripDouyuHTML(item.CateName),
			Cover:      strings.TrimSpace(item.RoomSrc),
			Avatar:     strings.TrimSpace(item.Avatar),
			OnlineText: strings.TrimSpace(item.Hot),
			State:      state,
		})
		if len(out) >= limit {
			break
		}
	}
	return out, nil
}
