package wrapper

import (
	"container/heap"
	"context"
	"math"
	"sync"
)

type priorityKey struct{}
type subpriorityKey struct{}

// WithPriority tags ctx so contended wrapper permit acquisitions compete at
// the given rank: lower values win first, equal values preserve FIFO arrival
// order. Untagged contexts outrank every tagged context so interactive calls
// never queue behind bulk background work.
func WithPriority(ctx context.Context, priority int64) context.Context {
	return context.WithValue(ctx, priorityKey{}, priority)
}

// WithSubpriority adds a secondary tie-breaker beneath [WithPriority]. Lower
// values win when primary priorities are equal (for example, earlier tracks
// within the same download job).
func WithSubpriority(ctx context.Context, subpriority int64) context.Context {
	return context.WithValue(ctx, subpriorityKey{}, subpriority)
}

// PriorityFromContext returns the rank attached by [WithPriority], if any.
func PriorityFromContext(ctx context.Context) (int64, bool) {
	v, ok := ctx.Value(priorityKey{}).(int64)
	return v, ok
}

// SubpriorityFromContext returns the tie-breaker attached by
// [WithSubpriority], if any.
func SubpriorityFromContext(ctx context.Context) (int64, bool) {
	v, ok := ctx.Value(subpriorityKey{}).(int64)
	return v, ok
}

type contextRank struct {
	priority    int64
	subpriority int64
}

func contextPriority(ctx context.Context) contextRank {
	p, ok := PriorityFromContext(ctx)
	if !ok {
		return contextRank{priority: math.MinInt64, subpriority: math.MinInt64}
	}
	sub, _ := SubpriorityFromContext(ctx)
	return contextRank{priority: p, subpriority: sub}
}

// semaphore is a context-aware priority semaphore ordered by primary priority,
// subpriority, and FIFO arrival order.
type semaphore struct {
	mu      sync.Mutex
	limit   int
	inUse   int
	arrival uint64
	waiters waiterHeap
}

type semaphoreWaiter struct {
	ready       chan struct{}
	priority    int64
	subpriority int64
	arrival     uint64
	index       int
}

type waiterHeap []*semaphoreWaiter

func (h waiterHeap) Len() int { return len(h) }

func (h waiterHeap) Less(i, j int) bool {
	if h[i].priority != h[j].priority {
		return h[i].priority < h[j].priority
	}
	if h[i].subpriority != h[j].subpriority {
		return h[i].subpriority < h[j].subpriority
	}
	return h[i].arrival < h[j].arrival
}

func (h waiterHeap) Swap(i, j int) {
	h[i], h[j] = h[j], h[i]
	h[i].index = i
	h[j].index = j
}

func (h *waiterHeap) Push(x any) {
	w := x.(*semaphoreWaiter)
	w.index = len(*h)
	*h = append(*h, w)
}

func (h *waiterHeap) Pop() any {
	old := *h
	n := len(old)
	w := old[n-1]
	old[n-1] = nil
	w.index = -1
	*h = old[:n-1]
	return w
}

func newSemaphore(limit int) *semaphore {
	if limit <= 0 {
		limit = 1
	}
	return &semaphore{limit: limit}
}

func (s *semaphore) acquire(ctx context.Context) (func(), error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	s.mu.Lock()
	if s.inUse < s.limit && s.waiters.Len() == 0 {
		s.inUse++
		s.mu.Unlock()
		return s.releaseFunc(), nil
	}
	rank := contextPriority(ctx)
	w := &semaphoreWaiter{
		ready:       make(chan struct{}),
		priority:    rank.priority,
		subpriority: rank.subpriority,
		arrival:     s.arrival,
	}
	s.arrival++
	heap.Push(&s.waiters, w)
	s.mu.Unlock()

	select {
	case <-w.ready:
		if err := ctx.Err(); err != nil {
			s.mu.Lock()
			s.releaseLocked()
			s.mu.Unlock()
			return nil, err
		}
		return s.releaseFunc(), nil
	case <-ctx.Done():
		s.mu.Lock()
		if w.index >= 0 {
			heap.Remove(&s.waiters, w.index)
			s.mu.Unlock()
			return nil, ctx.Err()
		}
		s.releaseLocked()
		s.mu.Unlock()
		return nil, ctx.Err()
	}
}

func (s *semaphore) releaseFunc() func() {
	var once sync.Once
	return func() {
		once.Do(func() {
			s.mu.Lock()
			defer s.mu.Unlock()
			if s.inUse == 0 {
				panic("wrapper: semaphore release without acquire")
			}
			s.releaseLocked()
		})
	}
}

func (s *semaphore) releaseLocked() {
	s.inUse--
	if s.waiters.Len() == 0 {
		return
	}
	w := heap.Pop(&s.waiters).(*semaphoreWaiter)
	s.inUse++
	close(w.ready)
}
