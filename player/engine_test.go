package player

import (
	"context"
	"errors"
	"math"
	"net/http"
	"net/http/httptest"
	"os"
	"sync/atomic"
	"testing"
	"time"

	ammp4 "github.com/AMDL-Web/amcore-go/mp4"
	"github.com/AMDL-Web/amcore-go/player/audio"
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
	e := NewEngine(Events{Ended: func(ev EndedEvent) { ended <- ev }})
	defer e.Close()
	e.Configure(true, false)
	e.SetVolume(0)

	h, err := e.OpenTrack(context.Background(), TrackRequest{Key: "k1", TrackID: "t1", URL: srv.URL + "/t1.m4a", ExpectedDuration: 3 * time.Second, Format: Format{Codec: "aac"}})
	if err != nil {
		t.Fatal(err)
	}
	if h.Format.SampleRate != 44100 {
		t.Fatalf("sample rate %d, want 44100", h.Format.SampleRate)
	}
	act, err := e.Activate(h, ActivationRequest{Position: 2800 * time.Millisecond, Generation: 1})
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
	e := NewEngine(Events{})
	defer e.Close()
	e.SetVolume(0)
	if !e.BeginGeneration(2) {
		t.Fatal("newest generation rejected")
	}
	if e.BeginGeneration(1) {
		t.Fatal("stale generation accepted")
	}
	h, err := e.OpenTrack(context.Background(), TrackRequest{Key: "old", TrackID: "old", URL: srv.URL})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := e.Activate(h, ActivationRequest{Generation: 1}); !errors.Is(err, context.Canceled) {
		t.Fatalf("stale activation: %v", err)
	}
}

// blockingStream blocks in its first Read until release, and in its second
// until next, for the starvation watcher; reads after those decode silence.
type blockingStream struct {
	release chan struct{}
	next    chan struct{}
	reads   atomic.Int64
}

func (b *blockingStream) SampleRate() int         { return 44100 }
func (b *blockingStream) Channels() int           { return 2 }
func (b *blockingStream) Len() int64              { return 44100 * 600 }
func (b *blockingStream) SetPosition(int64) error { return nil }
func (b *blockingStream) Read(p []float32) (int, error) {
	switch b.reads.Add(1) {
	case 1:
		<-b.release
	case 2:
		if b.next != nil {
			<-b.next
		}
	}
	return len(p), nil
}
func (b *blockingStream) Close() error                   { return nil }
func (b *blockingStream) Source() (*Download, *Spectrum) { return nil, nil }

// A stream read that waits for bytes says it is starved after StarvedAfter,
// and says so no more when it returns.
func TestWatchedStarvation(t *testing.T) {
	release := make(chan struct{})
	var nanos atomic.Int64
	nanos.Store(time.Unix(1, 0).UnixNano())
	now := func() time.Time { return time.Unix(0, nanos.Load()) }
	ended := make(chan struct{}, 1)
	w := Watch(&blockingStream{release: release}, now, func() { ended <- struct{}{} })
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

func m4aServer(t *testing.T) (*httptest.Server, *[]byte, *int32) {
	t.Helper()
	b, err := os.ReadFile("testdata/seek-aac-frag.m4a")
	if err != nil {
		t.Fatal(err)
	}
	var requests int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		atomic.AddInt32(&requests, 1)
		_, _ = w.Write(b)
	}))
	t.Cleanup(srv.Close)
	return srv, &b, &requests
}

func waitFor(t *testing.T, what string, timeout time.Duration, ok func() bool) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if ok() {
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for %s", what)
}

