// Package twitch plays Twitch channels in MyLive without an account: the
// channel and its playback token come from Twitch's public web GraphQL, the
// HLS variants from Usher, the chat from the anonymous IRC web socket.
package twitch

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math/rand/v2"
	"net/http"
	"net/url"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"mylive-web/internal/live"
)

const (
	// webClientID is the public client ID twitch.tv's own pages send.
	webClientID = "kimne78kx3ncx6brgo4mv6wki5h1ko"

	defaultGQLURL   = "https://gql.twitch.tv/gql"
	defaultUsherURL = "https://usher.ttvnw.net"
	defaultIRCURL   = "wss://irc-ws.chat.twitch.tv:443"

	maxBodyBytes = 2 << 20

	// playerType is the player the playback token is asked for. Twitch stitches
	// ads into the "site" player's playlist: measured 2026-12-18 on the top 20
	// live channels, "site" opened on an ad 14 times in 57 and showed ads on
	// 9 channels in 20 over 5 minutes, "popout" on none, at the same qualities
	// (#1025).
	playerType = "popout"
)

// ErrChannelNotFound: no Twitch channel has that login.
var ErrChannelNotFound = errors.New("twitch: channel not found")

var loginRe = regexp.MustCompile(`^[a-z0-9_]{1,25}$`)

// NormalizeLogin is s as a channel login (lowercase), if it can be one.
func NormalizeLogin(s string) (string, bool) {
	s = strings.ToLower(strings.TrimSpace(strings.TrimPrefix(strings.TrimSpace(s), "@")))
	return s, loginRe.MatchString(s)
}

type Client struct {
	hc *http.Client

	GQLURL   string
	UsherURL string
	IRCURL   string

	backoffBase time.Duration
}

var _ live.Provider = (*Client)(nil)

func NewClient(hc *http.Client) *Client {
	if hc == nil {
		hc = &http.Client{Timeout: 10 * time.Second}
	}
	return &Client{hc: hc, GQLURL: defaultGQLURL, UsherURL: defaultUsherURL, IRCURL: defaultIRCURL, backoffBase: 3 * time.Second}
}

func (c *Client) Platform() live.Platform { return live.PlatformTwitch }

// gqlChannel is the part of a GraphQL User the app shows.
type gqlChannel struct {
	Login       string `json:"login"`
	DisplayName string `json:"displayName"`
	Avatar      string `json:"profileImageURL"`
	Stream      *struct {
		Title   string `json:"title"`
		Viewers int64  `json:"viewersCount"`
		Game    *struct {
			DisplayName string `json:"displayName"`
		} `json:"game"`
		Preview string `json:"previewImageURL"`
	} `json:"stream"`
	Settings *struct {
		Title string `json:"title"`
		Game  *struct {
			DisplayName string `json:"displayName"`
		} `json:"game"`
	} `json:"broadcastSettings"`
}

const channelFields = `login displayName profileImageURL(width:150) ` +
	`stream{title viewersCount game{displayName} previewImageURL(width:640,height:360)} ` +
	`broadcastSettings{title game{displayName}}`

func (ch gqlChannel) title() string {
	if ch.Stream != nil && strings.TrimSpace(ch.Stream.Title) != "" {
		return strings.TrimSpace(ch.Stream.Title)
	}
	if ch.Settings != nil {
		return strings.TrimSpace(ch.Settings.Title)
	}
	return ""
}

func (ch gqlChannel) category() string {
	if ch.Stream != nil && ch.Stream.Game != nil {
		return ch.Stream.Game.DisplayName
	}
	if ch.Settings != nil && ch.Settings.Game != nil {
		return ch.Settings.Game.DisplayName
	}
	return ""
}

func (ch gqlChannel) state() live.LiveState {
	if ch.Stream != nil {
		return live.StateLive
	}
	return live.StateOffline
}

func (ch gqlChannel) anchor() string {
	if strings.TrimSpace(ch.DisplayName) != "" {
		return strings.TrimSpace(ch.DisplayName)
	}
	return ch.Login
}

func (ch gqlChannel) cover() string {
	if ch.Stream != nil {
		return ch.Stream.Preview
	}
	return ""
}

