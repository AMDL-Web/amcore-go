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
	// Token identifies the activation that ended. It lets an app drop an end
	// posted after that track was already replaced, even when the same song
	// became current again.
	Token uint64
}

// StartedEvent is a track starting to play, after the position it was asked
// for has landed.
type StartedEvent struct {
	TrackID  string
	Position time.Duration
	Duration time.Duration
	Format   Format
}

// BufferingEvent reports the playing stream starting or stopping waiting for
// bytes that haven't come in.
type BufferingEvent struct {
	TrackID   string
	Buffering bool
}

// ErrorEvent is an asynchronous playback error, as one preparing a track
// ahead. Errors of opening or activating a track are returned instead.
type ErrorEvent struct {
	TrackID string
	Err     error
}

// FormatEvent is the decoded format of a track as it becomes active.
type FormatEvent struct {
	TrackID string
	Format  Format
}

// Events are how the engine reports playback. They run on the goroutine that
// produces them; a UI embedding the engine posts them to its own main thread.
type Events struct {
	Started   func(StartedEvent)
	Buffering func(BufferingEvent)
	Ended     func(EndedEvent)
	Error     func(ErrorEvent)
	Format    func(FormatEvent)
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
	// AlbumLoudness plays the track at its album's loudness rather than its
	// own for Sound Check, as an album played in order does.
	AlbumLoudness bool

	cancel    context.CancelFunc
	done      chan struct{}
	closeOnce sync.Once
}

// Close stops the track and lets its download go.
func (h *TrackHandle) Close() {
	if h == nil {
		return
	}
	h.closeOnce.Do(func() {
		if h.Player != nil {
			h.Player.Close()
		}
		if h.Download != nil {
			h.Download.Close()
		}
		if h.cancel != nil {
			h.cancel()
		}
		if h.done != nil {
			close(h.done)
		}
	})
}

// TrackRequest is the resolution of one track into what the engine needs to
// play it. Key identifies the exact resolution for claiming a prefetch; a
// signed URL or a codec choice that changes it makes another key. CacheID is
// the stable identity of the song at the source, TrackID where empty, and
// Quality the cache's Ask: unlike Key it doesn't change when a signed URL
// does. Info is the stream's metadata; URL, request headers and the expected
// duration stay out of what the cache keeps.
type TrackRequest struct {
	Key              string
	TrackID          string
	CacheID          string
	Quality          string
	URL              string
	Headers          http.Header
	ExpectedDuration time.Duration
	Info             *StreamInfo
	Format           Format
}

// ErrCacheMiss says a cache-only open found nothing kept. A URL-less request
// is cache-only: its caller resolves the stream and asks again with one.
var ErrCacheMiss = errors.New("player: song is not in the cache")

// ActivationRequest is how a prepared track becomes the active one. Paused
// loads it without starting playback, as a restored session does.
type ActivationRequest struct {
	Position   time.Duration
	Generation int64
	Paused     bool
}

// Activation is what changing the active track did, including where the track
// it replaced stopped, for exact playback telemetry.
type Activation struct {
	PreviousTrackID  string
	PreviousPosition time.Duration
	WasPlaying       bool
	Position         time.Duration
	Duration         time.Duration
	// Token identifies this activation; a natural end reports the same one.
	Token uint64
}

// EngineOption turns on part of the engine an app wants.
type EngineOption func(*Engine)

// WithCache makes the engine keep songs it downloads in cache, and serve them
// from it before using their URLs.
func WithCache(cache *Cache) EngineOption {
	return func(e *Engine) { e.cache = cache }
}

// WithFades makes pauses, resumes, seeks and track changes move between
// silence and sound rather than cutting it.
func WithFades() EngineOption {
	return func(e *Engine) { e.fades = true }
}

// WithSpectrum makes the engine measure the frequency spectrum of what it
// decodes, for visualizers. Without it that work isn't done.
func WithSpectrum() EngineOption {
	return func(e *Engine) { e.spectrum = true }
}

type aheadSlot struct {
	key      string
	done     chan struct{}
	cancel   context.CancelFunc
	handle   *TrackHandle
	complete bool
}

