package player

import (
	"context"
	"errors"
	"io"
	"math"
	"net/http"
	"net/http/httptest"
	"os"
	"sync/atomic"
	"testing"
	"time"

	ammp4 "github.com/AMDL-Web/amcore-go/mp4"
)

func TestNormalizeGain(t *testing.T) {
	for _, c := range []struct {
		gain, peak, want float64
	}{
		{0, 0, 1},
		{-6.6, 1, math.Pow(10, -6.6/20)},
		// Quiet, it is lifted, but not past its peak.
		{3, 0.8, 1.25},
		{1, 0.5, math.Pow(10, 1.0/20)},
		{-4, 0, math.Pow(10, -4.0/20)},
		// A true peak past full scale neither lifts it nor turns it down more.
		{0.5, 1.29, 1},
		{-11.25, 1.29, math.Pow(10, -11.25/20)},
	} {
		if g := NormalizeGain(c.gain, c.peak); math.Abs(g-c.want) > 1e-9 {
			t.Errorf("%+v: %v, want %v", c, g, c.want)
		}
	}
}

func TestSoundCheckGain(t *testing.T) {
	if g := SoundCheckGain(&ammp4.Loudness{LKFS: -10, Peak: 0.8}, false); g != 1 {
		t.Fatalf("disabled gain = %v, want 1", g)
	}
	if g := SoundCheckGain(&ammp4.Loudness{LKFS: -10, Peak: 0.8}, true); math.Abs(g-math.Pow(10, -6.0/20)) > 1e-6 {
		t.Fatalf("loud track gain = %v", g)
	}
	// -22 LKFS (+6 dB = 1.995x) clamped by peak 0.9 -> 1/0.9 (~1.111).
	if g := SoundCheckGain(&ammp4.Loudness{LKFS: -22, Peak: 0.9}, true); math.Abs(g-1.0/0.9) > 1e-6 {
		t.Fatalf("peak-limited gain = %v, want %v", g, 1.0/0.9)
	}
}

// An engine plays, pauses, seeks and reports a track's natural end once, with
// the track's own position and duration.
func TestEnginePlaybackLifecycleAndNaturalEnd(t *testing.T) {
	b, err := os.ReadFile("testdata/seek-aac-frag.m4a")
	if err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { w.Write(b) }))
	defer srv.Close()

	ended := make(chan EndedEvent, 2)
	e := NewEngine(func(ev EndedEvent) { ended <- ev })
	defer e.Close()
	e.Configure(true, false)
	e.SetVolume(0)

	h, err := e.OpenStream(context.Background(), "k1", "t1", srv.URL+"/t1.m4a", nil, 3*time.Second, nil, Format{Codec: "aac"})
	if err != nil {
		t.Fatal(err)
	}
	if h.Format.SampleRate != 44100 {
		t.Fatalf("sample rate %d, want 44100", h.Format.SampleRate)
	}
	act, err := e.Activate(h, 2800*time.Millisecond, 1)
	if err != nil {
		t.Fatal(err)
	}
	if act.Position < 2800*time.Millisecond || act.Duration <= 2800*time.Millisecond {
		t.Fatalf("activated at %v of %v", act.Position, act.Duration)
	}
	pause := e.Pause()
	if !pause.WasPlaying || pause.TrackID != "t1" {
		t.Fatalf("pause %+v", pause)
	}
	if st := e.State(); st.Playing || st.Ended {
		t.Fatalf("state after pause %+v", st)
	}
	if _, err := e.Resume(); err != nil {
		t.Fatal(err)
	}
	seek, err := e.Seek(2900 * time.Millisecond)
	if err != nil {
		t.Fatal(err)
	}
	if seek.Position < 2900*time.Millisecond {
		t.Fatalf("seek to %v", seek.Position)
	}

	select {
	case ev := <-ended:
		if ev.TrackID != "t1" || ev.Position <= 0 || ev.Duration <= 0 {
			t.Fatalf("ended %+v", ev)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("no natural end")
	}
	st := e.State()
	if !st.Ended || st.Playing || st.TrackID != "t1" {
		t.Fatalf("state after end %+v", st)
	}
}

// A stale generation never replaces the newer track it raced.
func TestEngineRejectsStaleGeneration(t *testing.T) {
	b, err := os.ReadFile("testdata/seek-aac-frag.m4a")
	if err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { w.Write(b) }))
	defer srv.Close()
	e := NewEngine(nil)
	defer e.Close()
	e.SetVolume(0)
	if !e.BeginGeneration(2) {
		t.Fatal("newest generation rejected")
	}
	if e.BeginGeneration(1) {
		t.Fatal("stale generation accepted")
	}
	h, err := e.OpenStream(context.Background(), "old", "old", srv.URL, nil, 0, nil, Format{})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := e.Activate(h, 0, 1); !errors.Is(err, context.Canceled) {
		t.Fatalf("stale activation: %v", err)
	}
}

// blockingStream blocks in Read until release, for the starvation watcher.
type blockingStream struct {
	release chan struct{}
}

func (b blockingStream) SampleRate() int         { return 44100 }
func (b blockingStream) Channels() int           { return 2 }
func (b blockingStream) Len() int64              { return 44100 }
func (b blockingStream) SetPosition(int64) error { return nil }
func (b blockingStream) Read(p []float32) (int, error) {
	<-b.release
	return 0, io.EOF
}
func (b blockingStream) Close() error                   { return nil }
func (b blockingStream) Source() (*Download, *Spectrum) { return nil, nil }

// A stream read that waits for bytes says it is starved after StarvedAfter,
// and says so no more when it returns.
func TestWatchedStarvation(t *testing.T) {
	release := make(chan struct{})
	var nanos atomic.Int64
	nanos.Store(time.Unix(1, 0).UnixNano())
	now := func() time.Time { return time.Unix(0, nanos.Load()) }
	ended := make(chan struct{}, 1)
	w := Watch(blockingStream{release: release}, now, func() { ended <- struct{}{} })
	buf := make([]float32, 2)
	done := make(chan struct{})
	go func() {
		_, _ = w.Read(buf)
		close(done)
	}()
	for !w.Starved() {
		nanos.Add(int64(StarvedAfter))
		select {
		case <-time.After(10 * time.Millisecond):
			t.Fatal("read didn't start")
		default:
		}
	}
	close(release)
	<-done
	select {
	case <-ended:
	default:
		t.Fatal("end of starvation not reported")
	}
	if w.Starved() {
		t.Fatal("still starved after the read")
	}
}
