package player

import (
	"context"
	"errors"
	"net/http"
	"sync"
	"time"

	"github.com/AMDL-Web/amcore-go/player/audio"
)

// EndedEvent is a track's natural end, with where it ended as the engine has
// it rather than by the clock.
type EndedEvent struct {
	TrackID  string
	Position time.Duration
	Duration time.Duration
}

// Snapshot is the current playback state without mutating it. Volume is the
// linear control value, 0 to 1, before its perceptual curve.
type Snapshot struct {
	Playing  bool          `json:"playing"`
	TrackID  string        `json:"trackId,omitempty"`
	Position time.Duration `json:"position"`
	Duration time.Duration `json:"duration"`
	Volume   float64       `json:"volume"`
	Device   string        `json:"device"`
	Ended    bool          `json:"ended"`
	Starved  bool          `json:"starved,omitempty"`
}

// TrackState is what a pause, resume or seek leaves playing. From is the
// position a seek started at; WasPlaying is whether a pause stopped playback.
type TrackState struct {
	TrackID    string
	Position   time.Duration
	From       time.Duration
	Duration   time.Duration
	Playing    bool
	WasPlaying bool
}

// TrackHandle is an opened, ready-to-play decoded stream, used for both the
// active track and a prefetch-ahead slot.
type TrackHandle struct {
	Key      string
	TrackID  string
	Player   *audio.Player
	Download *Download
	Stream   Stream
	Duration time.Duration
	Info     *StreamInfo
	Format   Format
}

// Close stops the track and lets its download go.
func (h *TrackHandle) Close() {
	if h == nil {
		return
	}
	if h.Player != nil {
		h.Player.Close()
	}
	if h.Download != nil {
		h.Download.Close()
	}
}

// Engine owns active playback, one track of prefetch-ahead, Sound Check gain,
// the perceptual volume curve, sample-rate matching and natural-end reporting.
// It is UI-agnostic: callbacks run on the goroutine that produces them, and a
// UI embedding it posts them to its own main thread.
type Engine struct {
	mu         sync.Mutex
	httpClient *http.Client
	userAgent  string

	soundCheck      bool
	matchSampleRate bool
	volume          float64 // the control value, 0..1; applied squared

	cur         *TrackHandle
	curOffEnd   func()
	curToken    uint64
	playing     bool
	ended       bool
	generation  int64
	ahead       *TrackHandle
	aheadCancel context.CancelFunc

	onEnded func(EndedEvent)
}

// NewEngine returns an engine whose natural ends go to onEnded.
func NewEngine(onEnded func(EndedEvent)) *Engine {
	audio.SetLatency(audio.LatencyPlayback)
	return &Engine{
		httpClient: http.DefaultClient,
		volume:     1,
		onEnded:    onEnded,
	}
}

// SetHTTPClient changes the client later streams download through.
func (e *Engine) SetHTTPClient(client *http.Client) {
	e.mu.Lock()
	defer e.mu.Unlock()
	if client == nil {
		client = http.DefaultClient
	}
	e.httpClient = client
}

// SetUserAgent changes the agent later streams download with.
func (e *Engine) SetUserAgent(agent string) {
	e.mu.Lock()
	e.userAgent = agent
	e.mu.Unlock()
}

// Configure sets Sound Check and whether the output device's sample rate
// follows the music's.
func (e *Engine) Configure(soundCheck, matchSampleRate bool) {
	e.mu.Lock()
	e.soundCheck = soundCheck
	e.matchSampleRate = matchSampleRate
	cur := e.cur
	e.mu.Unlock()

	audio.SetMatchesDevice(matchSampleRate)
	if cur != nil {
		e.applyGain(cur)
	}
}

// gain is the player gain of h: the perceptual volume curve, and Sound Check
// where enabled.
func (e *Engine) gain(h *TrackHandle) float64 {
	e.mu.Lock()
	volume, soundCheck := e.volume, e.soundCheck
	e.mu.Unlock()
	g := volume * volume
	if soundCheck && h != nil {
		g *= StreamGain(h.Info, false)
	}
	return g
}

func (e *Engine) applyGain(h *TrackHandle) {
	if h != nil && h.Player != nil {
		h.Player.SetVolume(e.gain(h))
	}
}

// SetVolume sets the volume control, 0 to 1, applied with a perceptual v²
// curve, and returns the clamped value.
func (e *Engine) SetVolume(v float64) float64 {
	v = min(max(v, 0), 1)
	e.mu.Lock()
	e.volume = v
	cur := e.cur
	e.mu.Unlock()
	e.applyGain(cur)
	return v
}

// Volume returns the volume control, 0 to 1.
func (e *Engine) Volume() float64 {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.volume
}

