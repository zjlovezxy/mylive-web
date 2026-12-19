package douyu

import (
	"container/list"
	"context"
	"crypto/md5"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"strings"
	"sync"
	"time"

	"github.com/MoeForge/moejs"
)

const (
	signCacheTTL        = 20 * time.Minute
	maxSignCacheEntries = 32
	signEvalTimeout     = 500 * time.Millisecond
)

var lookupSignFnScript, _ = moejs.CompileScript(
	"douyu_lookup_ub98484234",
	`typeof ub98484234 === "function" ? ub98484234 : undefined`,
)

type signCacheEntry struct {
	rid       string
	program   *moejs.Script
	expiresAt time.Time
}

type signerCache struct {
	mu    sync.Mutex
	order *list.List
	items map[string]*list.Element
}

func newSignerCache() *signerCache {
	return &signerCache{
		order: list.New(),
		items: make(map[string]*list.Element, maxSignCacheEntries),
	}
}

func (s *signerCache) get(rid string, now time.Time) (*moejs.Script, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()

	elem, ok := s.items[rid]
	if !ok {
		return nil, false
	}
	entry := elem.Value.(*signCacheEntry)
	if !now.Before(entry.expiresAt) {
		s.order.Remove(elem)
		delete(s.items, rid)
		return nil, false
	}
	s.order.MoveToFront(elem)
	return entry.program, true
}

func (s *signerCache) put(rid string, prog *moejs.Script, now time.Time) {
	s.mu.Lock()
	defer s.mu.Unlock()

	exp := now.Add(signCacheTTL)
	if elem, ok := s.items[rid]; ok {
		entry := elem.Value.(*signCacheEntry)
		entry.program = prog
		entry.expiresAt = exp
		s.order.MoveToFront(elem)
		return
	}

	for elem := s.order.Back(); elem != nil && s.order.Len() >= maxSignCacheEntries; {
		prev := elem.Prev()
		entry := elem.Value.(*signCacheEntry)
		if !now.Before(entry.expiresAt) {
			s.order.Remove(elem)
			delete(s.items, entry.rid)
		}
		elem = prev
	}
	for s.order.Len() >= maxSignCacheEntries {
		back := s.order.Back()
		if back == nil {
			break
		}
		evicted := back.Value.(*signCacheEntry)
		s.order.Remove(back)
		delete(s.items, evicted.rid)
	}

	elem := s.order.PushFront(&signCacheEntry{
		rid:       rid,
		program:   prog,
		expiresAt: exp,
	})
	s.items[rid] = elem
}

func (s *signerCache) delete(rid string) {
	s.mu.Lock()
	defer s.mu.Unlock()

	if elem, ok := s.items[rid]; ok {
		s.order.Remove(elem)
		delete(s.items, rid)
	}
}

func (s *signerCache) len() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.order.Len()
}

func compileSignProgram(realRID, jsCode string) (*moejs.Script, error) {
	code := strings.TrimSpace(jsCode)
	if code == "" {
		return nil, errors.New("douyu: empty homeH5Enc script")
	}
	prog, err := moejs.CompileScript("homeH5Enc_"+realRID, code)
	if err != nil {
		return nil, fmt.Errorf("douyu: compile homeH5Enc for room %s: %w", realRID, err)
	}
	return prog, nil
}