// A song the cache kept opens without its URL or another download, so that it
// starts at once and plays offline.
func TestEngineOpensKeptSongWithoutURL(t *testing.T) {
	srv, bytesPtr, requests := m4aServer(t)
	b := *bytesPtr
	cache := NewCache(t.TempDir(), 32<<20)
	e := NewEngine(Events{}, WithCache(cache))
	defer e.Close()
	e.SetVolume(0)

	h, err := e.OpenTrack(context.Background(), TrackRequest{
		Key: "first", TrackID: "song", CacheID: "song", Quality: "high", URL: srv.URL + "/song.m4a",
		Info: &StreamInfo{Type: "m4a", Quality: "high", Size: int64(len(b)), Gain: -3},
	})
	if err != nil {
		t.Fatal(err)
	}
	waitFor(t, "the download to be kept", 2*time.Second, func() bool {
		return h.Download.Progress() == 1 && cache.Has("song", "high")
	})
	h.Close()

	probe, err := e.OpenTrack(context.Background(), TrackRequest{
		Key: "probe", TrackID: "song", CacheID: "song", Quality: "high",
	})
	if err != nil {
		t.Fatal(err)
	}
	defer probe.Close()
	if got := atomic.LoadInt32(requests); got != 1 {
		t.Fatalf("downloaded %d times, want once", got)
	}
	if probe.Info == nil || probe.Info.Gain != -3 || probe.Format.SampleRate != 44100 {
		t.Fatalf("kept stream info %+v, format %+v", probe.Info, probe.Format)
	}

	miss, err := e.OpenTrack(context.Background(), TrackRequest{TrackID: "other", Quality: "high"})
	if !errors.Is(err, ErrCacheMiss) || miss != nil {
		t.Fatalf("cache-only miss: handle %v, error %v", miss, err)
	}
}

// A prefetch is claimed by key, a failed one doesn't occupy the slot, and a
// newer prefetch cancels the one it replaces.
func TestEnginePrefetchSlot(t *testing.T) {
	e := NewEngine(Events{})
	defer e.Close()

	fail := errors.New("not now")
	done := e.Prefetch(context.Background(), "bad", func(context.Context) (*TrackHandle, error) { return nil, fail })
	if err := <-done; !errors.Is(err, fail) {
		t.Fatalf("prefetch error %v", err)
	}
	if key := e.AheadKey(); key != "" {
		t.Fatalf("failed prefetch still ahead as %q", key)
	}

	started := make(chan context.Context, 1)
	e.Prefetch(context.Background(), "old", func(ctx context.Context) (*TrackHandle, error) {
		started <- ctx
		<-ctx.Done()
		return nil, ctx.Err()
	})
	oldCtx := <-started
	h := &TrackHandle{TrackID: "new", done: make(chan struct{})}
	done = e.Prefetch(context.Background(), "new", func(context.Context) (*TrackHandle, error) { return h, nil })
	select {
	case <-oldCtx.Done():
	case <-time.After(time.Second):
		t.Fatal("the newer prefetch didn't cancel the old one")
	}
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	if got := e.ClaimAhead(context.Background(), "new"); got != h {
		t.Fatalf("claimed %v, want the new track", got)
	}
	if key := e.AheadKey(); key != "" {
		t.Fatalf("claimed track still ahead as %q", key)
	}
}

// Prefetch must keep its download context alive after prepare returns so that
// a progressive stream finishes downloading instead of cutting off after the
// first MP4 fragment. Closing the claimed handle releases the context.
func TestEnginePrefetchKeepsDownloadAliveAfterPrepare(t *testing.T) {
	b, err := os.ReadFile("testdata/seek-aac-frag.m4a")
	if err != nil {
		t.Fatal(err)
	}
	split := min(len(b)/4, 16<<10)
	if split < 2048 {
		split = len(b) / 2
	}
	releaseRest := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "audio/mp4")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write(b[:split])
		if fl, ok := w.(http.Flusher); ok {
			fl.Flush()
		}
		select {
		case <-releaseRest:
		case <-r.Context().Done():
			return
		}
		_, _ = w.Write(b[split:])
	}))
	defer srv.Close()

	cache := NewCache(t.TempDir(), 32<<20)
	e := NewEngine(Events{}, WithCache(cache))
	defer e.Close()
	e.SetVolume(0)

	var prefetchedCtx context.Context
	done := e.Prefetch(context.Background(), "slow", func(ctx context.Context) (*TrackHandle, error) {
		prefetchedCtx = ctx
		return e.OpenTrack(ctx, TrackRequest{
			Key: "slow", TrackID: "song", CacheID: "song", Quality: "high",
			URL:  srv.URL + "/song.m4a",
			Info: &StreamInfo{Type: "m4a", Quality: "high"},
		})
	})
	if err := <-done; err != nil {
		t.Fatalf("prefetch failed: %v", err)
	}
	if prefetchedCtx.Err() != nil {
		t.Fatalf("prefetch context was canceled as soon as prepare returned: %v", prefetchedCtx.Err())
	}

	// Only release the rest of the stream after Prefetch's goroutine has exited.
	close(releaseRest)

	h := e.ClaimAhead(context.Background(), "slow")
	if h == nil {
		t.Fatal("ClaimAhead returned nil")
	}
	waitFor(t, "prefetched download to finish completely", 2*time.Second, func() bool {
		return h.Download.Progress() == 1 && cache.Has("song", "high")
	})
	if !cache.Has("song", "high") {
		t.Fatal("prefetched song was not kept in cache after finishing download")
	}
	h.Close()
	if prefetchedCtx.Err() == nil {
		t.Fatal("closing the claimed TrackHandle did not release its prefetch context")
	}
}

