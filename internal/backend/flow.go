package backend

import (
	"sync"
	"sync/atomic"
	"time"

	"opendrain/internal/core"
)

// Elastic Flow scheduling primitives.
//
// The old scheduler fixed the chunk list at plan time. A 3GB file became 192
// x 16MB chunks, so one jittery connection could hold a 16MB tail while every
// other worker sat idle. Elastic Flow keeps large chunks for the bulk phase
// (few requests, low overhead) and splits them only when the download enters
// its tail, where parallelism actually matters.
//
// Two mechanisms:
//
//  1. Tail splitting — when the number of remaining chunks drops to
//     tailSplitFactor x workers, the largest unclaimed chunk is halved. The
//     tail therefore drains in parallel without paying extra requests during
//     the bulk phase.
//
//  2. AIMD concurrency — the number of in-flight chunks is a control loop, not
//     a constant. Additive increase when aggregate throughput improves,
//     multiplicative decrease on error (the same shape as TCP congestion
//     control, applied to download parallelism).

const (
	// tailSplitFactor is how many chunks per worker may remain before the
	// scheduler starts splitting. 2 keeps at most two chunks per worker in
	// flight, so the tail is always drainable in parallel.
	tailSplitFactor = 2
	// minTileSize is the smallest chunk tail splitting will create. Below this
	// the request overhead costs more than the parallelism gain.
	minTileSize = 1 << 20
	// concurrencyStep is the additive increase applied when throughput rises.
	concurrencyStep = 2
	// rateRise / rateFall are the throughput thresholds that trigger a
	// concurrency change. The dead band between them prevents oscillation.
	rateRise = 1.05
	rateFall = 0.85
)

// Tunables are variables so tests can shorten the control loop. Production
// values are set here.
var (
	// controlInterval is how often the AIMD controller and the preemption
	// floor are recomputed. It is independent of the progress save interval:
	// control must not wait 2s on a large file.
	controlInterval = 500 * time.Millisecond
	// preemptWindow is how often a running chunk samples its own throughput.
	// Deliberately much shorter than the 10s stall window: a connection that
	// is alive but slow must be noticed in seconds, not tens of seconds.
	preemptWindow = 2 * time.Second
	// fairShareFraction is the divisor applied to the fastest observed chunk
	// rate to get the preemption threshold. A chunk below fastest/N is a drag.
	fairShareFraction = 2
)

// elasticPlan is the mutable, concurrency-safe chunk list plus claim state.
// Workers claim chunks atomically, so no feeder goroutine is needed and a
// split chunk is picked up by whichever worker is free next.
type elasticPlan struct {
	mu      sync.Mutex
	chunks  []core.Chunk
	claimed []bool
	total   int64
}

func newElasticPlan(total int64, chunks []core.Chunk) *elasticPlan {
	return &elasticPlan{
		chunks:  chunks,
		claimed: make([]bool, len(chunks)),
		total:   total,
	}
}

// claim returns the next incomplete, unclaimed chunk. ok is false when the
// download is finished.
func (p *elasticPlan) claim(done func(int) int64) (int, core.Chunk, bool) {
	p.mu.Lock()
	defer p.mu.Unlock()
	for i := range p.chunks {
		if p.claimed[i] {
			continue
		}
		ch := p.chunks[i]
		if ch.Size() >= 0 && done(i) >= ch.Size() {
			p.claimed[i] = true
			continue
		}
		p.claimed[i] = true
		return i, ch, true
	}
	return 0, core.Chunk{}, false
}

// remaining counts chunks that are neither complete nor claimed.
func (p *elasticPlan) remaining(done func(int) int64) int {
	p.mu.Lock()
	defer p.mu.Unlock()
	n := 0
	for i := range p.chunks {
		if p.claimed[i] {
			continue
		}
		ch := p.chunks[i]
		if ch.Size() >= 0 && done(i) >= ch.Size() {
			continue
		}
		n++
	}
	return n
}