func evalSignProgram(ctx context.Context, prog *moejs.Script, realRID, did string, ts int64) (string, error) {
	if prog == nil {
		return "", errors.New("douyu: nil sign program")
	}
	if err := ctx.Err(); err != nil {
		return "", err
	}
	if did == "" {
		did = DefaultDID
	}

	rt := moejs.NewRuntime(moejs.Options{MemoryLimit: 8 << 20})
	err := rt.SetGlobal("CryptoJS", map[string]any{
		"MD5": moejs.NativeFunc(func(r *moejs.Realm, _ moejs.Value, args []moejs.Value) (moejs.Value, error) {
			var input string
			arg := moejs.Arg(args, 0)
			if !arg.IsNullish() {
				s, err := r.ToString(arg)
				if err != nil {
					return moejs.Undefined(), err
				}
				input = s.GoString()
			}
			sum := md5.Sum([]byte(input))
			digest := hex.EncodeToString(sum[:])
			return r.FromGo(map[string]any{
				"toString": moejs.NativeFunc(func(*moejs.Realm, moejs.Value, []moejs.Value) (moejs.Value, error) {
					return moejs.String(digest), nil
				}),
			})
		}),
	})
	if err != nil {
		return "", fmt.Errorf("douyu: install CryptoJS: %w", err)
	}

	timer := time.AfterFunc(signEvalTimeout, func() {
		rt.Interrupt(errors.New("douyu sign eval timeout"))
	})
	defer timer.Stop()

	stopCtx := context.AfterFunc(ctx, func() {
		rt.Interrupt(context.Cause(ctx))
	})
	defer stopCtx()

	if _, err := rt.RunScript(prog); err != nil {
		if ctxErr := ctx.Err(); ctxErr != nil {
			return "", ctxErr
		}
		return "", fmt.Errorf("douyu: run homeH5Enc program: %w", err)
	}

	fn, err := rt.RunScript(lookupSignFnScript)
	if err != nil {
		if ctxErr := ctx.Err(); ctxErr != nil {
			return "", ctxErr
		}
		return "", fmt.Errorf("douyu: lookup ub98484234: %w", err)
	}
	if fn.IsNullish() {
		return "", errors.New("douyu: ub98484234 function missing in homeH5Enc script")
	}

	val, err := rt.CallFunction(fn, moejs.Undefined(), moejs.String(realRID), moejs.String(did), moejs.Int(ts))
	if err != nil {
		if ctxErr := ctx.Err(); ctxErr != nil {
			return "", ctxErr
		}
		return "", fmt.Errorf("douyu: invoke ub98484234: %w", err)
	}
	if val.IsNullish() {
		return "", errors.New("douyu: ub98484234 returned empty value")
	}
	strVal, err := rt.Realm().ToString(val)
	if err != nil {
		return "", fmt.Errorf("douyu: stringify ub98484234 output: %w", err)
	}
	out := strings.Clone(strings.TrimSpace(strVal.GoString()))
	if out == "" || !strings.Contains(out, "sign=") {
		return "", fmt.Errorf("douyu: invalid ub98484234 output %q", out)
	}
	return out, nil
}

// Sign compiles (or reuses a cached compiled program for) the room's homeH5Enc
// ub98484234 cipher and evaluates v=...&did=...&tt=...&sign={32hex} in an
// isolated pure-Go moejs runtime.
func (c *Client) Sign(ctx context.Context, realRID, did string, ts int64) (string, error) {
	query, _, err := c.signWithCache(ctx, realRID, did, ts, false)
	return query, err
}

// InvalidateSignCache removes a room's compiled homeH5Enc program from the cache.
func (c *Client) InvalidateSignCache(realRID string) {
	c.signCache.delete(strings.TrimSpace(realRID))
}

func (c *Client) signWithCache(ctx context.Context, realRID, did string, ts int64, forceRefresh bool) (string, bool, error) {
	realRID = strings.TrimSpace(realRID)
	if realRID == "" {
		return "", false, errors.New("douyu: empty real room id")
	}
	if did == "" {
		did = c.resolveDID()
	}

	now := c.now()
	if !forceRefresh {
		if prog, ok := c.signCache.get(realRID, now); ok {
			out, err := evalSignProgram(ctx, prog, realRID, did, ts)
			if err == nil {
				return out, true, nil
			}
			if ctx.Err() != nil {
				return "", true, err
			}
			c.signCache.delete(realRID)
		}
	} else {
		c.signCache.delete(realRID)
	}

	jsCode, err := c.fetchHomeH5Enc(ctx, realRID)
	if err != nil {
		return "", false, err
	}
	prog, err := compileSignProgram(realRID, jsCode)
	if err != nil {
		return "", false, err
	}
	out, err := evalSignProgram(ctx, prog, realRID, did, ts)
	if err != nil {
		return "", false, err
	}
	c.signCache.put(realRID, prog, c.now())
	return out, false, nil
}

func (c *Client) fetchHomeH5Enc(ctx context.Context, realRID string) (string, error) {
	endpoint := strings.TrimRight(c.webBase(), "/") + "/swf_api/homeH5Enc?rids=" + url.QueryEscape(realRID)
	body, err := c.doGet(ctx, endpoint, DesktopUA, c.roomReferer(realRID), c.cookie())
	if err != nil {
		return "", err
	}
	var res struct {
		Error int               `json:"error"`
		Msg   string            `json:"msg"`
		Data  map[string]string `json:"data"`
	}
	if err := json.Unmarshal(body, &res); err != nil {
		return "", fmt.Errorf("douyu: decode homeH5Enc response: %w", err)
	}
	if res.Error != 0 && len(res.Data) == 0 {
		return "", fmt.Errorf("douyu: homeH5Enc error %d: %s", res.Error, res.Msg)
	}
	code := strings.TrimSpace(res.Data["room"+realRID])
	if code == "" {
		return "", fmt.Errorf("douyu: missing room%s script in homeH5Enc", realRID)
	}
	return code, nil
}
