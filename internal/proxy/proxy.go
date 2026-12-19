package proxy

import (
	"crypto/rand"
	"crypto/tls"
	"encoding/hex"
	"errors"
	"io"
	"maps"
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"sync"
	"time"

	"mylive-web/internal/live"
)

const (
	defaultTTL        = 6 * time.Hour
	maxEntries        = 4096
	maxPlaylistBytes  = 4 << 20
	proxyPrefix       = "/proxy/"
)

var reTagURI = regexp.MustCompile(`URI="([^"]+)"`)

type entry struct {
	url       string
	headers   map[string]string
	expiresAt time.Time
}

// Proxy forwards registered upstream stream URLs with their required headers
// behind opaque tokens (avoiding SSRF) and rewrites HLS playlists so segments
// and nested playlists also route through /proxy/<token>.
type Proxy struct {
	client  *http.Client
	mu      sync.RWMutex
	entries map[string]entry
	order   []string
	ttl     time.Duration
}

func New() *Proxy {
	tr := http.DefaultTransport.(*http.Transport).Clone()
	tr.TLSClientConfig = &tls.Config{CipherSuites: live.LegacyCipherSuites()}
	tr.ResponseHeaderTimeout = 15 * time.Second
	tr.MaxIdleConnsPerHost = 16
	return &Proxy{
		client:  &http.Client{Transport: tr},
		entries: make(map[string]entry),
		ttl:     defaultTTL,
	}
}

func (p *Proxy) Register(rawURL string, headers map[string]string) string {
	rawURL = strings.TrimSpace(rawURL)
	if rawURL == "" {
		return ""
	}
	u, err := url.Parse(rawURL)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") {
		return ""
	}

	var b [16]byte
	if _, err := rand.Read(b[:]); err != nil {
		return ""
	}
	token := hex.EncodeToString(b[:])
	now := time.Now()
	hdrCopy := make(map[string]string, len(headers))
	maps.Copy(hdrCopy, headers)

	p.mu.Lock()
	p.evictLocked(now)
	p.entries[token] = entry{
		url:       rawURL,
		headers:   hdrCopy,
		expiresAt: now.Add(p.ttl),
	}
	p.order = append(p.order, token)
	p.mu.Unlock()

	return proxyPrefix + token
}

func (p *Proxy) evictLocked(now time.Time) {
	if len(p.entries) < maxEntries {
		return
	}
	// First drop expired entries.
	kept := p.order[:0]
	for _, k := range p.order {
		e, ok := p.entries[k]
		if !ok || now.After(e.expiresAt) {
			delete(p.entries, k)
			continue
		}
		kept = append(kept, k)
	}
	p.order = kept
	// Still over cap: drop oldest entries until below limit.
	for len(p.entries) >= maxEntries && len(p.order) > 0 {
		oldest := p.order[0]
		p.order = p.order[1:]
		delete(p.entries, oldest)
	}
}

func (p *Proxy) lookup(token string) (entry, bool) {
	p.mu.RLock()
	e, ok := p.entries[token]
	p.mu.RUnlock()
	if !ok {
		return entry{}, false
	}
	if time.Now().After(e.expiresAt) {
		p.mu.Lock()
		delete(p.entries, token)
		p.mu.Unlock()
		return entry{}, false
	}
	return e, true
}