// State returns the current playback state without mutating it.
func (e *Engine) State() Snapshot {
	e.mu.Lock()
	defer e.mu.Unlock()
	snap := Snapshot{
		Playing: e.playing,
		Volume:  e.volume,
		Device:  "default",
		Ended:   e.ended,
	}
	if e.cur != nil {
		snap.TrackID = e.cur.TrackID
		snap.Duration = e.effectiveDurationLocked(e.cur)
		if e.ended {
			snap.Position = snap.Duration
			snap.Playing = false
		} else if e.cur.Player != nil {
			snap.Position = e.cur.Player.Position()
			snap.Playing = e.cur.Player.Playing()
			e.playing = snap.Playing
		}
		if e.cur.Stream != nil {
			if w, ok := e.cur.Stream.(*Watched); ok {
				snap.Starved = w.Starved()
			}
		}
	}
	return snap
}

func (e *Engine) effectiveDurationLocked(h *TrackHandle) time.Duration {
	if h == nil {
		return 0
	}
	if h.Player != nil {
		if d := h.Player.Duration(); d > 0 {
			return d
		}
	}
	return h.Duration
}

// BeginGeneration records a new play generation; it returns false if the
// generation was superseded by a newer one.
func (e *Engine) BeginGeneration(gen int64) bool {
	e.mu.Lock()
	defer e.mu.Unlock()
	if gen > 0 && gen < e.generation {
		return false
	}
	if gen > 0 {
		e.generation = gen
	}
	return true
}

