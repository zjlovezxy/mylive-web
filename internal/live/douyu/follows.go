package douyu

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"strings"

	"mylive-web/internal/live"
)

// SignedIn reports whether a Douyu login cookie is set.
func (c *Client) SignedIn() bool {
	return c.cookie() != ""
}

// FollowedLive lists the rooms the signed-in account follows that are on air
// now, as www.douyu.com/directory/myFollow does. A room looping a recording
// (videoLoop) is not on air.
func (c *Client) FollowedLive(ctx context.Context) ([]live.RoomStatus, error) {
	cookie := c.cookie()
	if cookie == "" {
		return nil, errors.New("douyu: not signed in")
	}
	data, err := c.doGet(ctx, c.webBase()+"/wgapi/livenc/liveweb/follow/list?sort=0&cid1=0",
		DesktopUA, c.webBase()+"/directory/myFollow", cookie)
	if err != nil {
		return nil, err
	}
	var r struct {
		Error flexInt `json:"error"`
		Msg   string  `json:"msg"`
		Data  struct {
			List []struct {
				RoomID     flexInt `json:"room_id"`
				RoomName   string  `json:"room_name"`
				Nickname   string  `json:"nickname"`
				Avatar     string  `json:"avatar_small"`
				Cover      string  `json:"room_src"`
				Category   string  `json:"game_name"`
				ShowStatus flexInt `json:"show_status"`
				VideoLoop  flexInt `json:"videoLoop"`
			} `json:"list"`
		} `json:"data"`
	}
	if err := json.Unmarshal(data, &r); err != nil {
		return nil, fmt.Errorf("douyu: follow list: %w", err)
	}
	if r.Error != 0 {
		if msg := strings.TrimSpace(r.Msg); msg != "" {
			return nil, fmt.Errorf("douyu: follow list: %s", msg)
		}
		return nil, fmt.Errorf("douyu: follow list: error %d", r.Error)
	}
	now := c.now()
	var rooms []live.RoomStatus
	for _, it := range r.Data.List {
		if it.RoomID <= 0 || it.ShowStatus != 1 || it.VideoLoop != 0 {
			continue
		}
		id := strconv.FormatInt(int64(it.RoomID), 10)
		rooms = append(rooms, live.RoomStatus{
			Platform:   live.PlatformDouyu,
			RoomID:     id,
			RealRoomID: id,
			Title:      strings.TrimSpace(it.RoomName),
			Anchor:     strings.TrimSpace(it.Nickname),
			Category:   it.Category,
			Cover:      it.Cover,
			Avatar:     it.Avatar,
			State:      live.StateLive,
			CheckedAt:  now,
		})
	}
	return rooms, nil
}