func (p *Proxy) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	token := strings.TrimPrefix(r.URL.Path, proxyPrefix)
	if token == "" || strings.Contains(token, "/") {
		http.NotFound(w, r)
		return
	}
	e, ok := p.lookup(token)
	if !ok {
		http.Error(w, "stream token expired or not found", http.StatusNotFound)
		return
	}

	req, err := http.NewRequestWithContext(r.Context(), r.Method, e.url, nil)
	if err != nil {
		http.Error(w, "bad upstream url", http.StatusBadGateway)
		return
	}
	for k, v := range e.headers {
		if strings.TrimSpace(k) != "" && strings.TrimSpace(v) != "" {
			req.Header.Set(k, v)
		}
	}
	if rng := r.Header.Get("Range"); rng != "" {
		req.Header.Set("Range", rng)
	}
	if req.Header.Get("User-Agent") == "" {
		req.Header.Set("User-Agent", live.DesktopUA)
	}
	req.Header.Set("Accept-Encoding", "identity")

	resp, err := p.client.Do(req)
	if err != nil {
		if !errors.Is(err, r.Context().Err()) {
			http.Error(w, "upstream error: "+err.Error(), http.StatusBadGateway)
		}
		return
	}
	defer resp.Body.Close()

	ct := resp.Header.Get("Content-Type")
	lowerCT := strings.ToLower(ct)
	upstreamURL := resp.Request.URL
	isPlaylist := strings.Contains(lowerCT, "mpegurl") ||
		(upstreamURL != nil && strings.HasSuffix(strings.ToLower(upstreamURL.Path), ".m3u8"))

	w.Header().Set("Access-Control-Allow-Origin", "*")
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("X-Content-Type-Options", "nosniff")

	if isPlaylist && resp.StatusCode == http.StatusOK && r.Method == http.MethodGet {
		body, err := io.ReadAll(io.LimitReader(resp.Body, maxPlaylistBytes+1))
		if err != nil {
			http.Error(w, "failed to read playlist", http.StatusBadGateway)
			return
		}
		if len(body) > maxPlaylistBytes {
			http.Error(w, "playlist too large", http.StatusBadGateway)
			return
		}
		rewritten := p.rewritePlaylist(string(body), upstreamURL, e.headers)
		w.Header().Set("Content-Type", "application/vnd.apple.mpegurl")
		w.WriteHeader(http.StatusOK)
		_, _ = io.WriteString(w, rewritten)
		return
	}

	if ct != "" {
		w.Header().Set("Content-Type", ct)
	}
	if cl := resp.Header.Get("Content-Length"); cl != "" {
		w.Header().Set("Content-Length", cl)
	}
	if cr := resp.Header.Get("Content-Range"); cr != "" {
		w.Header().Set("Content-Range", cr)
	}
	if ar := resp.Header.Get("Accept-Ranges"); ar != "" {
		w.Header().Set("Accept-Ranges", ar)
	}
	w.WriteHeader(resp.StatusCode)
	if r.Method == http.MethodHead {
		return
	}

	if flusher, ok := w.(http.Flusher); ok {
		fw := &flushWriter{w: w, f: flusher}
		buf := make([]byte, 32*1024)
		_, _ = io.CopyBuffer(fw, resp.Body, buf)
		return
	}
	_, _ = io.Copy(w, resp.Body)
}

func (p *Proxy) rewritePlaylist(content string, base *url.URL, headers map[string]string) string {
	lines := strings.Split(content, "\n")
	for i, line := range lines {
		trimmed := strings.TrimSpace(line)
		if trimmed == "" {
			continue
		}
		if strings.HasPrefix(trimmed, "#") {
			if strings.Contains(trimmed, `URI="`) {
				lines[i] = reTagURI.ReplaceAllStringFunc(line, func(match string) string {
					sub := reTagURI.FindStringSubmatch(match)
					if len(sub) != 2 {
						return match
					}
					resolved := resolveURL(base, sub[1])
					if tok := p.Register(resolved, headers); tok != "" {
						return `URI="` + tok + `"`
					}
					return match
				})
			}
			continue
		}
		resolved := resolveURL(base, trimmed)
		if tok := p.Register(resolved, headers); tok != "" {
			lines[i] = tok
		}
	}
	return strings.Join(lines, "\n")
}

func resolveURL(base *url.URL, ref string) string {
	ref = strings.TrimSpace(ref)
	if ref == "" {
		return ""
	}
	if strings.HasPrefix(ref, "http://") || strings.HasPrefix(ref, "https://") {
		return ref
	}
	if base == nil {
		return ref
	}
	u, err := url.Parse(ref)
	if err != nil {
		return ref
	}
	return base.ResolveReference(u).String()
}

type flushWriter struct {
	w io.Writer
	f http.Flusher
}

func (fw *flushWriter) Write(p []byte) (int, error) {
	n, err := fw.w.Write(p)
	if n > 0 {
		fw.f.Flush()
	}
	return n, err
}
