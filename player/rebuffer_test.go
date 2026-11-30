package player

import (
	"bytes"
	"sync/atomic"
	"testing"
	"time"
)

func newTestDownload() *Download {
	d := &Download{cancel: func() {}, users: 1}
	d.cond.L = &d.mu
	return d
}

func finishTestDownload(d *Download) {
	d.mu.Lock()
	d.done = true
	d.cond.Broadcast()
	d.mu.Unlock()
}

func TestRebufferHysteresisWaitsAfterStarvation(t *testing.T) {
	origDur, origMin, origMax, origWait := rebufferDuration, rebufferMinBytes, rebufferMaxBytes, rebufferMaxWait
	rebufferDuration = 2 * time.Second
	rebufferMinBytes = 2000
	rebufferMaxBytes = 8000
	rebufferMaxWait = 2 * time.Second
	defer func() {
		rebufferDuration, rebufferMinBytes, rebufferMaxBytes, rebufferMaxWait = origDur, origMin, origMax, origWait
	}()

	var nanos atomic.Int64
	nanos.Store(time.Unix(10, 0).UnixNano())
	now := func() time.Time { return time.Unix(0, nanos.Load()) }

	d := newTestDownload()
	f := &downloadFile{dl: d, rebufferBPS: 1000, now: now}

	buf := make([]byte, 100)
	done := make(chan error, 1)
	go func() {
		_, err := f.ReadAt(buf, 0)
		done <- err
	}()

	// Let ReadAt block, then advance clock past StarvedAfter before delivering
	// the requested 100 bytes.
	time.Sleep(15 * time.Millisecond)
	nanos.Add(int64(StarvedAfter + time.Millisecond))
	head := bytes.Repeat([]byte{0xab}, 100)
	d.write(head)

	// Only 100 bytes arrived; rebuffer watermark (2000 ahead) should keep ReadAt waiting.
	select {
	case err := <-done:
		t.Fatalf("ReadAt returned early after starvation (err=%v)", err)
	case <-time.After(30 * time.Millisecond):
	}

	// Deliver half the watermark: still waiting.
	d.write(make([]byte, 1000))
	select {
	case err := <-done:
		t.Fatalf("ReadAt returned before watermark reached (err=%v)", err)
	case <-time.After(30 * time.Millisecond):
	}

	// Deliver the rest of the watermark: ReadAt must now return promptly.
	d.write(make([]byte, 1000))
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("ReadAt error: %v", err)
		}
	case <-time.After(time.Second):
		t.Fatal("ReadAt stayed blocked after watermark arrived")
	}
	if !bytes.Equal(buf, head) {
		t.Fatal("ReadAt data mismatch")
	}
}

func TestRebufferHysteresisSkipsWhenFast(t *testing.T) {
	origMin, origWait := rebufferMinBytes, rebufferMaxWait
	rebufferMinBytes = 2000
	rebufferMaxWait = 2 * time.Second
	defer func() { rebufferMinBytes, rebufferMaxWait = origMin, origWait }()

	now := func() time.Time { return time.Unix(10, 0) }
	d := newTestDownload()
	f := &downloadFile{dl: d, rebufferBPS: 1000, now: now}

	buf := make([]byte, 100)
	done := make(chan error, 1)
	go func() {
		_, err := f.ReadAt(buf, 0)
		done <- err
	}()

	time.Sleep(10 * time.Millisecond)
	d.write(bytes.Repeat([]byte{0xcd}, 100))

	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("ReadAt error: %v", err)
		}
	case <-time.After(time.Second):
		t.Fatal("fast ReadAt unexpectedly waited for rebuffer watermark")
	}
}

func TestRebufferHysteresisReleasesOnEOFAndMaxWait(t *testing.T) {
	origDur, origMin, origWait := rebufferDuration, rebufferMinBytes, rebufferMaxWait
	rebufferDuration = 2 * time.Second
	rebufferMinBytes = 4000
	rebufferMaxWait = 50 * time.Millisecond
	defer func() { rebufferDuration, rebufferMinBytes, rebufferMaxWait = origDur, origMin, origWait }()

	// Case 1: EOF releases immediately even if total bytes < watermark.
	var nanos atomic.Int64
	nanos.Store(time.Unix(10, 0).UnixNano())
	now := func() time.Time { return time.Unix(0, nanos.Load()) }

	d1 := newTestDownload()
	f1 := &downloadFile{dl: d1, rebufferBPS: 2000, now: now}
	rebufferMaxWait = 5 * time.Second
	done1 := make(chan error, 1)
	go func() {
		_, err := f1.ReadAt(make([]byte, 100), 0)
		done1 <- err
	}()
	time.Sleep(10 * time.Millisecond)
	nanos.Add(int64(StarvedAfter + time.Millisecond))
	d1.write(make([]byte, 100))
	finishTestDownload(d1)
	select {
	case err := <-done1:
		if err != nil {
			t.Fatalf("EOF ReadAt error: %v", err)
		}
	case <-time.After(time.Second):
		t.Fatal("ReadAt did not release promptly on EOF")
	}

	// Case 2: stalled upstream releases once rebufferMaxWait elapses.
	rebufferMaxWait = 40 * time.Millisecond
	d2 := newTestDownload()
	f2 := &downloadFile{dl: d2, rebufferBPS: 2000, now: now}
	done2 := make(chan error, 1)
	go func() {
		_, err := f2.ReadAt(make([]byte, 100), 0)
		done2 <- err
	}()
	time.Sleep(10 * time.Millisecond)
	nanos.Add(int64(StarvedAfter + time.Millisecond))
	d2.write(make([]byte, 100))
	select {
	case err := <-done2:
		if err != nil {
			t.Fatalf("timeout ReadAt error: %v", err)
		}
	case <-time.After(time.Second):
		t.Fatal("ReadAt did not release after rebufferMaxWait")
	}
}

func TestRebufferAheadBoundsAndObservedRate(t *testing.T) {
	f := &downloadFile{rebufferBPS: 0}
	if got := f.rebufferAhead(1000); got != 0 {
		t.Fatalf("disabled rebufferAhead = %d, want 0", got)
	}

	// Low bitrate clamps to rebufferMinBytes.
	f.rebufferBPS = 8000 // 64 kbps HE-AAC -> 32 KB < 128 KiB
	if got := f.rebufferAhead(1000); got != rebufferMinBytes {
		t.Fatalf("low bps rebufferAhead = %d, want %d", got, rebufferMinBytes)
	}

	// 96/24 ALAC (~400 KB/s) -> 4s = ~1.6 MB.
	f.rebufferBPS = 400 << 10
	want := int64(float64(400<<10) * rebufferDuration.Seconds())
	if got := f.rebufferAhead(1000); got != want {
		t.Fatalf("hires rebufferAhead = %d, want %d", got, want)
	}

	// Observed rate overrides fallback and clamps at rebufferMaxBytes.
	f.observedBPS = func(int64) int64 { return 2 << 20 }
	if got := f.rebufferAhead(1000); got != rebufferMaxBytes {
		t.Fatalf("clamped rebufferAhead = %d, want %d", got, rebufferMaxBytes)
	}
}
