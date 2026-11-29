// Package relay is a local multiplexing reverse proxy: it turns one client
// request into N parallel Range requests to the origin, transparently.
//
// A client (curl, an agent's web_fetch, any HTTP tool) points at
// http://127.0.0.1:PORT/<origin-url> and gets a normal HTTP response. Behind
// that, the relay probes the origin, splits the body into small ranges and
// fetches them concurrently, then streams them back in order.
//
// This helps exactly one case: an origin that is slow per connection but
// supports Range. If the origin ignores Range, or the link itself is the
// bottleneck, the relay falls back to a single stream and costs nothing.
package relay

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"
)

const (
	// DefaultListen is the loopback address the relay binds by default.
	DefaultListen = "127.0.0.1:8787"
	// minRangedSize is the smallest body worth splitting. Below this the
	// extra requests cost more than the parallelism gains.
	minRangedSize = 4 << 20
	// targetPiece is the preferred piece size. Small pieces keep first-byte
	// latency low and bound memory (workers x targetPiece).
	targetPiece = 1 << 20
	// maxPiece caps a single piece so one slow range cannot stall the stream.
	maxPiece = 4 << 20
	// maxWorkers caps concurrent origin connections.
	maxWorkers = 16
	// probeTimeout bounds the Range probe.
	probeTimeout = 6 * time.Second
)

// Relay is the proxy handler. It is safe for concurrent use.
type Relay struct {
	client       *http.Client
	workers      int
	allowPrivate bool
	logf         func(string, ...any)
}

// Options configures a Relay.
type Options struct {
	// Workers is the maximum number of concurrent origin connections.
	// Defaults to 8; clamped to [1, maxWorkers].
	Workers int
	// AllowPrivate permits proxying to loopback/private addresses. Off by
	// default: a local proxy that can reach the LAN is an SSRF vector for any
	// local process, including a web page.
	AllowPrivate bool
	// Logf receives bounded access/error lines. Defaults to io.Discard.
	Logf func(string, ...any)
}

// New creates a Relay with a shared, keep-alive connection pool.
func New(opts Options) *Relay {
	workers := opts.Workers
	if workers < 1 {
		workers = 8
	}
	if workers > maxWorkers {
		workers = maxWorkers
	}
	logf := opts.Logf
	if logf == nil {
		logf = func(string, ...any) {}
	}
	return &Relay{
		client: &http.Client{
			Transport: &http.Transport{
				Proxy:                 http.ProxyFromEnvironment,
				DialContext:           (&net.Dialer{Timeout: 10 * time.Second, KeepAlive: 30 * time.Second}).DialContext,
				MaxIdleConns:          2 * maxWorkers,
				MaxIdleConnsPerHost:   maxWorkers,
				IdleConnTimeout:       90 * time.Second,
				TLSHandshakeTimeout:   10 * time.Second,
				ResponseHeaderTimeout: 30 * time.Second,
				ForceAttemptHTTP2:     true,
			},
			// No global timeout: a relay streams bodies of arbitrary size.
			CheckRedirect: func(req *http.Request, via []*http.Request) error {
				if len(via) >= 10 {
					return errors.New("too many redirects")
				}
				if req.URL.Scheme == "http" && len(via) > 0 && via[len(via)-1].URL.Scheme == "https" {
					return errors.New("refused https to http downgrade")
				}
				return nil
			},
		},
		workers:      workers,
		allowPrivate: opts.AllowPrivate,
		logf:         logf,
	}
}

// targetFromPath extracts the origin URL from a request path.
//
//	/https://example.com/a/b?x=1  -> https://example.com/a/b?x=1
//	/http://example.com/a         -> http://example.com/a
func targetFromPath(p string) (string, bool) {
	raw := strings.TrimPrefix(p, "/")
	if raw == "" {
		return "", false
	}
	u, err := url.Parse(raw)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
		return "", false
	}
	return raw, true
}

