package relay

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strconv"
	"sync"
	"testing"
	"time"
)

// countingServer serves data with Range support and counts how many
// non-probe range requests it received, so tests can prove fan-out happened.
type countingServer struct {
	srv       *httptest.Server
	data      []byte
	mu        sync.Mutex
	full      int
	ranged    int
	concur    int
	maxConcur int
	delay     time.Duration
	// jitter makes later ranges sleep longer so completion order differs
	// from index order. Without it the ordering bug can pass by luck.
	jitter time.Duration
}

func newCountingServer(t *testing.T, data []byte, delay time.Duration) *countingServer {
	t.Helper()
	return newJitterServer(t, data, delay, 0)
}

func newJitterServer(t *testing.T, data []byte, delay, jitter time.Duration) *countingServer {
	t.Helper()
	c := &countingServer{data: data, delay: delay, jitter: jitter}
	mux := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		spec := r.Header.Get("Range")
		c.mu.Lock()
		if spec == "" {
			c.full++
		} else if spec != "bytes=0-0" {
			c.ranged++
		}
		c.concur++
		if c.concur > c.maxConcur {
			c.maxConcur = c.concur
		}
		c.mu.Unlock()
		defer func() {
			c.mu.Lock()
			c.concur--
			c.mu.Unlock()
		}()

		if spec == "" {
			w.Header().Set("Content-Length", strconv.Itoa(len(data)))
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write(data)
			return
		}
		start, end, ok := parseRange(spec, int64(len(data)))
		if !ok {
			w.WriteHeader(http.StatusRequestedRangeNotSatisfiable)
			return
		}
		w.Header().Set("Content-Range", fmt.Sprintf("bytes %d-%d/%d", start, end, len(data)))
		w.Header().Set("Content-Length", strconv.FormatInt(end-start+1, 10))
		w.Header().Set("Accept-Ranges", "bytes")
		w.WriteHeader(http.StatusPartialContent)
		body := data[start : end+1]
		if delay > 0 {
			time.Sleep(delay)
		}
		if c.jitter > 0 {
			// Reverse completion order: the piece with the highest start
			// returns first, so a writer that ignores idx scrambles the body.
			const mb = 1 << 20
			idx := start / mb
			maxIdx := (int64(len(data)) - 1) / mb
			time.Sleep(c.jitter * time.Duration(maxIdx-idx))
		}
		_, _ = w.Write(body)
	})
	c.srv = httptest.NewServer(mux)
	t.Cleanup(c.srv.Close)
	return c
}

func (c *countingServer) counts() (full, ranged, maxConcur int) {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.full, c.ranged, c.maxConcur
}

// relayURL renders an origin URL as a relay path: "/http://host/path".
func relayURL(origin string) string { return "/" + origin }

func digest(b []byte) string {
	h := sha256.Sum256(b)
	return "sha256:" + hex.EncodeToString(h[:])
}

// The relay must return byte-identical content and must actually fan out.
func TestRelayFansOutAndMatchesBytes(t *testing.T) {
	data := make([]byte, 24<<20) // 24MB: above minRangedSize
	for i := range data {
		data[i] = byte(i * 7)
	}
	origin := newCountingServer(t, data, 30*time.Millisecond)
	r := New(Options{Workers: 8, AllowPrivate: true})
	proxy := httptest.NewServer(r)
	defer proxy.Close()

	resp, err := http.Get(proxy.URL + relayURL(origin.srv.URL))
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	got, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatal(err)
	}
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status=%d", resp.StatusCode)
	}
	if resp.Header.Get("Content-Length") != strconv.Itoa(len(data)) {
		t.Errorf("content-length=%q want %d", resp.Header.Get("Content-Length"), len(data))
	}
	if digest(got) != digest(data) {
		t.Errorf("content mismatch: got %s want %s", digest(got), digest(data))
	}
	_, ranged, maxConcur := origin.counts()
	if ranged < 2 {
		t.Errorf("expected fan-out, got %d ranged requests", ranged)
	}
	if maxConcur < 2 {
		t.Errorf("expected concurrent origin requests, max=%d", maxConcur)
	}
}

// A client Range request must be served as a correct 206 sub-range.
func TestRelayPassesThroughClientRange(t *testing.T) {
	data := make([]byte, 12<<20)
	for i := range data {
		data[i] = byte(i)
	}
	origin := newCountingServer(t, data, 0)
	r := New(Options{Workers: 4, AllowPrivate: true})
	proxy := httptest.NewServer(r)
	defer proxy.Close()

	req, _ := http.NewRequest(http.MethodGet, proxy.URL+relayURL(origin.srv.URL), nil)
	req.Header.Set("Range", "bytes=1048576-2097151")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	got, _ := io.ReadAll(resp.Body)
	if resp.StatusCode != http.StatusPartialContent {
		t.Fatalf("status=%d, want 206", resp.StatusCode)
	}
	if want := data[1048576:2097152]; string(got) != string(want) {
		t.Errorf("sub-range mismatch: got %d bytes", len(got))
	}
	if resp.Header.Get("Content-Range") != fmt.Sprintf("bytes %d-%d/%d", 1048576, 2097151, len(data)) {
		t.Errorf("content-range=%q", resp.Header.Get("Content-Range"))
	}
}

