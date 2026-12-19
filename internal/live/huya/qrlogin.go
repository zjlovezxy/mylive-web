package huya

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/cookiejar"
	"net/url"
	"strconv"
	"sync"
	"time"
)

// 虎牙's 扫码登录 is its web page's: a QR id from getQrId, its picture from
// getQrImg, and tryQrLogin asked until the phone confirms, the login's
// cookies coming with that answer.
const (
	defaultUDBBaseURL = "https://udblgn.huya.com"
	udbAppID          = "5002"
	udbPage           = "https%3A%2F%2Fwww.huya.com%2F"
	udbUA             = "Mozilla/5.0 (Macintosh; Intel Mac OS X 10_15_7) AppleWebKit/605.1.15 (KHTML, like Gecko) Version/18.0 Safari/605.1.15"
)

// QRStage is where a 扫码登录 is: tryQrLogin's data.stage.
type QRStage int

const (
	QRWaiting   QRStage = 0 // shown, not scanned
	QRScanned   QRStage = 1 // scanned, the phone not yet confirming
	QRConfirmed QRStage = 2 // confirmed: the login's cookies came
)

// ErrQRExpired is a QR code tryQrLogin no longer takes: a new one is needed.
var ErrQRExpired = errors.New("虎牙二维码已过期")

// QRLogin is one 扫码登录: Start shows a code, Poll asks after it.
type QRLogin struct {
	base   string
	client *http.Client
	guid   string
	qrID   string

	mu      sync.Mutex
	cookies map[string]*http.Cookie // every Set-Cookie seen, by name: the jar keeps no domain
}

// NewQRLogin starts a 扫码登录 against base, udblgn.huya.com when "".
func NewQRLogin(base string) *QRLogin {
	if base == "" {
		base = defaultUDBBaseURL
	}
	jar, _ := cookiejar.New(nil)
	g := make([]byte, 16)
	_, _ = rand.Read(g)
	return &QRLogin{
		base:    base,
		client:  &http.Client{Jar: jar, Timeout: 15 * time.Second},
		guid:    hex.EncodeToString(g),
		cookies: map[string]*http.Cookie{},
	}
}

// udbReply is the answer every UDB call gives.
type udbReply struct {
	ReturnCode  json.Number     `json:"returnCode"`
	Message     string          `json:"message"`
	Description string          `json:"description"`
	Data        json.RawMessage `json:"data"`
}

func (r udbReply) ok() bool { return r.ReturnCode.String() == "0" }

func (r udbReply) err() error {
	msg := r.Description
	if msg == "" {
		msg = r.Message
	}
	return fmt.Errorf("虎牙登录接口返回 %s：%s", r.ReturnCode, msg)
}

// call posts uri's message with data to path, as the page's UDB SDK does.
func (q *QRLogin) call(ctx context.Context, path, uri string, data map[string]string) (udbReply, error) {
	body, _ := json.Marshal(map[string]any{
		"uri":       uri,
		"version":   "2.6",
		"context":   "WB-" + q.guid + "--",
		"appId":     udbAppID,
		"sdid":      "",
		"lcid":      "2052",
		"byPass":    "3",
		"requestId": strconv.FormatInt(time.Now().UnixNano()%1e9, 10),
		"authId":    "",
		"data":      data,
	})
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, q.base+path, bytes.NewReader(body))
	if err != nil {
		return udbReply{}, err
	}
	req.Header.Set("Content-Type", "application/json;charset=UTF-8")
	raw, err := q.do(req)
	if err != nil {
		return udbReply{}, err
	}
	var r udbReply
	if err := json.Unmarshal(raw, &r); err != nil {
		return udbReply{}, fmt.Errorf("虎牙登录接口返回了无法识别的内容：%w", err)
	}
	return r, nil
}

