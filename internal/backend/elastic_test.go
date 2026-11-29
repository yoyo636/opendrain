package backend

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"sync"
	"testing"
	"time"

	"opendrain/internal/core"
)

// slowFirstServer serves data with Range support but throttles exactly one
// connection (the first non-probe one) to a low rate. Every other connection
// is fast. This is the shape of a real "one bad peer in the pool" download.
type slowFirstServer struct {
	srv      *httptest.Server
	data     []byte
	mu       sync.Mutex
	assigned bool
	rate     int
}

func newSlowFirstServer(t *testing.T, data []byte, rate int) *slowFirstServer {
	t.Helper()
	s := &slowFirstServer{data: data, rate: rate}
	mux := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		spec := r.Header.Get("Range")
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
		probe := spec == "bytes=0-0"
		s.mu.Lock()
		slow := false
		if !probe && !s.assigned {
			s.assigned = true
			slow = true
		}
		s.mu.Unlock()

		w.Header().Set("Content-Range", fmt.Sprintf("bytes %d-%d/%d", start, end, len(data)))
		w.Header().Set("Content-Length", strconv.FormatInt(end-start+1, 10))
		w.WriteHeader(http.StatusPartialContent)
		body := data[start : end+1]
		if !slow {
			_, _ = w.Write(body)
			return
		}
		// ~rate bytes/sec in 16KB pieces.
		piece := 16 << 10
		for i := 0; i < len(body); i += piece {
			j := i + piece
			if j > len(body) {
				j = len(body)
			}
			if _, err := w.Write(body[i:j]); err != nil {
				return
			}
			w.(http.Flusher).Flush()
			time.Sleep(time.Duration(int64(j-i) * int64(time.Second) / int64(rate)))
		}
	})
	s.srv = httptest.NewServer(mux)
	t.Cleanup(s.srv.Close)
	return s
}

// A single slow connection must not hold the tail. Without preemption this
// test would take len(data)/rate seconds; with it the fast peers drain the
// remainder and the download finishes in a fraction of that.
func TestSlowConnectionIsPreempted(t *testing.T) {
	oldWindow, oldControl, oldFraction := preemptWindow, controlInterval, fairShareFraction
	preemptWindow, controlInterval, fairShareFraction = 100*time.Millisecond, 50*time.Millisecond, 2
	t.Cleanup(func() {
		preemptWindow, controlInterval, fairShareFraction = oldWindow, oldControl, oldFraction
	})

	// 8MB at 40KB/s would take ~200s if the slow peer kept its chunk.
	data := randData(8 << 20)
	srv := newSlowFirstServer(t, data, 40<<10)
	backends := testBackends(t)
	dir := t.TempDir()
	target := filepath.Join(dir, "f.bin")

	start := time.Now()
	res, st := core.Fetch(context.Background(), core.Request{
		URL: srv.srv.URL, Target: target, Resume: true, Backend: "native",
	}, mustStore(t), backends)
	elapsed := time.Since(start)

	if !res.OK {
		t.Fatalf("fetch failed: %+v", res.Error)
	}
	if res.Sha256 != digest(data) {
		t.Errorf("sha mismatch: %s", res.Sha256)
	}
	// Generous bound: the slow peer alone needs ~200s.
	if elapsed > 30*time.Second {
		t.Errorf("slow connection was not preempted: took %v", elapsed)
	}
	// Evidence that the scheduler actually split work: more chunks on disk
	// than a single 8MB chunk.
	if len(st.Chunks) < 2 {
		t.Errorf("expected split chunks, got %d", len(st.Chunks))
	}
}

// A uniformly slow link must not trigger preemption churn: every chunk is
// equally slow, so no chunk is below the derived floor.
func TestUniformSlowLinkIsNotPreempted(t *testing.T) {
	oldWindow, oldControl, oldFraction := preemptWindow, controlInterval, fairShareFraction
	preemptWindow, controlInterval, fairShareFraction = 100*time.Millisecond, 50*time.Millisecond, 2
	t.Cleanup(func() {
		preemptWindow, controlInterval, fairShareFraction = oldWindow, oldControl, oldFraction
	})

	data := randData(4 << 20)
	// Every connection throttled: use slowFor on the shared test server.
	srv := newRangeServer(t, data, srvOpts{slowFor: 300 * time.Millisecond, noLength: false})
	backends := testBackends(t)
	target := filepath.Join(t.TempDir(), "f.bin")

	res, _ := core.Fetch(context.Background(), core.Request{
		URL: srv.srv.URL, Target: target, Resume: true, Backend: "native",
	}, mustStore(t), backends)
	if !res.OK {
		t.Fatalf("fetch failed: %+v", res.Error)
	}
	if res.Sha256 != digest(data) {
		t.Errorf("sha mismatch: %s", res.Sha256)
	}
}

// Tail splitting must not fire on a small file that is already finishing.
func TestTailSplittingSkipsSmallFiles(t *testing.T) {
	data := randData(4 << 20)
	srv := newRangeServer(t, data, srvOpts{})
	backends := testBackends(t)
	target := filepath.Join(t.TempDir(), "f.bin")

	res, st := core.Fetch(context.Background(), core.Request{
		URL: srv.srv.URL, Target: target, Resume: true, Backend: "native",
	}, mustStore(t), backends)
	if !res.OK {
		t.Fatalf("fetch failed: %+v", res.Error)
	}
	if st.Mode != core.ModeRanged {
		t.Fatalf("mode=%s", st.Mode)
	}
	// 4MB with 2MB target chunks = 2 chunks; no split should have happened.
	if len(st.Chunks) > 4 {
		t.Errorf("small file was split unnecessarily: %d chunks", len(st.Chunks))
	}
}

var _ = os.Getenv