// Where a pause can't be heard at once, playback fades out before the output
// pauses; playing again fades it back in.
func TestEnginePauseFadesOutAndResumeFadesIn(t *testing.T) {
	srv, _, _ := m4aServer(t)
	wasPauseAtOnce := pauseAtOnce
	pauseAtOnce = func(*audio.Player) bool { return false }
	defer func() { pauseAtOnce = wasPauseAtOnce }()
	defer audio.SetVolume(audio.Volume())
	audio.SetVolume(0)

	e := NewEngine(Events{}, WithFades())
	defer e.Close()
	e.SetVolume(0.8)
	h, err := e.OpenTrack(context.Background(), TrackRequest{TrackID: "song", URL: srv.URL})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := e.Activate(h, ActivationRequest{}); err != nil {
		t.Fatal(err)
	}
	e.Pause()
	if !h.Player.Playing() {
		t.Fatal("paused before the fadeout")
	}
	waitFor(t, "the pause after the fadeout", time.Second, func() bool { return !h.Player.Playing() })
	if !e.fade.Silent() {
		t.Fatal("not silent after the fadeout")
	}
	if _, err := e.Resume(); err != nil {
		t.Fatal(err)
	}
	if !h.Player.Playing() {
		t.Fatal("didn't play again")
	}
	if want := 0.8 * 0.8; math.Abs(h.Player.Volume()-want) > 1e-9 {
		t.Fatalf("resumed player volume = %v, want target gain %v (fade runs in audio sample time)", h.Player.Volume(), want)
	}
}

// Resuming after an at-once pause attaches target gain immediately so the
// fade-in runs in audio sample time instead of racing device reopen/prefill.
func TestEngineResumeAtOnceUsesSampleFadeIn(t *testing.T) {
	srv, _, _ := m4aServer(t)
	wasPauseAtOnce := pauseAtOnce
	pauseAtOnce = func(out *audio.Player) bool { out.Pause(); return true }
	defer func() { pauseAtOnce = wasPauseAtOnce }()
	defer audio.SetVolume(audio.Volume())
	audio.SetVolume(0)

	e := NewEngine(Events{}, WithFades())
	defer e.Close()
	e.SetVolume(0.8)
	h, err := e.OpenTrack(context.Background(), TrackRequest{TrackID: "song", URL: srv.URL})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := e.Activate(h, ActivationRequest{}); err != nil {
		t.Fatal(err)
	}
	e.Pause()
	if !e.fade.Silent() {
		t.Fatal("not silent after PauseAtOnce")
	}
	if _, err := e.Resume(); err != nil {
		t.Fatal(err)
	}
	if !h.Player.Playing() {
		t.Fatal("didn't play again")
	}
	if want := 0.8 * 0.8; math.Abs(h.Player.Volume()-want) > 1e-9 {
		t.Fatalf("resumed player volume = %v, want target gain %v", h.Player.Volume(), want)
	}
}