// do sends req as 虎牙's page would, keeping what it sets.
func (q *QRLogin) do(req *http.Request) ([]byte, error) {
	req.Header.Set("User-Agent", udbUA)
	req.Header.Set("Referer", huyaReferer)
	resp, err := q.client.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	q.keep(resp.Cookies())
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("虎牙登录接口 HTTP %d", resp.StatusCode)
	}
	return io.ReadAll(io.LimitReader(resp.Body, maxPageBytes))
}

func (q *QRLogin) keep(cs []*http.Cookie) {
	q.mu.Lock()
	defer q.mu.Unlock()
	for _, ck := range cs {
		if ck.MaxAge < 0 || ck.Value == "" {
			delete(q.cookies, ck.Name)
			continue
		}
		q.cookies[ck.Name] = ck
	}
}

// Start gets a QR code and its picture, a PNG.
func (q *QRLogin) Start(ctx context.Context) ([]byte, error) {
	r, err := q.call(ctx, "/qrLgn/getQrId", "70001", map[string]string{"behavior": "", "page": udbPage})
	if err != nil {
		return nil, err
	}
	if !r.ok() {
		return nil, r.err()
	}
	var d struct {
		QRID string `json:"qrId"`
	}
	if err := json.Unmarshal(r.Data, &d); err != nil || d.QRID == "" {
		return nil, errors.New("虎牙没有给出二维码")
	}
	q.qrID = d.QRID
	req, err := http.NewRequestWithContext(ctx, http.MethodGet,
		q.base+"/qrLgn/getQrImg?k="+url.QueryEscape(d.QRID)+"&appId="+udbAppID, nil)
	if err != nil {
		return nil, err
	}
	png, err := q.do(req)
	if err != nil {
		return nil, err
	}
	if !bytes.HasPrefix(png, []byte("\x89PNG")) {
		return nil, errors.New("虎牙二维码图片不是 PNG")
	}
	return png, nil
}

// Poll asks once where the code is. Confirmed, it has the login's cookies,
// those of the domains 虎牙 lists to visit too; an expired code is
// ErrQRExpired.
func (q *QRLogin) Poll(ctx context.Context) (QRStage, []*http.Cookie, error) {
	if q.qrID == "" {
		return QRWaiting, nil, errors.New("虎牙二维码还没生成")
	}
	r, err := q.call(ctx, "/qrLgn/tryQrLogin", "70003", map[string]string{
		"qrId": q.qrID, "remember": "1", "behavior": "", "page": udbPage,
	})
	if err != nil {
		return QRWaiting, nil, err
	}
	if !r.ok() {
		return QRWaiting, nil, fmt.Errorf("%w（%v）", ErrQRExpired, r.err())
	}
	var d struct {
		Stage         QRStage         `json:"stage"`
		DomainURLList json.RawMessage `json:"domainUrlList"`
	}
	if err := json.Unmarshal(r.Data, &d); err != nil {
		return QRWaiting, nil, fmt.Errorf("虎牙登录状态无法识别：%w", err)
	}
	if d.Stage != QRConfirmed {
		return d.Stage, nil, nil
	}
	for _, u := range domainURLs(d.DomainURLList) {
		if req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil); err == nil {
			_, _ = q.do(req) // a domain failing still leaves the others' cookies
		}
	}
	q.mu.Lock()
	defer q.mu.Unlock()
	out := make([]*http.Cookie, 0, len(q.cookies))
	for _, ck := range q.cookies {
		out = append(out, ck)
	}
	return QRConfirmed, out, nil
}

// domainURLs reads domainUrlList, a list of URLs or of objects holding one.
func domainURLs(raw json.RawMessage) []string {
	var urls []string
	if json.Unmarshal(raw, &urls) == nil {
		return urls
	}
	var objs []map[string]any
	if json.Unmarshal(raw, &objs) != nil {
		return nil
	}
	for _, o := range objs {
		for _, v := range o {
			if s, ok := v.(string); ok && (len(s) > 8 && s[:8] == "https://" || len(s) > 7 && s[:7] == "http://") {
				urls = append(urls, s)
			}
		}
	}
	return urls
}