func (ch gqlChannel) searchRoom() live.SearchRoom {
	rm := live.SearchRoom{
		Platform: live.PlatformTwitch,
		RoomID:   strings.ToLower(ch.Login),
		Title:    ch.title(),
		Anchor:   ch.anchor(),
		Category: ch.category(),
		Cover:    ch.cover(),
		Avatar:   ch.Avatar,
		State:    ch.state(),
	}
	if ch.Stream != nil {
		rm.Online = ch.Stream.Viewers
	}
	if rm.Title == "" {
		rm.Title = rm.Anchor
	}
	return rm
}

// gql posts one raw query with its variables and decodes data into out.
func (c *Client) gql(ctx context.Context, query string, vars map[string]any, out any) error {
	body, err := json.Marshal(map[string]any{"query": query, "variables": vars})
	if err != nil {
		return err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.GQLURL, bytes.NewReader(body))
	if err != nil {
		return err
	}
	req.Header.Set("Client-ID", webClientID)
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("User-Agent", live.DesktopUA)
	resp, err := c.hc.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, maxBodyBytes))
	if err != nil {
		return err
	}
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("twitch: gql status %d", resp.StatusCode)
	}
	var env struct {
		Data   json.RawMessage `json:"data"`
		Errors []struct {
			Message string `json:"message"`
		} `json:"errors"`
	}
	if err := json.Unmarshal(raw, &env); err != nil {
		return fmt.Errorf("twitch: gql: %w", err)
	}
	if len(env.Data) == 0 || string(env.Data) == "null" {
		if len(env.Errors) > 0 {
			return fmt.Errorf("twitch: gql: %s", env.Errors[0].Message)
		}
		return errors.New("twitch: gql: empty answer")
	}
	return json.Unmarshal(env.Data, out)
}

func (c *Client) channel(ctx context.Context, login string) (gqlChannel, error) {
	login, ok := NormalizeLogin(login)
	if !ok {
		return gqlChannel{}, ErrChannelNotFound
	}
	var data struct {
		User *gqlChannel `json:"user"`
	}
	if err := c.gql(ctx, `query($login:String!){user(login:$login){`+channelFields+`}}`, map[string]any{"login": login}, &data); err != nil {
		return gqlChannel{}, err
	}
	if data.User == nil {
		return gqlChannel{}, ErrChannelNotFound
	}
	return *data.User, nil
}

func (c *Client) CheckStatus(ctx context.Context, roomID string) (live.RoomStatus, error) {
	ch, err := c.channel(ctx, roomID)
	if err != nil {
		return live.RoomStatus{}, err
	}
	login := strings.ToLower(ch.Login)
	return live.RoomStatus{
		Platform:   live.PlatformTwitch,
		RoomID:     login,
		RealRoomID: login,
		Title:      ch.title(),
		Anchor:     ch.anchor(),
		Category:   ch.category(),
		Cover:      ch.cover(),
		Avatar:     ch.Avatar,
		State:      ch.state(),
		CheckedAt:  time.Now(),
	}, nil
}

// SearchRooms finds channels matching keyword. A keyword that is itself a
// channel's login leads the results, so typing a channel name opens it.
func (c *Client) SearchRooms(ctx context.Context, keyword string, limit int) ([]live.SearchRoom, error) {
	kw := strings.TrimSpace(keyword)
	if kw == "" {
		return nil, nil
	}
	var data struct {
		Exact     *gqlChannel `json:"exact"`
		SearchFor *struct {
			Channels *struct {
				Items []gqlChannel `json:"items"`
			} `json:"channels"`
		} `json:"searchFor"`
	}
	query := `query($q:String!,$login:String!){searchFor(userQuery:$q,platform:"web"){channels{items{` + channelFields + `}}}` +
		`exact:user(login:$login){` + channelFields + `}}`
	login, _ := NormalizeLogin(kw)
	if err := c.gql(ctx, query, map[string]any{"q": kw, "login": login}, &data); err != nil {
		return nil, err
	}
	var items []gqlChannel
	if data.Exact != nil {
		items = append(items, *data.Exact)
	}
	if data.SearchFor != nil && data.SearchFor.Channels != nil {
		items = append(items, data.SearchFor.Channels.Items...)
	}
	var out []live.SearchRoom
	seen := map[string]bool{}
	for _, ch := range items {
		rm := ch.searchRoom()
		if rm.RoomID == "" || seen[rm.RoomID] {
			continue
		}
		seen[rm.RoomID] = true
		out = append(out, rm)
		if limit > 0 && len(out) >= limit {
			break
		}
	}
	return out, nil
}