// isPrivateHost reports whether the URL points at a loopback, private or
// link-local address. Hostnames are allowed: resolving every name would add
// latency and a DNS-rebinding window.
func isPrivateHost(u *url.URL) bool {
	host := u.Hostname()
	if strings.EqualFold(host, "localhost") || strings.HasSuffix(strings.ToLower(host), ".localhost") {
		return true
	}
	ip := net.ParseIP(host)
	if ip == nil {
		return false
	}
	return ip.IsLoopback() || ip.IsPrivate() || ip.IsLinkLocalUnicast() || ip.IsUnspecified()
}

func (r *Relay) ServeHTTP(w http.ResponseWriter, req *http.Request) {
	if req.Method == http.MethodGet && req.URL.Path == "/healthz" {
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"ok":true,"service":"opendrain-relay"}`+"\n")
		return
	}
	target, ok := targetFromPath(req.URL.Path)
	if !ok {
		http.Error(w, "usage: GET /<scheme>://<host>/<path>", http.StatusBadRequest)
		return
	}
	u, _ := url.Parse(target)
	if !r.allowPrivate && isPrivateHost(u) {
		http.Error(w, "refusing to proxy a private address (use --allow-private)", http.StatusForbidden)
		return
	}
	if req.Method != http.MethodGet && req.Method != http.MethodHead {
		http.Error(w, "only GET and HEAD are supported", http.StatusMethodNotAllowed)
		return
	}

	ctx, cancel := context.WithCancel(req.Context())
	defer cancel()

	started := time.Now()
	origin, err := r.newOriginRequest(ctx, req, target)
	if err != nil {
		http.Error(w, "bad origin request: "+err.Error(), http.StatusBadRequest)
		return
	}

	info, err := r.probe(ctx, origin)
	if err != nil {
		r.logf("probe failed %s: %v", target, err)
		http.Error(w, "origin unreachable: "+err.Error(), http.StatusBadGateway)
		return
	}

	// A HEAD, an origin without Range, or a small body: pass straight through.
	if req.Method == http.MethodHead || !info.rangeOK || info.size < minRangedSize {
		r.passThrough(w, origin, info)
		return
	}

	start, end := int64(0), info.size-1
	if spec := req.Header.Get("Range"); spec != "" {
		s, e, ok := parseRange(spec, info.size)
		if !ok {
			w.Header().Set("Content-Range", fmt.Sprintf("bytes */%d", info.size))
			http.Error(w, "requested range not satisfiable", http.StatusRequestedRangeNotSatisfiable)
			return
		}
		start, end = s, e
	}

	pieces := splitRange(start, end, r.workers)
	r.logf("relay %s %d-%d/%d in %d pieces", target, start, end, info.size, len(pieces))

	w.Header().Set("Accept-Ranges", "bytes")
	if info.contentType != "" {
		w.Header().Set("Content-Type", info.contentType)
	}
	if info.etag != "" {
		w.Header().Set("ETag", info.etag)
	}
	if start == 0 && end == info.size-1 {
		w.Header().Set("Content-Length", strconv.FormatInt(info.size, 10))
		w.WriteHeader(http.StatusOK)
	} else {
		w.Header().Set("Content-Range", fmt.Sprintf("bytes %d-%d/%d", start, end, info.size))
		w.Header().Set("Content-Length", strconv.FormatInt(end-start+1, 10))
		w.WriteHeader(http.StatusPartialContent)
	}

	if err := r.stream(ctx, w, origin, pieces); err != nil {
		r.logf("stream aborted %s after %v: %v", target, time.Since(started).Round(time.Millisecond), err)
		return
	}
	r.logf("relay done %s %d bytes in %v", target, end-start+1, time.Since(started).Round(time.Millisecond))
}

// originInfo is what the relay needs to know about the origin before streaming.
type originInfo struct {
	size        int64
	rangeOK     bool
	contentType string
	etag        string
}

// newOriginRequest builds the upstream request, dropping hop-by-hop and
// client-specific headers.
func (r *Relay) newOriginRequest(ctx context.Context, req *http.Request, target string) (*http.Request, error) {
	or, err := http.NewRequestWithContext(ctx, req.Method, target, nil)
	if err != nil {
		return nil, err
	}
	or.Header.Set("User-Agent", "opendrain-relay/0.4")
	or.Header.Set("Accept-Encoding", "identity")
	return or, nil
}

// probe asks the origin for the first byte and learns size + Range support.
func (r *Relay) probe(ctx context.Context, origin *http.Request) (originInfo, error) {
	info := originInfo{size: -1}
	pctx, cancel := context.WithTimeout(ctx, probeTimeout)
	defer cancel()

	req := origin.Clone(pctx)
	req.Header.Set("Range", "bytes=0-0")
	resp, err := r.client.Do(req)
	if err != nil {
		return info, err
	}
	defer resp.Body.Close()
	_, _ = io.CopyN(io.Discard, resp.Body, 1)

	info.contentType = resp.Header.Get("Content-Type")
	info.etag = resp.Header.Get("ETag")
	switch {
	case resp.StatusCode == http.StatusPartialContent:
		info.rangeOK = true
		info.size = parseContentRangeTotal(resp.Header.Get("Content-Range"))
	case resp.StatusCode == http.StatusOK:
		info.rangeOK = false
		info.size = resp.ContentLength
	default:
		return info, fmt.Errorf("origin returned http %d", resp.StatusCode)
	}
	if info.size <= 0 {
		// Unknown length: ranged fan-out is impossible.
		info.rangeOK = false
	}
	return info, nil
}

// passThrough forwards a single upstream response unchanged.
func (r *Relay) passThrough(w http.ResponseWriter, origin *http.Request, info originInfo) {
	resp, err := r.client.Do(origin)
	if err != nil {
		http.Error(w, "origin unreachable: "+err.Error(), http.StatusBadGateway)
		return
	}
	defer resp.Body.Close()
	if info.contentType != "" {
		w.Header().Set("Content-Type", info.contentType)
	}
	if info.etag != "" {
		w.Header().Set("ETag", info.etag)
	}
	w.Header().Set("Accept-Ranges", "bytes")
	w.WriteHeader(resp.StatusCode)
	_, _ = io.Copy(w, resp.Body)
}

// piece is one byte range of the response.
type piece struct {
	start, end int64 // inclusive
}

// splitRange cuts [start,end] into at most workers pieces, each <= maxPiece.
func splitRange(start, end int64, workers int) []piece {
	total := end - start + 1
	if total <= 0 {
		return nil
	}
	if workers < 1 {
		workers = 1
	}
	size := total / int64(workers)
	if size < targetPiece {
		size = targetPiece
	}
	if size > maxPiece {
		size = maxPiece
	}
	var out []piece
	for off := start; off <= end; {
		e := off + size - 1
		if e > end {
			e = end
		}
		out = append(out, piece{start: off, end: e})
		off = e + 1
	}
	return out
}

// stream fetches pieces concurrently and writes them to w in order.
//
// A bounded result channel provides backpressure: if the client is slow,
// workers stop reading from the origin, so memory stays at roughly
// workers x maxPiece instead of buffering the whole body.
func (r *Relay) stream(ctx context.Context, w io.Writer, origin *http.Request, pieces []piece) error {
	if len(pieces) == 0 {
		return nil
	}
	workers := r.workers
	if workers > len(pieces) {
		workers = len(pieces)
	}

	type result struct {
		idx  int
		data []byte
		err  error
	}
	work := make(chan int)
	results := make(chan result, workers)

	var wg sync.WaitGroup
	for i := 0; i < workers; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for idx := range work {
				p := pieces[idx]
				data, err := r.fetchPiece(ctx, origin, p)
				select {
				case results <- result{idx: idx, data: data, err: err}:
				case <-ctx.Done():
					return
				}
			}
		}()
	}
	go func() {
		defer close(work)
		for i := range pieces {
			select {
			case work <- i:
			case <-ctx.Done():
				return
			}
		}
	}()

	// Workers finish out of order, so results must be reordered by index
	// before writing. Writing in completion order silently scrambles the body.
	pending := make(map[int]result, len(pieces))
	next := 0
	var firstErr error
	remaining := len(pieces)
	for remaining > 0 {
		var res result
		select {
		case res = <-results:
		case <-ctx.Done():
			wg.Wait()
			return ctx.Err()
		}
		remaining--
		if res.err != nil {
			if firstErr == nil {
				firstErr = res.err
			}
			// A missing piece leaves a hole; drop the rest and report.
			pending[res.idx] = res
		} else {
			pending[res.idx] = res
		}
		for {
			r, ok := pending[next]
			if !ok {
				break
			}
			delete(pending, next)
			next++
			if r.err != nil {
				continue
			}
			if _, err := w.Write(r.data); err != nil {
				wg.Wait()
				return err
			}
		}
	}
	wg.Wait()
	return firstErr
}

// fetchPiece downloads one byte range, retrying on another connection.
func (r *Relay) fetchPiece(ctx context.Context, origin *http.Request, p piece) ([]byte, error) {
	var lastErr error
	for attempt := 0; attempt < 3; attempt++ {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		req := origin.Clone(ctx)
		req.Header.Set("Range", fmt.Sprintf("bytes=%d-%d", p.start, p.end))
		resp, err := r.client.Do(req)
		if err != nil {
			lastErr = err
			continue
		}
		if resp.StatusCode != http.StatusPartialContent && resp.StatusCode != http.StatusOK {
			_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 512))
			resp.Body.Close()
			lastErr = fmt.Errorf("origin returned http %d for bytes=%d-%d", resp.StatusCode, p.start, p.end)
			continue
		}
		buf := make([]byte, 0, p.end-p.start+1)
		n, err := io.CopyN(&sliceWriter{&buf}, resp.Body, p.end-p.start+1)
		resp.Body.Close()
		if err != nil && err != io.EOF {
			lastErr = fmt.Errorf("piece %d-%d: %w", p.start, p.end, err)
			continue
		}
		if int64(len(buf)) != p.end-p.start+1 {
			lastErr = fmt.Errorf("short piece %d-%d: got %d", p.start, p.end, n)
			continue
		}
		return buf, nil
	}
	return nil, lastErr
}

// sliceWriter appends to a byte slice without the io.Copy 32KB default.
type sliceWriter struct{ b *[]byte }

func (s *sliceWriter) Write(p []byte) (int, error) {
	*s.b = append(*s.b, p...)
	return len(p), nil
}

// parseRange parses "bytes=start-end" against a known size.
func parseRange(spec string, size int64) (int64, int64, bool) {
	if !strings.HasPrefix(spec, "bytes=") {
		return 0, 0, false
	}
	spec = strings.TrimPrefix(spec, "bytes=")
	parts := strings.SplitN(spec, "-", 2)
	if len(parts) != 2 {
		return 0, 0, false
	}
	start, err := strconv.ParseInt(strings.TrimSpace(parts[0]), 10, 64)
	if err != nil || start < 0 {
		return 0, 0, false
	}
	end := size - 1
	if strings.TrimSpace(parts[1]) != "" {
		v, err := strconv.ParseInt(strings.TrimSpace(parts[1]), 10, 64)
		if err != nil {
			return 0, 0, false
		}
		end = v
	}
	if end >= size {
		end = size - 1
	}
	if start > end || start >= size {
		return 0, 0, false
	}
	return start, end, true
}

// parseContentRangeTotal turns "bytes 0-0/12345" into 12345, or -1.
func parseContentRangeTotal(v string) int64 {
	_, total, ok := strings.Cut(v, "/")
	if !ok {
		return -1
	}
	total = strings.TrimSpace(total)
	if total == "*" {
		return -1
	}
	n, err := strconv.ParseInt(total, 10, 64)
	if err != nil {
		return -1
	}
	return n
}