// An origin that ignores Range must fall back to a single stream, not fail.
func TestRelayFallsBackWhenOriginIgnoresRange(t *testing.T) {
	data := make([]byte, 8<<20)
	for i := range data {
		data[i] = byte(i * 3)
	}
	var mu sync.Mutex
	full := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		full++
		mu.Unlock()
		w.Header().Set("Content-Length", strconv.Itoa(len(data)))
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write(data)
	}))
	defer srv.Close()

	r := New(Options{Workers: 4, AllowPrivate: true})
	proxy := httptest.NewServer(r)
	defer proxy.Close()

	resp, err := http.Get(proxy.URL + relayURL(srv.URL))
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	got, _ := io.ReadAll(resp.Body)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status=%d", resp.StatusCode)
	}
	if digest(got) != digest(data) {
		t.Error("fallback content mismatch")
	}
	mu.Lock()
	n := full
	mu.Unlock()
	if n < 1 {
		t.Error("expected at least one origin request")
	}
}

// A private address must be refused unless explicitly allowed.
func TestRelayBlocksPrivateByDefault(t *testing.T) {
	r := New(Options{Workers: 2})
	proxy := httptest.NewServer(r)
	defer proxy.Close()

	for _, target := range []string{"/http://127.0.0.1:1/x", "/http://10.0.0.1/x", "/http://localhost:8080/x"} {
		resp, err := http.Get(proxy.URL + target)
		if err != nil {
			t.Fatalf("%s: %v", target, err)
		}
		resp.Body.Close()
		if resp.StatusCode != http.StatusForbidden {
			t.Errorf("%s: status=%d, want 403", target, resp.StatusCode)
		}
	}
}

func TestRelayRejectsBadTargets(t *testing.T) {
	r := New(Options{AllowPrivate: true})
	proxy := httptest.NewServer(r)
	defer proxy.Close()

	for _, target := range []string{"/", "/notaurl", "/ftp://example.com/x", "/file:///etc/passwd"} {
		resp, err := http.Get(proxy.URL + target)
		if err != nil {
			t.Fatalf("%s: %v", target, err)
		}
		resp.Body.Close()
		if resp.StatusCode != http.StatusBadRequest {
			t.Errorf("%s: status=%d, want 400", target, resp.StatusCode)
		}
	}
}

func TestSplitRangeCoversAndBounds(t *testing.T) {
	cases := []struct {
		start, end int64
		workers    int
		minPieces  int
		maxSize    int64
	}{
		{0, 24<<20 - 1, 8, 3, maxPiece},
		{0, 1<<20 - 1, 8, 1, maxPiece},
		{1000, 2000, 16, 1, maxPiece},
		{0, 1<<30 - 1, 16, 16, maxPiece},
	}
	for _, c := range cases {
		ps := splitRange(c.start, c.end, c.workers)
		if len(ps) < c.minPieces {
			t.Errorf("%d-%d: %d pieces, want >= %d", c.start, c.end, len(ps), c.minPieces)
		}
		var sum int64
		for i, p := range ps {
			if p.start > p.end {
				t.Errorf("bad piece %+v", p)
			}
			if sz := p.end - p.start + 1; sz > c.maxSize {
				t.Errorf("piece %d size %d exceeds %d", i, sz, c.maxSize)
			}
			if i > 0 && p.start != ps[i-1].end+1 {
				t.Errorf("pieces not contiguous at %d", i)
			}
			sum += p.end - p.start + 1
		}
		if want := c.end - c.start + 1; sum != want {
			t.Errorf("%d-%d: pieces cover %d, want %d", c.start, c.end, sum, want)
		}
	}
}

func TestParseRangeAndContentRange(t *testing.T) {
	if s, e, ok := parseRange("bytes=0-99", 1000); !ok || s != 0 || e != 99 {
		t.Errorf("bytes=0-99 -> %d %d %v", s, e, ok)
	}
	if s, e, ok := parseRange("bytes=500-", 1000); !ok || s != 500 || e != 999 {
		t.Errorf("bytes=500- -> %d %d %v", s, e, ok)
	}
	if _, _, ok := parseRange("bytes=2000-3000", 1000); ok {
		t.Error("unsatisfiable range must fail")
	}
	if _, _, ok := parseRange("items=0-1", 1000); ok {
		t.Error("non-bytes unit must fail")
	}
	if got := parseContentRangeTotal("bytes 0-0/12345"); got != 12345 {
		t.Errorf("total=%d", got)
	}
	if got := parseContentRangeTotal("bytes 0-0/*"); got != -1 {
		t.Errorf("wildcard total=%d", got)
	}
}

func TestTargetFromPath(t *testing.T) {
	ok := []string{"/https://example.com/a", "/http://example.com/a?b=1"}
	for _, p := range ok {
		if _, good := targetFromPath(p); !good {
			t.Errorf("%s should parse", p)
		}
	}
	bad := []string{"/", "", "/example.com/a", "/ftp://example.com/a"}
	for _, p := range bad {
		if _, good := targetFromPath(p); good {
			t.Errorf("%s should not parse", p)
		}
	}
}

// Pieces that finish out of order must still be written in index order.
func TestRelayOrdersOutOfOrderPieces(t *testing.T) {
	data := make([]byte, 24<<20)
	for i := range data {
		data[i] = byte(i * 11)
	}
	// Reverse-ish completion order: later ranges return sooner.
	origin := newJitterServer(t, data, 0, 5*time.Millisecond)
	r := New(Options{Workers: 8, AllowPrivate: true})
	proxy := httptest.NewServer(r)
	defer proxy.Close()

	resp, err := http.Get(proxy.URL + relayURL(origin.srv.URL))
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	got, _ := io.ReadAll(resp.Body)
	if digest(got) != digest(data) {
		t.Fatalf("out-of-order pieces produced wrong bytes: got %s want %s", digest(got), digest(data))
	}
}