// variant is one HLS rendition of a master playlist.
type variant struct {
	ID        string // its VIDEO group: "chunked" is the source
	Name      string // "1080p60 (source)"
	Bandwidth int
	Height    int
	URL       string
}

// parseMaster reads Usher's master playlist, best first, audio-only left out.
func parseMaster(body string) []variant {
	names := map[string]string{}
	var out []variant
	var pending *variant
	for line := range strings.SplitSeq(body, "\n") {
		line = strings.TrimSpace(line)
		switch {
		case strings.HasPrefix(line, "#EXT-X-MEDIA:"):
			attrs := parseAttrs(strings.TrimPrefix(line, "#EXT-X-MEDIA:"))
			if attrs["TYPE"] == "VIDEO" {
				names[attrs["GROUP-ID"]] = attrs["NAME"]
			}
		case strings.HasPrefix(line, "#EXT-X-STREAM-INF:"):
			attrs := parseAttrs(strings.TrimPrefix(line, "#EXT-X-STREAM-INF:"))
			v := variant{ID: attrs["VIDEO"]}
			v.Bandwidth, _ = strconv.Atoi(attrs["BANDWIDTH"])
			if _, h, ok := strings.Cut(attrs["RESOLUTION"], "x"); ok {
				v.Height, _ = strconv.Atoi(h)
			}
			pending = &v
		case line != "" && !strings.HasPrefix(line, "#") && pending != nil:
			v := *pending
			pending = nil
			v.URL = line
			v.Name = names[v.ID]
			if v.ID == "" || v.ID == "audio_only" || v.Height == 0 {
				continue
			}
			if v.Name == "" {
				v.Name = v.ID
			}
			out = append(out, v)
		}
	}
	slices.SortStableFunc(out, func(a, b variant) int { return b.Bandwidth - a.Bandwidth })
	return out
}

// parseAttrs reads an HLS attribute list: KEY=VALUE,KEY="QUOTED,VALUE".
func parseAttrs(s string) map[string]string {
	out := map[string]string{}
	for s != "" {
		k, rest, ok := strings.Cut(s, "=")
		if !ok {
			break
		}
		var v string
		if strings.HasPrefix(rest, `"`) {
			end := strings.IndexByte(rest[1:], '"')
			if end < 0 {
				break
			}
			v, rest = rest[1:1+end], rest[2+end:]
		} else if i := strings.IndexByte(rest, ','); i >= 0 {
			v, rest = rest[:i], rest[i:]
		} else {
			v, rest = rest, ""
		}
		out[strings.TrimSpace(k)] = v
		s = strings.TrimPrefix(rest, ",")
	}
	return out
}

// pickVariant is the variant asked for by ID, else the best one, or the
// best at most 720p when not asked for the highest.
func pickVariant(vs []variant, id string, autoHighest bool) int {
	for i, v := range vs {
		if id != "" && v.ID == id {
			return i
		}
	}
	if autoHighest || id != "" {
		return 0
	}
	for i, v := range vs {
		if v.Height <= 720 {
			return i
		}
	}
	return 0
}