// splitLargest halves the largest unclaimed chunk. It reports whether a split
// happened. Splitting is append-only, so chunk indices stay stable and the
// progress array keeps matching.
func (p *elasticPlan) splitLargest() bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	best, bestSize := -1, int64(0)
	for i := range p.chunks {
		if p.claimed[i] {
			continue
		}
		if sz := p.chunks[i].Size(); sz > bestSize {
			best, bestSize = i, sz
		}
	}
	if best < 0 || bestSize < 2*minTileSize {
		return false
	}
	ch := p.chunks[best]
	mid := ch.Start + bestSize/2
	p.chunks[best].End = mid - 1
	p.chunks = append(p.chunks, core.Chunk{Start: mid, End: ch.End})
	p.claimed = append(p.claimed, false)
	return true
}

// splitClaimed shrinks a chunk that a worker is currently downloading to the
// bytes it already wrote, and re-queues the remainder as a fresh unclaimed
// chunk. The caller (the worker that owned idx) must stop writing to it.
//
// This is what makes a slow-but-alive connection harmless: its remaining range
// is handed to faster workers instead of holding the tail.
func (p *elasticPlan) splitClaimed(idx int, done int64) bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	if idx < 0 || idx >= len(p.chunks) {
		return false
	}
	ch := p.chunks[idx]
	if ch.Size() < 0 || done <= 0 || done >= ch.Size() {
		return false
	}
	if ch.Size()-done < 2*minTileSize {
		return false // not worth another request
	}
	p.chunks[idx].End = ch.Start + done - 1
	p.chunks = append(p.chunks, core.Chunk{Start: ch.Start + done, End: ch.End})
	p.claimed = append(p.claimed, false)
	p.claimed[idx] = true // the original is complete from the scheduler's view
	return true
}

// snapshot copies the chunk list for persistence.
func (p *elasticPlan) snapshot() []core.Chunk {
	p.mu.Lock()
	defer p.mu.Unlock()
	out := make([]core.Chunk, len(p.chunks))
	copy(out, p.chunks)
	return out
}

// rateFloor tracks the fastest per-chunk throughput observed and derives the
// preemption threshold from it. Comparing a chunk against its fastest peer is
// robust in a way that aggregate throughput is not: when only one slow chunk
// remains, the aggregate rate *is* that chunk's rate, so any floor derived
// from the aggregate collapses to nothing.
type rateFloor struct {
	peak atomic.Int64 // highest per-chunk rate seen, bytes/sec
	min  atomic.Int64 // current preemption threshold, bytes/sec
}

// observe records one chunk's measured rate, keeping the maximum.
func (r *rateFloor) observe(rate int64) {
	if rate <= 0 {
		return
	}
	for {
		p := r.peak.Load()
		if rate <= p || r.peak.CompareAndSwap(p, rate) {
			return
		}
	}
}

func (r *rateFloor) setFloor(v int64) { r.min.Store(v) }
func (r *rateFloor) get() int64       { return r.min.Load() }

// slowChunkError tells the scheduler that a worker gave up on a chunk because
// its throughput fell below the acceptable share. The chunk is split and
// redistributed rather than retried in place.
type slowChunkError struct {
	idx  int
	done int64
}

func (e *slowChunkError) Error() string {
	return "chunk too slow; splitting and re-queuing the remainder"
}

// nextConcurrency is the AIMD control step. It is pure so the policy can be
// tested without a network.
//
//   - errs > 0            → multiplicative decrease (halve)
//   - rate > prev * rise  → additive increase
//   - rate < prev * fall  → gentle decrease
//   - otherwise           → hold (dead band)
func nextConcurrency(cur, min, max int, rate, prevRate float64, errs int) int {
	if max < min {
		max = min
	}
	if cur < min {
		cur = min
	}
	if cur > max {
		cur = max
	}
	if errs > 0 {
		next := cur / 2
		if next < min {
			next = min
		}
		return next
	}
	if prevRate <= 0 {
		return cur
	}
	switch {
	case rate > prevRate*rateRise:
		next := cur + concurrencyStep
		if next > max {
			next = max
		}
		return next
	case rate < prevRate*rateFall:
		next := cur - 1
		if next < min {
			next = min
		}
		return next
	}
	return cur
}