// A seek while playing lands through the engine's pause-and-play jump, while
// the state already reports where it goes; paused, it lands at once.
func TestEngineSeekFadesOnlyWhilePlaying(t *testing.T) {
	srv, _, _ := m4aServer(t)
	wasPauseAtOnce := pauseAtOnce
	pauseAtOnce = func(out *audio.Player) bool { out.Pause(); return true }
	defer func() { pauseAtOnce = wasPauseAtOnce }()
	defer audio.SetVolume(audio.Volume())
	audio.SetVolume(0)

	e := NewEngine(Events{}, WithFades())
	defer e.Close()
	e.SetVolume(0.8)
	h, err := e.OpenTrack(context.Background(), TrackRequest{TrackID: "song", URL: srv.URL})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := e.Activate(h, ActivationRequest{}); err != nil {
		t.Fatal(err)
	}
	st, err := e.Seek(time.Second)
	if err != nil {
		t.Fatal(err)
	}
	if st.Position != time.Second || e.State().Position != time.Second {
		t.Fatalf("seek state %+v, engine %+v", st, e.State())
	}
	waitFor(t, "the playing seek to land", time.Second, func() bool {
		return h.Player.Position() >= time.Second && h.Player.Playing()
	})

	e.Pause()
	waitFor(t, "the pause", time.Second, func() bool { return !h.Player.Playing() })
	if _, err := e.Seek(500 * time.Millisecond); err != nil {
		t.Fatal(err)
	}
	if pos := h.Player.Position(); pos < 450*time.Millisecond || pos > 550*time.Millisecond {
		t.Fatalf("paused seek landed at %v", pos)
	}
	if e.State().Starved {
		t.Fatal("starved with the whole test song already in")
	}
}

// The engine reports a stream starting and stopping waiting for bytes as
// buffering, without the UI polling for it.
func TestEngineReportsBuffering(t *testing.T) {
	release := make(chan struct{})
	var nanos atomic.Int64
	nanos.Store(time.Unix(1, 0).UnixNano())
	now := func() time.Time { return time.Unix(0, nanos.Load()) }
	next := make(chan struct{})
	w := Watch(&blockingStream{release: release, next: next}, now, nil)
	events := make(chan BufferingEvent, 4)
	e := NewEngine(Events{Buffering: func(ev BufferingEvent) { events <- ev }})
	defer e.Close()
	h := &TrackHandle{
		TrackID:  "blocking",
		Player:   audio.NewPlayer(w),
		Stream:   w,
		Duration: 10 * time.Minute,
		done:     make(chan struct{}),
	}
	if _, err := e.Activate(h, ActivationRequest{}); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "the blocked read to start", time.Second, func() bool { return w.since.Load() != 0 })
	nanos.Add(int64(StarvedAfter))
	select {
	case ev := <-events:
		if !ev.Buffering || ev.TrackID != "blocking" {
			t.Fatalf("buffering event %+v", ev)
		}
	case <-time.After(time.Second):
		t.Fatal("no buffering event")
	}
	close(release)
	deadline := time.Now().Add(time.Second)
	for {
		select {
		case ev := <-events:
			if !ev.Buffering {
				close(next)
				return
			}
		case <-time.After(time.Until(deadline)):
			t.Fatalf("no end-of-buffering event: since %d now %d starved %v state %+v", w.since.Load(), now().UnixNano(), w.Starved(), e.State())
		}
	}
}

// The spectrum tap is measured only for an engine that asks for it.
func TestEngineSpectrumIsOptIn(t *testing.T) {
	srv, _, _ := m4aServer(t)
	plain := NewEngine(Events{})
	defer plain.Close()
	h, err := plain.OpenTrack(context.Background(), TrackRequest{TrackID: "plain", URL: srv.URL + "/plain"})
	if err != nil {
		t.Fatal(err)
	}
	_, spec := h.Stream.Source()
	if spec != nil {
		t.Fatal("measured the spectrum without WithSpectrum")
	}
	h.Close()

	measured := NewEngine(Events{}, WithSpectrum())
	defer measured.Close()
	h, err = measured.OpenTrack(context.Background(), TrackRequest{TrackID: "measured", URL: srv.URL + "/measured"})
	if err != nil {
		t.Fatal(err)
	}
	defer h.Close()
	_, spec = h.Stream.Source()
	if spec == nil {
		t.Fatal("no spectrum measured with WithSpectrum")
	}
}