func (c *Client) ResolveStream(ctx context.Context, req live.StreamRequest) (live.StreamPlan, error) {
	login, ok := NormalizeLogin(req.RoomID)
	if !ok {
		return live.StreamPlan{}, ErrChannelNotFound
	}
	var data struct {
		User  *gqlChannel `json:"user"`
		Token *struct {
			Value         string `json:"value"`
			Signature     string `json:"signature"`
			Authorization *struct {
				Forbidden bool   `json:"isForbidden"`
				Reason    string `json:"forbiddenReasonCode"`
			} `json:"authorization"`
		} `json:"streamPlaybackAccessToken"`
	}
	query := `query($login:String!){user(login:$login){` + channelFields + `}` +
		`streamPlaybackAccessToken(channelName:$login,params:{platform:"web",playerBackend:"mediaplayer",playerType:"` + playerType + `"})` +
		`{value signature authorization{isForbidden forbiddenReasonCode}}}`
	go c.warmUsher(ctx)
	if err := c.gql(ctx, query, map[string]any{"login": login}, &data); err != nil {
		return live.StreamPlan{}, err
	}
	if data.User == nil {
		return live.StreamPlan{}, ErrChannelNotFound
	}
	ch := *data.User
	headers := map[string]string{"User-Agent": live.DesktopUA}
	plan := live.StreamPlan{
		Platform:   live.PlatformTwitch,
		RoomID:     login,
		RealRoomID: login,
		Title:      ch.title(),
		Anchor:     ch.anchor(),
		Category:   ch.category(),
		State:      ch.state(),
		Headers:    headers,
	}
	if ch.Stream == nil {
		return plan, nil
	}
	if data.Token == nil || data.Token.Value == "" {
		return live.StreamPlan{}, errors.New("twitch: no playback token")
	}
	if a := data.Token.Authorization; a != nil && a.Forbidden {
		return live.StreamPlan{}, fmt.Errorf("twitch: playback forbidden (%s)", a.Reason)
	}

	vs, err := c.usher(ctx, login, data.Token.Value, data.Token.Signature)
	if errors.Is(err, errUsherOffline) {
		plan.State = live.StateOffline
		return plan, nil
	}
	if err != nil {
		return live.StreamPlan{}, err
	}
	sel := pickVariant(vs, req.QualityID, req.AutoHighest)
	for i, v := range vs {
		plan.Qualities = append(plan.Qualities, live.Quality{ID: v.ID, Label: v.Name, Bitrate: v.Bandwidth / 1000, Active: i == sel})
	}
	plan.HlsURL = vs[sel].URL
	return plan, nil
}

var errUsherOffline = errors.New("twitch: usher has no stream")

// warmUsher opens a connection to Usher while the GraphQL request that must
// come first is under way. Through a proxy a new TLS connection costs about
// as much as the request it carries, so the playlist request after it would
// otherwise wait for two (#1025).
func (c *Client) warmUsher(ctx context.Context) {
	req, err := http.NewRequestWithContext(ctx, http.MethodHead, strings.TrimRight(c.UsherURL, "/")+"/", nil)
	if err != nil {
		return
	}
	req.Header.Set("User-Agent", live.DesktopUA)
	if resp, err := c.hc.Do(req); err == nil {
		resp.Body.Close()
	}
}

func (c *Client) usher(ctx context.Context, login, token, sig string) ([]variant, error) {
	q := url.Values{
		"sig":                        {sig},
		"token":                      {token},
		"allow_source":               {"true"},
		"allow_audio_only":           {"true"},
		"playlist_include_framerate": {"true"},
		"platform":                   {"web"},
		"supported_codecs":           {"h264"},
		"p":                          {strconv.Itoa(rand.IntN(999999))},
	}
	u := strings.TrimRight(c.UsherURL, "/") + "/api/channel/hls/" + url.PathEscape(login) + ".m3u8?" + q.Encode()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("User-Agent", live.DesktopUA)
	resp, err := c.hc.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(io.LimitReader(resp.Body, maxBodyBytes))
	if err != nil {
		return nil, err
	}
	switch {
	case resp.StatusCode == http.StatusNotFound:
		return nil, errUsherOffline
	case resp.StatusCode != http.StatusOK:
		var e []struct {
			Error string `json:"error"`
		}
		if json.Unmarshal(body, &e) == nil && len(e) > 0 && e[0].Error != "" {
			return nil, fmt.Errorf("twitch: usher %d: %s", resp.StatusCode, e[0].Error)
		}
		return nil, fmt.Errorf("twitch: usher status %d", resp.StatusCode)
	}
	vs := parseMaster(string(body))
	if len(vs) == 0 {
		return nil, errors.New("twitch: usher listed no video")
	}
	return vs, nil
}