// Engine owns active playback, one track of prefetch-ahead, the disk cache,
// fades, the spectrum tap, buffering state, Sound Check gain, the perceptual
// volume curve, sample-rate matching and natural-end reporting. It is
// UI-agnostic: its methods are safe to call from any goroutine, and events
// are callbacks the embedding app threads as it needs.
type Engine struct {
	mu         sync.Mutex
	httpClient *http.Client
	userAgent  string

	cache      *Cache
	fades      bool
	spectrum   bool
	events     Events
	soundCheck bool
	volume     float64 // the control value, 0..1; applied squared

	cur       *TrackHandle
	curOffEnd func()
	curToken  uint64
	playing   bool
	ended     bool

	generation int64
	ahead      *aheadSlot

	pauseGen uint64
	seekGen  uint64
	seeking  bool
	seekTo   time.Duration
	atOnce   bool
	fade     Fader

	closed bool
}

// NewEngine returns an engine reporting events, with the options the app
// wants. Music is mixed far enough ahead to play on while the system keeps
// the app waiting.
func NewEngine(events Events, opts ...EngineOption) *Engine {
	audio.SetLatency(audio.LatencyPlayback)
	e := &Engine{
		httpClient: http.DefaultClient,
		volume:     1,
		events:     events,
	}
	for _, opt := range opts {
		opt(e)
	}
	return e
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

// SetCache changes the cache later streams use.
func (e *Engine) SetCache(cache *Cache) {
	e.mu.Lock()
	e.cache = cache
	e.mu.Unlock()
}

// Configure sets Sound Check and whether the output device's sample rate
// follows the music's.
func (e *Engine) Configure(soundCheck, matchSampleRate bool) {
	e.SetSoundCheck(soundCheck)
	audio.SetMatchesDevice(matchSampleRate)
}

// SetSoundCheck sets whether tracks play at their measured loudness.
func (e *Engine) SetSoundCheck(on bool) {
	e.mu.Lock()
	e.soundCheck = on
	cur := e.cur
	e.mu.Unlock()
	e.applyGain(cur)
}

// gain is the player gain of h: the perceptual volume curve, and Sound Check
// where enabled.
func (e *Engine) gain(h *TrackHandle) float64 {
	e.mu.Lock()
	volume, soundCheck := e.volume, e.soundCheck
	e.mu.Unlock()
	g := volume * volume
	if soundCheck && h != nil {
		g *= StreamGain(h.Info, h.AlbumLoudness)
	}
	return g
}

func (e *Engine) applyGain(h *TrackHandle) {
	if h == nil || h.Player == nil {
		return
	}
	if e.fades {
		e.fade.SetGain(e.gain(h))
		return
	}
	h.Player.SetVolume(e.gain(h))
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

func positionOf(h *TrackHandle) time.Duration {
	if h == nil || h.Player == nil {
		return 0
	}
	return h.Player.Position()
}

func durationOf(h *TrackHandle) time.Duration {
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

func starved(h *TrackHandle) bool {
	if h == nil || h.Stream == nil {
		return false
	}
	w, ok := h.Stream.(*Watched)
	return ok && w.Starved()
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
		snap.Duration = durationOf(e.cur)
		switch {
		case e.ended:
			snap.Position = snap.Duration
			snap.Playing = false
		case e.seeking:
			snap.Position = e.seekTo
		default:
			snap.Position = positionOf(e.cur)
		}
		snap.Starved = starved(e.cur)
	}
	return snap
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

func finishAheadLocked(slot *aheadSlot) {
	if slot != nil && !slot.complete {
		slot.complete = true
		close(slot.done)
	}
}

// replaceAhead makes slot the prefetch in progress or ready, returning what
// was there. Its caller closes and cancels it outside the lock.
func (e *Engine) replaceAhead(slot *aheadSlot) *aheadSlot {
	e.mu.Lock()
	old := e.ahead
	e.ahead = slot
	if old != nil {
		finishAheadLocked(old)
	}
	e.mu.Unlock()
	return old
}

func dropAheadSlot(slot *aheadSlot) {
	if slot == nil {
		return
	}
	if slot.cancel != nil {
		slot.cancel()
	}
	if slot.handle != nil {
		slot.handle.Close()
	}
}

// ClearAhead stops and forgets the track prepared ahead, if any.
func (e *Engine) ClearAhead() {
	dropAheadSlot(e.replaceAhead(nil))
}

// AheadKey returns the key of the prefetch in progress or ready, or "".
func (e *Engine) AheadKey() string {
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.ahead == nil {
		return ""
	}
	return e.ahead.key
}

// Prefetch prepares one track ahead under key and stores it when ready. The
// returned channel receives its error, or nil; it is buffered, so the caller
// may ignore it. A later prefetch, or ClearAhead, cancels the one before.
func (e *Engine) Prefetch(parent context.Context, key string, prepare func(context.Context) (*TrackHandle, error)) <-chan error {
	done := make(chan error, 1)
	if parent == nil {
		parent = context.Background()
	}
	ctx, cancel := context.WithCancel(parent)
	slot := &aheadSlot{key: key, done: make(chan struct{}), cancel: cancel}
	dropAheadSlot(e.replaceAhead(slot))
	go func() {
		h, err := prepare(ctx)
		if err == nil && h == nil {
			err = errors.New("player: prefetch prepared no track")
		}
		if err == nil && ctx.Err() != nil {
			err = ctx.Err()
		}
		e.mu.Lock()
		current := e.ahead == slot && !slot.complete
		if current && err == nil {
			h.Key = key
			h.cancel = cancel
			slot.handle = h
		}
		if current && err != nil {
			// A failed prefetch doesn't occupy the slot: the track is asked
			// for again when it plays or becomes next again.
			e.ahead = nil
		}
		if current {
			finishAheadLocked(slot)
		}
		e.mu.Unlock()
		if !current || err != nil {
			cancel()
			if h != nil {
				h.Close()
			}
		}
		if err != nil {
			if !errors.Is(err, context.Canceled) {
				ev := ErrorEvent{Err: err}
				if h != nil {
					ev.TrackID = h.TrackID
				}
				e.emitError(ev)
			}
			done <- err
			return
		}
		done <- nil
	}()
	return done
}

// ClaimAhead returns a prepared track matching key, removing it from the
// ahead slot. One still being prepared is waited for until it is ready, is
// replaced, or ctx ends; a failed or missing prefetch returns nil, so the
// caller resolves the track itself.
func (e *Engine) ClaimAhead(ctx context.Context, key string) *TrackHandle {
	if ctx == nil {
		ctx = context.Background()
	}
	for {
		e.mu.Lock()
		slot := e.ahead
		if slot == nil || slot.key != key {
			e.mu.Unlock()
			return nil
		}
		if slot.complete {
			h := slot.handle
			if h != nil {
				e.ahead = nil
			}
			e.mu.Unlock()
			return h
		}
		done := slot.done
		e.mu.Unlock()
		select {
		case <-done:
		case <-ctx.Done():
			return nil
		}
	}
}

// OpenTrack opens a track's audio as soon as its MP4 init headers arrive.
// ALAC, AAC-LC and HE-AAC decode through the same path. With a cache and a
// quality, a song already kept plays without using its URL; a URL-less
// request is a cache probe and returns ErrCacheMiss when it isn't kept.
func (e *Engine) OpenTrack(ctx context.Context, req TrackRequest) (*TrackHandle, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	e.mu.Lock()
	client, agent, cache, measure := e.httpClient, e.userAgent, e.cache, e.spectrum
	e.mu.Unlock()

	st := &StreamInfo{}
	if req.Info != nil {
		copy := *req.Info
		st = &copy
	}
	if st.URL == "" {
		st.URL = req.URL
	}
	if st.Type == "" {
		st.Type = "m4a"
	}
	cacheID := req.CacheID
	if cacheID == "" {
		cacheID = req.TrackID
	}
	opts := DownloadOptions{Client: client, Header: req.Headers, UserAgent: agent}

	var dl *Download
	if cache != nil && req.Quality != "" {
		if kept, keptInfo, ok := cache.Lookup(cacheID, req.Quality); ok {
			dl, st = kept, keptInfo
		} else if req.URL == "" && st.URL == "" {
			return nil, ErrCacheMiss
		}
	}
	if dl == nil {
		if st.URL == "" {
			return nil, ErrCacheMiss
		}
		if cache != nil && req.Quality != "" {
			dl = cache.Download(ctx, cacheID, req.Quality, st, opts)
		} else {
			dl = StartDownload(ctx, st.URL, st.Size, nil, nil, opts)
		}
	}

	dec, err := openMP4Stream(dl, measure)
	if err != nil {
		dl.Close()
		return nil, err
	}
	dec.setRebufferBitRate(st.BitRate)
	stream := Watch(dec, nil, nil)
	dec.setStarved(stream.Starved)
	p := audio.NewPlayer(stream)
	format := req.Format
	if format.SampleRate == 0 {
		format.SampleRate = st.SampleRate
	}
	if format.SampleRate == 0 {
		format.SampleRate = dec.SampleRate()
	}
	if format.BitDepth == 0 {
		format.BitDepth = st.BitDepth
	}
	dur := req.ExpectedDuration
	if d := p.Duration(); d > 0 {
		dur = d
	}
	return &TrackHandle{
		Key:      req.Key,
		TrackID:  req.TrackID,
		Player:   p,
		Download: dl,
		Stream:   stream,
		Duration: dur,
		Info:     st,
		Format:   format,
		done:     make(chan struct{}),
	}, nil
}

// Activate swaps h in as the active track, seeks to its position if positive,
// applies Sound Check and the volume curve, and starts playback unless the
// request is paused.
func (e *Engine) Activate(h *TrackHandle, req ActivationRequest) (Activation, error) {
	var out Activation
	if h == nil || h.Player == nil {
		return out, errors.New("player: no prepared track")
	}
	if h.done == nil {
		h.done = make(chan struct{})
	}
	e.mu.Lock()
	if e.closed {
		e.mu.Unlock()
		h.Close()
		return out, context.Canceled
	}
	if req.Generation > 0 && req.Generation < e.generation {
		e.mu.Unlock()
		h.Close()
		return out, context.Canceled
	}
	old := e.cur
	oldOff := e.curOffEnd
	if old != nil {
		out.PreviousTrackID = old.TrackID
		out.WasPlaying = e.playing && !e.ended
		out.PreviousPosition = positionOf(old)
	}
	e.curToken++
	token := e.curToken
	out.Token = token
	e.pauseGen++
	e.seekGen++
	e.seeking = false
	e.atOnce = false
	e.cur = h
	e.ended = false
	e.playing = !req.Paused
	if e.fades {
		level := 1.0
		if req.Position > 0 && req.Paused {
			level = 0
		}
		e.fade.Attach(h.Player, level)
	}
	e.curOffEnd = h.Player.OnEnd(func() {
		e.handleNaturalEnd(token)
	})
	e.mu.Unlock()

	if oldOff != nil {
		oldOff()
	}
	stopHandle(old)

	e.applyGain(h)
	if req.Position > 0 {
		h.Player.Seek(req.Position)
	}
	if !req.Paused {
		if e.fades && req.Position > 0 {
			h.Player.PlayFadeIn(FadeIn)
		} else {
			h.Player.Play()
		}
	}
	out.Duration = durationOf(h)
	out.Position = positionOf(h)
	e.emitFormat(FormatEvent{TrackID: h.TrackID, Format: h.Format})
	if !req.Paused {
		e.emitStarted(StartedEvent{TrackID: h.TrackID, Position: out.Position, Duration: out.Duration, Format: h.Format})
	}
	e.monitorStarvation(h, token)
	return out, nil
}

// stopHandle stops a track that is no longer active. Closing it after the
// output's short pause ramp keeps the end of its sound from clicking.
func stopHandle(h *TrackHandle) {
	if h == nil {
		return
	}
	if h.Player != nil {
		h.Player.Pause()
		time.AfterFunc(100*time.Millisecond, h.Close)
		return
	}
	h.Close()
}

func (e *Engine) handleNaturalEnd(token uint64) {
	e.mu.Lock()
	if e.curToken != token || e.cur == nil {
		e.mu.Unlock()
		return
	}
	ev := EndedEvent{TrackID: e.cur.TrackID, Token: token}
	ev.Duration = durationOf(e.cur)
	ev.Position = ev.Duration
	if p := positionOf(e.cur); p > 0 {
		ev.Position = p
	}
	e.playing = false
	e.ended = true
	cb := e.events.Ended
	e.mu.Unlock()

	if cb != nil {
		cb(ev)
	}
}

// Stop deactivates the current track, reporting where it stopped. The track
// prepared ahead is left alone: it may still be what plays next.
func (e *Engine) Stop() TrackState {
	e.mu.Lock()
	cur := e.cur
	off := e.curOffEnd
	var out TrackState
	out.WasPlaying = e.playing && !e.ended
	if cur != nil {
		out.TrackID = cur.TrackID
		out.Duration = durationOf(cur)
		if e.seeking {
			out.Position = e.seekTo
		} else {
			out.Position = positionOf(cur)
		}
	}
	e.cur = nil
	e.curOffEnd = nil
	e.curToken++
	e.pauseGen++
	e.seekGen++
	e.seeking = false
	e.playing = false
	e.ended = false
	e.atOnce = false
	if e.fades {
		e.fade.Attach(nil, 1)
	}
	e.mu.Unlock()

	if off != nil {
		off()
	}
	stopHandle(cur)
	return out
}

// pauseAtOnce pauses where a pause is heard, if the output can. Tests replace
// it: whether it can is the machine's they run on.
var pauseAtOnce = (*audio.Player).PauseAtOnce

// Pause pauses the current track where it is, immediately where the output
// can, fading out first where it can't, and reports where it stopped.
func (e *Engine) Pause() TrackState {
	e.mu.Lock()
	cur := e.cur
	var out TrackState
	out.WasPlaying = e.playing && !e.ended
	e.playing = false
	e.pauseGen++
	gen := e.pauseGen
	canAtOnce := !e.seeking
	if cur != nil {
		out.TrackID = cur.TrackID
		out.Duration = durationOf(cur)
		out.Position = positionOf(cur)
	}
	e.mu.Unlock()

	if cur == nil || cur.Player == nil {
		return out
	}
	if e.fades {
		if canAtOnce && pauseAtOnce(cur.Player) {
			e.mu.Lock()
			if e.cur == cur {
				e.atOnce = true
			}
			e.mu.Unlock()
			e.fade.Attach(cur.Player, 0)
			return out
		}
		e.fade.Fade(0, FadeOut, func() {
			e.mu.Lock()
			pause := e.cur == cur && !e.playing && e.pauseGen == gen
			e.mu.Unlock()
			if pause {
				cur.Player.Pause()
			}
		})
		return out
	}
	if !pauseAtOnce(cur.Player) {
		cur.Player.Pause()
	}
	return out
}

// Resume plays the current track again, from its start if it had ended.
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
	e.pauseGen++
	out.TrackID = cur.TrackID
	out.Duration = durationOf(cur)
	atOnce := e.atOnce
	e.atOnce = false
	e.mu.Unlock()

	if out.Duration > 0 && cur.Player.Position() >= out.Duration-time.Second {
		cur.Player.Seek(0)
	}
	if e.fades {
		in := FadeIn
		if atOnce {
			in = FadeInAtOnce
		}
		if !cur.Player.Playing() {
			if e.fade.Silent() {
				e.fade.Attach(cur.Player, 1)
				cur.Player.PlayFadeIn(in)
			} else {
				cur.Player.Play()
			}
		} else {
			e.fade.Fade(1, in, nil)
		}
	} else {
		cur.Player.Play()
	}
	out.Position = cur.Player.Position()
	out.Playing = true
	return out, nil
}

// seekGap is how long a seek waits for what plays to pause, which the audio
// player does over 5 ms: within the next buffer or two it sends the system.
const seekGap = 30 * time.Millisecond

// Seek moves the current track to position, clamped to its duration. Playing
// with fades, it pauses and plays again around the jump rather than cutting
// from one sound to the other with a click.
func (e *Engine) Seek(position time.Duration) (TrackState, error) {
	e.mu.Lock()
	cur := e.cur
	var out TrackState
	if cur == nil || cur.Player == nil {
		e.mu.Unlock()
		return out, errors.New("nothing loaded to seek")
	}
	out.TrackID = cur.TrackID
	out.Duration = durationOf(cur)
	out.Playing = e.playing && !e.ended
	if e.seeking {
		out.From = e.seekTo
	} else {
		out.From = positionOf(cur)
	}
	target := max(position, 0)
	if out.Duration > 0 && target > out.Duration {
		target = out.Duration
	}
	e.ended = false
	out.Position = target
	if cur.Player.Playing() || e.seeking {
		if !e.fades {
			cur.Player.Seek(target)
			e.mu.Unlock()
			return out, nil
		}
		e.seeking = true
		e.seekTo = target
		e.seekGen++
		gen := e.seekGen
		e.mu.Unlock()

		cur.Player.Pause()
		time.AfterFunc(seekGap, func() {
			e.mu.Lock()
			if e.cur != cur || e.seekGen != gen {
				e.mu.Unlock()
				return
			}
			e.seeking = false
			play := e.playing || !e.fade.Silent()
			e.mu.Unlock()
			cur.Player.Seek(target)
			if play {
				cur.Player.Play()
			}
		})
		return out, nil
	}
	e.mu.Unlock()
	cur.Player.Seek(target)
	return out, nil
}

// Downloaded returns the share of the current track downloaded so far, or
// false before it has started to.
func (e *Engine) Downloaded() (float64, bool) {
	e.mu.Lock()
	cur := e.cur
	e.mu.Unlock()
	if cur == nil || cur.Stream == nil {
		return 0, false
	}
	dl, _ := cur.Stream.Source()
	if dl == nil {
		return 0, false
	}
	return dl.Progress(), true
}

// Levels returns the spectrum of what plays now, or false where the engine
// doesn't measure it or the chunk playing isn't measured yet.
func (e *Engine) Levels() ([Bands]float32, bool) {
	e.mu.Lock()
	cur := e.cur
	playing := e.playing
	seeking, seekTo := e.seeking, e.seekTo
	e.mu.Unlock()
	if cur == nil || cur.Stream == nil || cur.Player == nil || !playing {
		return [Bands]float32{}, false
	}
	_, spec := cur.Stream.Source()
	if spec == nil {
		return [Bands]float32{}, false
	}
	pos := cur.Player.Position()
	if seeking {
		pos = seekTo
	}
	frame := int64(pos.Seconds() * float64(cur.Stream.SampleRate()))
	return spec.At(frame)
}

// monitorStarvation reports the track starting and stopping waiting for its
// download. It polls: the blocked decode itself only knows how long it took
// once it returns.
func (e *Engine) monitorStarvation(h *TrackHandle, token uint64) {
	if e.events.Buffering == nil || h.done == nil {
		return
	}
	go func() {
		tick := time.NewTicker(40 * time.Millisecond)
		defer tick.Stop()
		starving := false
		for {
			select {
			case <-h.done:
				return
			case <-tick.C:
				e.mu.Lock()
				current := e.cur == h && e.curToken == token
				finished := e.ended
				e.mu.Unlock()
				if !current || finished {
					return
				}
				now := starved(h)
				if now != starving {
					starving = now
					e.emitBuffering(BufferingEvent{TrackID: h.TrackID, Buffering: now})
				}
			}
		}
	}()
}

func (e *Engine) emitStarted(ev StartedEvent) {
	if e.events.Started != nil {
		e.events.Started(ev)
	}
}

func (e *Engine) emitBuffering(ev BufferingEvent) {
	if e.events.Buffering != nil {
		e.events.Buffering(ev)
	}
}

func (e *Engine) emitError(ev ErrorEvent) {
	if e.events.Error != nil {
		e.events.Error(ev)
	}
}

func (e *Engine) emitFormat(ev FormatEvent) {
	if e.events.Format != nil {
		e.events.Format(ev)
	}
}

// Close stops playback and the prefetch in progress for good.
func (e *Engine) Close() {
	e.mu.Lock()
	if e.closed {
		e.mu.Unlock()
		return
	}
	e.closed = true
	e.curToken++
	cur := e.cur
	off := e.curOffEnd
	ahead := e.ahead
	e.cur = nil
	e.curOffEnd = nil
	e.ahead = nil
	if ahead != nil {
		finishAheadLocked(ahead)
	}
	e.playing = false
	e.ended = false
	e.mu.Unlock()

	if ahead != nil {
		dropAheadSlot(ahead)
	}
	if off != nil {
		off()
	}
	stopHandle(cur)
}
