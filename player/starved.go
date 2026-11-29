package player

import (
	"sync/atomic"
	"time"
)

// StarvedAfter is how long the playing stream may wait for its download before
// the engine says it's buffering: decoding takes milliseconds, and it's asked
// for more only as there's room for it, so a call this long waits on bytes
// that haven't come in, after a seek past them, or from a network slower than
// the song.
const StarvedAfter = 250 * time.Millisecond

// Watched is the stream that plays, timing what it's asked.
type Watched struct {
	Stream
	now func() time.Time
	// ended hears that a call that took StarvedAfter or longer returned, for
	// what said it's buffering to say so no more.
	ended func()
	since atomic.Int64 // when the call on its way began, in Unix nanoseconds, or 0
}

// Watch returns stream watched for buffering. now nil is time.Now.
func Watch(stream Stream, now func() time.Time, ended func()) *Watched {
	if now == nil {
		now = time.Now
	}
	return &Watched{Stream: stream, now: now, ended: ended}
}

func (w *Watched) Read(dst []float32) (int, error) {
	defer w.begin()()
	return w.Stream.Read(dst)
}

func (w *Watched) SetPosition(frame int64) error {
	defer w.begin()()
	return w.Stream.SetPosition(frame)
}

func (w *Watched) begin() func() {
	start := w.now()
	w.since.Store(start.UnixNano())
	return func() {
		w.since.Store(0)
		if w.ended != nil && w.now().Sub(start) >= StarvedAfter {
			w.ended()
		}
	}
}

// Starved reports whether the call on its way has waited StarvedAfter.
func (w *Watched) Starved() bool {
	since := w.since.Load()
	return since != 0 && w.now().UnixNano()-since >= int64(StarvedAfter)
}