// throughputSampler turns periodic byte counts into a smoothed rate. It keeps
// the previous sample so the controller can compare against it.
type throughputSampler struct {
	lastTime time.Time
	lastDone int64
	prevRate float64
	rate     float64
	// peak is the highest smoothed aggregate rate seen. The preemption floor
	// is derived from it rather than the instantaneous rate: when only one
	// slow chunk is left, the instantaneous aggregate *is* that chunk's rate,
	// and dividing by the worker count would make the floor unreachable.
	peak float64
}

// maxRateJump is how much faster than the current estimate a single sample may
// be before it is treated as a discontinuity (a resume, or the counter
// catching up after a stall) rather than real throughput.
const maxRateJump = 8

func (s *throughputSampler) sample(now time.Time, done int64) (rate, prev float64) {
	if s.lastTime.IsZero() {
		s.lastTime, s.lastDone = now, done
		return 0, 0
	}
	dt := now.Sub(s.lastTime).Seconds()
	if dt <= 0 {
		return s.rate, s.prevRate
	}
	instance := float64(done-s.lastDone) / dt
	if instance < 0 {
		instance = 0
	}
	// A resume re-baselines the counter with bytes that were already on disk.
	// Taking that as throughput would inflate the concurrency target and the
	// preemption floor, so keep the old estimate and restart the window.
	if s.rate > 0 && instance > s.rate*maxRateJump {
		s.lastTime, s.lastDone = now, done
		return s.rate, s.prevRate
	}
	s.prevRate = s.rate
	if s.rate <= 0 {
		s.rate = instance
	} else {
		s.rate = 0.7*s.rate + 0.3*instance // smooth out per-second noise
	}
	if s.rate > s.peak {
		s.peak = s.rate
	}
	s.lastTime, s.lastDone = now, done
	return s.rate, s.prevRate
}

// dynamicSemaphore bounds in-flight chunks with a capacity the controller can
// change at runtime. A buffered channel is enough: growing sends a token,
// shrinking receives one.
// dynamicSemaphore is a token semaphore whose limit the controller can move
// at runtime. Tokens are *held* by workers: acquire receives, release sends.
// (Using a pre-filled channel with send-to-acquire inverts the meaning and
// deadlocks as soon as the buffer is full.)
type dynamicSemaphore struct {
	ch chan struct{}
}

// newDynamicSemaphore creates a semaphore with room for `capacity` tokens and
// `initial` of them available.
func newDynamicSemaphore(capacity, initial int) *dynamicSemaphore {
	if capacity < 1 {
		capacity = 1
	}
	if initial < 0 {
		initial = 0
	}
	if initial > capacity {
		initial = capacity
	}
	s := &dynamicSemaphore{ch: make(chan struct{}, capacity)}
	for i := 0; i < initial; i++ {
		s.ch <- struct{}{}
	}
	return s
}

// tryAcquire is non-blocking. Workers must never park on the semaphore: the
// controller may lower the limit while work is still in flight, and a parked
// worker would never observe that the download has drained.
func (s *dynamicSemaphore) tryAcquire() bool {
	select {
	case <-s.ch:
		return true
	default:
		return false
	}
}

func (s *dynamicSemaphore) release() {
	select {
	case s.ch <- struct{}{}:
	default:
	}
}

func (s *dynamicSemaphore) grow() {
	select {
	case s.ch <- struct{}{}:
	default:
	}
}

func (s *dynamicSemaphore) shrink() {
	select {
	case <-s.ch:
	default:
	}
}

// bufferPool recycles copy buffers. Without it every chunk allocates 512KB,
// which at ~200 chunks per GB is pure GC pressure.
var bufferPool = sync.Pool{
	New: func() any {
		b := make([]byte, copyBufferSize)
		return &b
	},
}

func getBuffer() []byte  { return (*bufferPool.Get().(*[]byte))[:copyBufferSize] }
func putBuffer(b []byte) { bufferPool.Put(&b) }