// IsGenerationCurrent reports whether gen is still the newest generation.
func (e *Engine) IsGenerationCurrent(gen int64) bool {
	if gen <= 0 {
		return true
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	return gen >= e.generation
}

// ClaimAhead returns a pre-warmed track matching key, removing it from the
// ahead slot.
func (e *Engine) ClaimAhead(key string) *TrackHandle {
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.ahead != nil && e.ahead.Key == key {
		h := e.ahead
		e.ahead = nil
		return h
	}
	return nil
}

// StoreAhead stores h as the next track, closing what was there.
func (e *Engine) StoreAhead(h *TrackHandle) {
	e.mu.Lock()
	old := e.ahead
	e.ahead = h
	e.mu.Unlock()
	if old != nil && old != h {
		old.Close()
	}
}

// ResetAheadCancel replaces the cancellation of the prefetch in progress,
// cancelling the previous one after it leaves the lock.
func (e *Engine) ResetAheadCancel(cancel context.CancelFunc) {
	e.mu.Lock()
	prev := e.aheadCancel
	e.aheadCancel = cancel
	e.mu.Unlock()
	if prev != nil {
		prev()
	}
}

// Prefetch prepares one track ahead and stores it when ready. The returned
// channel receives its error, or nil; it is buffered, so the caller may ignore
// it. A later prefetch cancels the one before.
func (e *Engine) Prefetch(parent context.Context, prepare func(context.Context) (*TrackHandle, error)) <-chan error {
	done := make(chan error, 1)
	if parent == nil {
		parent = context.Background()
	}
	ctx, cancel := context.WithCancel(parent)
	e.ResetAheadCancel(cancel)
	go func() {
		defer cancel()
		h, err := prepare(ctx)
		if err != nil {
			done <- err
			return
		}
		if ctx.Err() != nil {
			h.Close()
			done <- ctx.Err()
			return
		}
		e.StoreAhead(h)
		done <- nil
	}()
	return done
}

// OpenStream starts progressively downloading streamURL and opens a player as
// soon as the MP4 init headers arrive. ALAC, AAC-LC and HE-AAC decode through
// the same path. expectedDuration is used only until the decoder knows one.
func (e *Engine) OpenStream(ctx context.Context, key, trackID, streamURL string, headers http.Header, expectedDuration time.Duration, info *StreamInfo, format Format) (*TrackHandle, error) {
	e.mu.Lock()
	client, agent := e.httpClient, e.userAgent
	e.mu.Unlock()
	dl := StartDownload(ctx, streamURL, 0, nil, nil, DownloadOptions{Client: client, Header: headers, UserAgent: agent})
	dec, err := OpenMP4Stream(dl)
	if err != nil {
		dl.Close()
		return nil, err
	}
	stream := Watch(dec, nil, nil)
	p := audio.NewPlayer(stream)
	if format.SampleRate == 0 {
		format.SampleRate = dec.SampleRate()
	}
	dur := expectedDuration
	if d := p.Duration(); d > 0 {
		dur = d
	}
	return &TrackHandle{
		Key:      key,
		TrackID:  trackID,
		Player:   p,
		Download: dl,
		Stream:   stream,
		Duration: dur,
		Info:     info,
		Format:   format,
	}, nil
}

// Activation is what changing the active track did, including where the track
// it replaced stopped, for exact playback telemetry.
type Activation struct {
	PreviousTrackID  string
	PreviousPosition time.Duration
	WasPlaying       bool
	Position         time.Duration
	Duration         time.Duration
}

// Activate swaps h in as the active track, seeks to position if positive,
// applies Sound Check and the volume curve, and starts playback.
func (e *Engine) Activate(h *TrackHandle, position time.Duration, gen int64) (Activation, error) {
	var out Activation
	e.mu.Lock()
	if gen > 0 && gen < e.generation {
		e.mu.Unlock()
		h.Close()
		return out, context.Canceled
	}
	old := e.cur
	oldOff := e.curOffEnd
	if old != nil {
		out.PreviousTrackID = old.TrackID
		out.WasPlaying = e.playing && !e.ended
		if old.Player != nil {
			out.PreviousPosition = old.Player.Position()
		}
	}
	e.curToken++
	token := e.curToken
	e.cur = h
	e.ended = false
	e.playing = true
	e.curOffEnd = h.Player.OnEnd(func() {
		e.handleNaturalEnd(token)
	})
	e.mu.Unlock()

	if oldOff != nil {
		oldOff()
	}
	if old != nil {
		if old.Player != nil && !old.Player.PauseAtOnce() {
			old.Player.Pause()
		}
		old.Close()
	}

	e.applyGain(h)
	if position > 0 {
		h.Player.Seek(position)
	}
	h.Player.Play()

	e.mu.Lock()
	out.Duration = e.effectiveDurationLocked(h)
	e.mu.Unlock()
	out.Position = h.Player.Position()
	return out, nil
}

func (e *Engine) handleNaturalEnd(token uint64) {
	e.mu.Lock()
	if e.curToken != token || e.cur == nil {
		e.mu.Unlock()
		return
	}
	ev := EndedEvent{TrackID: e.cur.TrackID}
	ev.Duration = e.effectiveDurationLocked(e.cur)
	ev.Position = ev.Duration
	if e.cur.Player != nil {
		if p := e.cur.Player.Position(); p > 0 {
			ev.Position = p
		}
	}
	e.playing = false
	e.ended = true
	cb := e.onEnded
	e.mu.Unlock()

	if cb != nil {
		cb(ev)
	}
}

// Pause pauses the current track where it is, immediately where the output
// can, and reports where it stopped.
func (e *Engine) Pause() TrackState {
	e.mu.Lock()
	cur := e.cur
	var out TrackState
	out.WasPlaying = e.playing && !e.ended
	e.playing = false
	if cur != nil {
		out.TrackID = cur.TrackID
		out.Duration = e.effectiveDurationLocked(cur)
	}
	e.mu.Unlock()

	if cur != nil && cur.Player != nil {
		if !cur.Player.PauseAtOnce() {
			cur.Player.Pause()
		}
		out.Position = cur.Player.Position()
	}
	return out
}

// Resume plays the current track again.
func (e *Engine) Resume() (TrackState, error) {
	e.mu.Lock()
	cur := e.cur
	var out TrackState
	if cur == nil || cur.Player == nil {
		e.mu.Unlock()
		return out, errors.New("nothing loaded to resume")
	}
	e.playing = true
	e.ended = false
	out.TrackID = cur.TrackID
	out.Duration = e.effectiveDurationLocked(cur)
	e.mu.Unlock()

	cur.Player.Play()
	out.Position = cur.Player.Position()
	out.Playing = true
	return out, nil
}

// Seek moves the current track to position, clamped to its duration.
func (e *Engine) Seek(position time.Duration) (TrackState, error) {
	e.mu.Lock()
	cur := e.cur
	var out TrackState
	if cur == nil || cur.Player == nil {
		e.mu.Unlock()
		return out, errors.New("nothing loaded to seek")
	}
	out.TrackID = cur.TrackID
	out.Duration = e.effectiveDurationLocked(cur)
	out.Playing = e.playing && !e.ended
	e.ended = false
	e.mu.Unlock()

	out.From = cur.Player.Position()
	target := max(position, 0)
	if out.Duration > 0 && target > out.Duration {
		target = out.Duration
	}
	cur.Player.Seek(target)
	out.Position = cur.Player.Position()
	return out, nil
}

// Close stops playback and the prefetch in progress for good.
func (e *Engine) Close() {
	e.mu.Lock()
	e.curToken++
	cur := e.cur
	off := e.curOffEnd
	ahead := e.ahead
	aheadCancel := e.aheadCancel
	e.cur = nil
	e.curOffEnd = nil
	e.ahead = nil
	e.aheadCancel = nil
	e.playing = false
	e.ended = false
	e.mu.Unlock()

	if aheadCancel != nil {
		aheadCancel()
	}
	if off != nil {
		off()
	}
	if cur != nil {
		if cur.Player != nil && !cur.Player.PauseAtOnce() {
			cur.Player.Pause()
		}
		cur.Close()
	}
	if ahead != nil {
		ahead.Close()
	}
}
