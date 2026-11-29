package backend

import (
	"sync"
	"testing"
	"time"

	"opendrain/internal/core"
)

func TestNextConcurrencyAIMD(t *testing.T) {
	const min, max = 1, 16
	cases := []struct {
		name       string
		cur        int
		rate, prev float64
		errs       int
		want       int
	}{
		{"hold in dead band", 8, 100, 100, 0, 8},
		{"additive increase on rise", 8, 120, 100, 0, 10},
		{"gentle decrease on fall", 8, 80, 100, 0, 7},
		{"multiplicative decrease on error", 8, 100, 100, 1, 4},
		{"error floor at min", 2, 100, 100, 1, 1},
		{"increase capped at max", 15, 200, 100, 0, 16},
		{"decrease floor at min", 1, 10, 100, 0, 1},
		{"first sample holds", 8, 0, 0, 0, 8},
	}
	for _, c := range cases {
		if got := nextConcurrency(c.cur, min, max, c.rate, c.prev, c.errs); got != c.want {
			t.Errorf("%s: nextConcurrency=%d want %d", c.name, got, c.want)
		}
	}
}

func TestElasticPlanClaimAndSplit(t *testing.T) {
	chunks := core.MakeChunks(8<<20, 4) // 4 x 2MB
	p := newElasticPlan(8<<20, chunks)
	done := func(int) int64 { return 0 }

	seen := map[int]bool{}
	for i := 0; i < 4; i++ {
		idx, _, ok := p.claim(done)
		if !ok {
			t.Fatalf("claim %d failed", i)
		}
		if seen[idx] {
			t.Fatalf("chunk %d claimed twice", idx)
		}
		seen[idx] = true
	}
	if _, _, ok := p.claim(done); ok {
		t.Error("claim should fail once every chunk is claimed")
	}

	// Splitting an unclaimed chunk is impossible when all are claimed.
	if p.splitLargest() {
		t.Error("splitLargest must not split claimed chunks")
	}

	// A fresh plan splits the largest chunk in half.
	p2 := newElasticPlan(8<<20, core.MakeChunks(8<<20, 2))
	if !p2.splitLargest() {
		t.Fatal("splitLargest should split a 4MB chunk")
	}
	snap := p2.snapshot()
	if len(snap) != 3 {
		t.Fatalf("after split want 3 chunks, got %d", len(snap))
	}
	var sum int64
	for _, c := range snap {
		sum += c.Size()
	}
	if sum != 8<<20 {
		t.Errorf("split chunks cover %d, want %d", sum, 8<<20)
	}
}

func TestElasticPlanSplitClaimedRedistributesRemainder(t *testing.T) {
	p := newElasticPlan(8<<20, core.MakeChunks(8<<20, 1)) // one 8MB chunk
	done := func(int) int64 { return 0 }
	idx, _, ok := p.claim(done)
	if !ok {
		t.Fatal("claim failed")
	}
	// The worker wrote 3MB then got preempted.
	if !p.splitClaimed(idx, 3<<20) {
		t.Fatal("splitClaimed should split a partially done chunk")
	}
	snap := p.snapshot()
	if len(snap) != 2 {
		t.Fatalf("want 2 chunks after preemption, got %d", len(snap))
	}
	if snap[0].Size() != 3<<20 {
		t.Errorf("completed prefix size=%d, want %d", snap[0].Size(), 3<<20)
	}
	if snap[1].Start != 3<<20 || snap[1].Size() != 5<<20 {
		t.Errorf("remainder wrong: %+v", snap[1])
	}
	// The remainder must be claimable by another worker.
	if _, _, ok := p.claim(done); !ok {
		t.Error("remainder should be claimable")
	}
}

func TestElasticPlanSplitClaimedRejectsTinyRemainder(t *testing.T) {
	p := newElasticPlan(8<<20, core.MakeChunks(8<<20, 1))
	done := func(int) int64 { return 0 }
	idx, _, _ := p.claim(done)
	// Only 512KB left: below 2*minTileSize, not worth another request.
	if p.splitClaimed(idx, (8<<20)-512<<10) {
		t.Error("tiny remainder must not be split")
	}
}

func TestDynamicSemaphoreTokenSemantics(t *testing.T) {
	s := newDynamicSemaphore(3, 3)
	for i := 0; i < 3; i++ {
		if !s.tryAcquire() {
			t.Fatalf("acquire %d should succeed", i)
		}
	}
	if s.tryAcquire() {
		t.Error("4th acquire must fail when all tokens are held")
	}
	s.release()
	if !s.tryAcquire() {
		t.Error("acquire after release should succeed")
	}
	// grow adds a token, shrink removes an idle one.
	s.grow()    // 1 token
	s.release() // 2 tokens
	s.shrink()  // 1 token
	if !s.tryAcquire() {
		t.Error("one token should remain")
	}
	if s.tryAcquire() {
		t.Error("only one token should remain")
	}
}

func TestThroughputSamplerSmooths(t *testing.T) {
	s := &throughputSampler{}
	now := time.Unix(0, 0)
	r, prev := s.sample(now, 0)
	if r != 0 || prev != 0 {
		t.Fatalf("first sample should be zero, got %v/%v", r, prev)
	}
	r, _ = s.sample(now.Add(time.Second), 1<<20)
	if r <= 0 {
		t.Errorf("rate should be positive, got %v", r)
	}
	// A counter jump (resume) must not be reported as a real rate spike.
	r2, _ := s.sample(now.Add(2*time.Second), 1<<30)
	if r2 <= 0 || r2 > 1<<21 {
		t.Errorf("smoothed rate should stay bounded, got %v", r2)
	}
}

func TestElasticPlanConcurrentClaimIsExclusive(t *testing.T) {
	const workers = 16
	p := newElasticPlan(64<<20, core.MakeChunks(64<<20, 64))
	done := func(int) int64 { return 0 }
	var mu sync.Mutex
	seen := map[int]int{}
	var wg sync.WaitGroup
	for w := 0; w < workers; w++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for {
				idx, _, ok := p.claim(done)
				if !ok {
					return
				}
				mu.Lock()
				seen[idx]++
				mu.Unlock()
			}
		}()
	}
	wg.Wait()
	if len(seen) != 64 {
		t.Errorf("claimed %d chunks, want 64", len(seen))
	}
	for idx, n := range seen {
		if n != 1 {
			t.Errorf("chunk %d claimed %d times", idx, n)
		}
	}
}
