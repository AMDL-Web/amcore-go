// Package activity reports plays to Apple Music's play-activity service as
// the web player's MusicKit does. Apps feed it player events with real stream
// positions; it owns the start/end state machine, event ordering and delivery.
package activity

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"
)

// Apple's endpoint for MusicKit play events.
const DefaultEndpoint = "https://universal-activity-service.itunes.apple.com/play"

// MusicKit's event and end-reason codes.
const (
	EventEnd   = 0
	EventStart = 1

	EndOther           = 1
	EndSkippedForward  = 2
	EndPaused          = 3
	EndChangedItem     = 5
	EndNaturalEnd      = 7
	EndScrubBegin      = 12
	EndScrubEnd        = 13
	EndSkippedBackward = 14
	EndExited          = 17
)

// Start hints: whether the container is not the one of the event before it.
const (
	HintNotSpecified     = 0
	HintContainerChanged = 1
)

// MusicKit's container types.
const (
	ContainerNone     = 0
	ContainerRadio    = 1
	ContainerPlaylist = 2
	ContainerAlbum    = 3
	ContainerArtist   = 4
)

const (
	itunesStoreContent = 1
	webApp             = 16

	DefaultFeature   = "music_kit-integration"
	AlbumFeature     = "new / album_detail"
	PlaylistFeature  = "new / playlist_detail"
	defaultUserAgent = "Mozilla/5.0 (Macintosh; Intel Mac OS X 10_15_7) AppleWebKit/605.1.15 (KHTML, like Gecko) Version/18.0 Safari/605.1.15"
	defaultBuild     = "2644.9.0-external"
	durationsMost    = 3000
)

// Container is where a song plays from, in the exact identifiers MusicKit
// sends. Type is one of the Container constants; IDs are the matching
// container-ids object; Feature is MusicKit's feature-name.
type Container struct {
	Type    int
	IDs     map[string]any
	Feature string
}

func (c Container) normalized() Container {
	out := Container{Type: c.Type, Feature: c.Feature}
	if out.Feature == "" {
		out.Feature = DefaultFeature
	}
	if len(c.IDs) != 0 {
		out.IDs = make(map[string]any, len(c.IDs))
		for k, v := range c.IDs {
			out.IDs[k] = v
		}
	}
	return out
}

func (c Container) same(other Container) bool {
	if c.Type != other.Type || len(c.IDs) != len(other.IDs) {
		return false
	}
	for k, v := range c.IDs {
		if fmt.Sprint(other.IDs[k]) != fmt.Sprint(v) {
			return false
		}
	}
	return true
}

// Mode is how the player is set to play. Repeat uses the app's ordering:
// 0 off, 1 repeat all, 2 repeat one.
type Mode struct {
	Autoplay bool
	Shuffle  bool
	Repeat   int
}

func playMode(m Mode) map[string]int {
	auto, shuffle, repeat := 1, 1, 1
	if m.Autoplay {
		auto = 2
	}
	if m.Shuffle {
		shuffle = 2
	}
	switch m.Repeat {
	case 2:
		repeat = 2
	case 1:
		repeat = 3
	}
	return map[string]int{"auto-play-mode": auto, "repeat-play-mode": repeat, "shuffle-play-mode": shuffle}
}

// Song is the app-supplied context of the catalog song that plays.
type Song struct {
	ID        string
	Duration  time.Duration
	Container Container
	Mode      Mode
}

// TokenProvider returns a token. An empty media-user-token means signed out.
type TokenProvider func(context.Context) (string, error)

// DurationProvider is asked for a catalog song's length when neither the
// player nor the pages the app listed it on supplied one. It may return zero.
type DurationProvider func(context.Context, string) time.Duration

// Config configures a Reporter.
type Config struct {
	Endpoint       string
	HTTPClient     *http.Client
	UserAgent      string
	WebURL         string
	BuildVersion   func() string
	DeveloperToken TokenProvider
	MediaUserToken TokenProvider
	Storefront     func(context.Context) (string, error)
	Enabled        func() bool
	Duration       DurationProvider
	// OnError hears of a dropped event. Errors never carry tokens.
	OnError func(error)
	Now     func() time.Time
}

type told struct {
	id        string
	playing   bool
	pos       int64
	duration  int64
	container Container
}

type playEvent struct {
	at        int64
	typ       int
	song      string
	duration  int64
	token     string
	container Container
	mode      Mode
	start     int64
	end       int64
	reason    int
	hint      int
}

// Reporter is safe for concurrent use. Event methods answer at once; posts
// are made in the background, one event to a request and in order.
type Reporter struct {
	endpoint string
	client   *http.Client
	agent    string
	webURL   string
	build    func() string
	dev      TokenProvider
	media    TokenProvider
	sf       func(context.Context) (string, error)
	enabled  func() bool
	length   DurationProvider
	onError  func(error)
	now      func() time.Time

	mu        sync.Mutex
	durations map[string]int64
	order     []string
	current   told
	hasLast   bool
	last      Container
	outbox    []playEvent
	sending   bool
	flushed   []chan struct{}
}

// New returns a Reporter. MediaUserToken and DeveloperToken are required;
// without them reporting is disabled rather than invented.
func New(cfg Config) *Reporter {
	client := cfg.HTTPClient
	if client == nil {
		client = &http.Client{Timeout: 30 * time.Second}
	}
	endpoint := strings.TrimSpace(cfg.Endpoint)
	if endpoint == "" {
		endpoint = DefaultEndpoint
	}
	agent := cfg.UserAgent
	if agent == "" {
		agent = defaultUserAgent
	}
	webURL := strings.TrimRight(strings.TrimSpace(cfg.WebURL), "/")
	if webURL == "" {
		webURL = "https://music.apple.com"
	}
	build := cfg.BuildVersion
	if build == nil {
		build = func() string { return defaultBuild }
	}
	enabled := cfg.Enabled
	if enabled == nil {
		enabled = func() bool { return true }
	}
	now := cfg.Now
	if now == nil {
		now = time.Now
	}
	return &Reporter{
		endpoint: endpoint, client: client, agent: agent, webURL: webURL, build: build,
		dev: cfg.DeveloperToken, media: cfg.MediaUserToken, sf: cfg.Storefront,
		enabled: enabled, length: cfg.Duration, onError: cfg.OnError, now: now,
		durations: map[string]int64{},
	}
}

var catalogID = regexp.MustCompile(`^[0-9]+$`)

// IsCatalogID reports whether id is a catalog song ID, the only kind Apple
// accepts in these events.
func IsCatalogID(id string) bool { return catalogID.MatchString(id) }

// NoteDuration notes a song's length as a page listed it. At most 3000 are
// kept, least recently noted first forgotten.
func (r *Reporter) NoteDuration(id string, d time.Duration) {
	ms := d.Milliseconds()
	if ms <= 0 || !IsCatalogID(id) {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	r.noteDurationLocked(id, ms)
}

func (r *Reporter) noteDurationLocked(id string, ms int64) {
	if _, ok := r.durations[id]; ok {
		for i, x := range r.order {
			if x == id {
				r.order = append(r.order[:i], r.order[i+1:]...)
				break
			}
		}
	}
	r.durations[id] = ms
	r.order = append(r.order, id)
	for len(r.order) > durationsMost {
		delete(r.durations, r.order[0])
		r.order = r.order[1:]
	}
}

func whole(d time.Duration) int64 {
	if d < 0 {
		return 0
	}
	return d.Milliseconds() / 1000 * 1000
}

func (r *Reporter) mediaToken() string {
	if r.media == nil {
		return ""
	}
	tok, err := r.media(context.Background())
	if err != nil {
		return ""
	}
	return strings.TrimSpace(tok)
}

func (r *Reporter) canReport(id string) (string, bool) {
	if !r.enabled() || !IsCatalogID(id) {
		return "", false
	}
	tok := r.mediaToken()
	return tok, tok != ""
}

func (r *Reporter) durationLocked(id string, d time.Duration) int64 {
	ms := d.Milliseconds()
	if ms > 0 {
		r.noteDurationLocked(id, ms)
		return ms
	}
	return r.durations[id]
}

func (r *Reporter) enqueueLocked(e playEvent) {
	if e.typ == EventEnd && e.duration > 0 {
		e.end = min(e.end, e.duration)
	}
	r.outbox = append(r.outbox, e)
	r.hasLast, r.last = true, e.container
	if !r.sending {
		r.sending = true
		go r.drain()
	}
}

// Start reports song beginning at position. Resumed reports it playing on
// after a pause. The container and mode are snapshots of the moment.
func (r *Reporter) Start(song Song, position time.Duration, resumed bool) {
	token, on := r.canReport(song.ID)
	r.mu.Lock()
	defer r.mu.Unlock()
	if !on {
		r.current = told{}
		return
	}
	container := song.Container.normalized()
	duration := r.durationLocked(song.ID, song.Duration)
	hint := HintNotSpecified
	isResume := resumed && r.current.id == song.ID && !r.current.playing
	if !isResume && container.Type != ContainerNone && (!r.hasLast || !container.same(r.last)) {
		hint = HintContainerChanged
	}
	pos := whole(position)
	r.enqueueLocked(playEvent{
		at: r.now().UnixMilli(), typ: EventStart, song: song.ID, duration: duration, token: token,
		container: container, mode: song.Mode, start: pos, hint: hint,
	})
	r.current = told{id: song.ID, playing: true, pos: pos, duration: duration, container: container}
}

// Resume reports a paused song playing again.
func (r *Reporter) Resume(song Song, position time.Duration) { r.Start(song, position, true) }

// Pause reports playback pausing at position.
func (r *Reporter) Pause(id string, position, duration time.Duration) {
	r.End(id, position, EndPaused, duration)
}

// End reports playback ending for reason at position. EndNaturalEnd uses the
// song's full length rather than a whole-second truncation, as MusicKit does.
func (r *Reporter) End(id string, position time.Duration, reason int, duration time.Duration) {
	token, on := r.canReport(id)
	r.mu.Lock()
	defer r.mu.Unlock()
	if !on {
		r.current = told{}
		return
	}
	h := &r.current
	if h.id != id || !h.playing {
		return
	}
	if ms := duration.Milliseconds(); ms > 0 {
		r.noteDurationLocked(id, ms)
		h.duration = ms
	} else if h.duration == 0 {
		h.duration = r.durations[id]
	}
	end := whole(position)
	if reason == EndNaturalEnd {
		end = h.duration
		if end == 0 {
			end = max(position.Milliseconds(), 0)
		}
	}
	r.enqueueLocked(playEvent{
		at: r.now().UnixMilli(), typ: EventEnd, song: id, duration: h.duration, token: token,
		container: h.container, start: h.pos, end: end, reason: reason,
	})
	h.playing = false
	h.pos = end
}

// Seek reports a jump from one position to another as MusicKit's scrub
// begin/end pair.
func (r *Reporter) Seek(id string, from, to, duration time.Duration) {
	token, on := r.canReport(id)
	r.mu.Lock()
	defer r.mu.Unlock()
	if !on {
		r.current = told{}
		return
	}
	h := &r.current
	if h.id != id || !h.playing {
		return
	}
	if ms := duration.Milliseconds(); ms > 0 {
		r.noteDurationLocked(id, ms)
		h.duration = ms
	} else if h.duration == 0 {
		h.duration = r.durations[id]
	}
	fromMS, toMS := whole(from), whole(to)
	at := r.now().UnixMilli()
	r.enqueueLocked(playEvent{at: at, typ: EventEnd, song: id, duration: h.duration, token: token, container: h.container, start: h.pos, end: fromMS, reason: EndScrubBegin})
	r.enqueueLocked(playEvent{at: at, typ: EventEnd, song: id, duration: h.duration, token: token, container: h.container, start: fromMS, end: toMS, reason: EndScrubEnd})
	h.pos = toMS
}

// Exit reports the app closing with what plays at position.
func (r *Reporter) Exit(id string, position, duration time.Duration) {
	r.End(id, position, EndExited, duration)
}

// Reset forgets the in-progress play, as sign-out or a configuration change
// requires. Queued events already accepted are still delivered.
func (r *Reporter) Reset() {
	r.mu.Lock()
	r.current = told{}
	r.mu.Unlock()
}

func uuidLike() string {
	var b [8]byte
	_, _ = rand.Read(b[:])
	return fmt.Sprintf("%x", b[:])
}

func (r *Reporter) fail(err error) {
	if err != nil && r.onError != nil {
		r.onError(err)
	}
}

// drain posts what was queued, dropping what fails as the web player's does.
func (r *Reporter) drain() {
	for {
		r.mu.Lock()
		if len(r.outbox) == 0 {
			r.sending = false
			for _, c := range r.flushed {
				close(c)
			}
			r.flushed = nil
			r.mu.Unlock()
			return
		}
		e := r.outbox[0]
		r.outbox = r.outbox[1:]
		r.mu.Unlock()
		if err := r.send(e); err != nil {
			r.fail(err)
		}
	}
}

// Flush waits up to d for accepted events to be posted.
func (r *Reporter) Flush(d time.Duration) {
	r.mu.Lock()
	if !r.sending && len(r.outbox) == 0 {
		r.mu.Unlock()
		return
	}
	c := make(chan struct{})
	r.flushed = append(r.flushed, c)
	r.mu.Unlock()
	select {
	case <-c:
	case <-time.After(d):
	}
}

func (r *Reporter) durationOf(ctx context.Context, id string, known int64) int64 {
	if known > 0 {
		return known
	}
	r.mu.Lock()
	known = r.durations[id]
	r.mu.Unlock()
	if known > 0 || r.length == nil {
		return known
	}
	if d := r.length(ctx, id); d > 0 {
		ms := d.Milliseconds()
		r.mu.Lock()
		r.noteDurationLocked(id, ms)
		r.mu.Unlock()
		return ms
	}
	return 0
}

func (r *Reporter) send(e playEvent) error {
	if r.dev == nil {
		return errors.New("activity: no developer token provider")
	}
	ctx := context.Background()
	dev, err := r.dev(ctx)
	if err != nil {
		return err
	}
	storefront := ""
	if r.sf != nil {
		storefront, err = r.sf(ctx)
		if err != nil {
			return err
		}
	}
	e.duration = r.durationOf(ctx, e.song, e.duration)
	_, offset := r.now().Zone()
	body := r.body(e, strings.TrimSpace(dev), storefront, offset)
	payload, err := json.Marshal(map[string]any{"client_id": "JSCLIENT", "event_type": "JSPLAY", "data": []map[string]any{body}})
	if err != nil {
		return err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, r.endpoint, bytes.NewReader(payload))
	if err != nil {
		return err
	}
	req.Header.Set("Authorization", "Bearer "+strings.TrimSpace(dev))
	req.Header.Set("media-user-token", e.token)
	req.Header.Set("Origin", r.webURL)
	req.Header.Set("Referer", r.webURL+"/")
	req.Header.Set("User-Agent", r.agent)
	req.Header.Set("Accept", "application/json")
	req.Header.Set("Content-Type", "application/json")
	res, err := r.client.Do(req)
	if err != nil {
		return err
	}
	defer res.Body.Close()
	_, _ = io.Copy(io.Discard, io.LimitReader(res.Body, 1<<20))
	if res.StatusCode < 200 || res.StatusCode >= 300 {
		return fmt.Errorf("activity service HTTP %d", res.StatusCode)
	}
	return nil
}

func (r *Reporter) body(e playEvent, dev, storefront string, offset int) map[string]any {
	container := e.container.normalized()
	build := strings.TrimSpace(r.build())
	if build == "" {
		build = defaultBuild
	}
	out := map[string]any{
		"build-version":                  "AppleMusic/1.0 macOS/10.15.7 model/MacIntel build/" + build,
		"developer-token":                dev,
		"user-token":                     e.token,
		"user-agent":                     r.agent,
		"event-type":                     e.typ,
		"type":                           itunesStoreContent,
		"media-type":                     0,
		"container-type":                 container.Type,
		"feature-name":                   container.Feature,
		"ids":                            map[string]string{"subscription-adam-id": e.song},
		"media-duration-in-milliseconds": e.duration,
		"persistent-id":                  uuidLike(),
		"play-mode":                      playMode(e.mode),
		"private-enabled":                false,
		"sb-enabled":                     true,
		"siri-initiated":                 false,
		"internal-build":                 false,
		"source-type":                    webApp,
		"store-front":                    storefront,
		"offline":                        false,
		"utc-offset-in-seconds":          offset,
		"start-position-in-milliseconds": e.start,
		"milliseconds-since-play":        max(r.now().UnixMilli()-e.at, 0),
	}
	if len(container.IDs) > 0 {
		out["container-ids"] = container.IDs
	}
	if e.typ == EventStart {
		out["event-reason-hint-type"] = e.hint
	} else {
		out["end-position-in-milliseconds"] = e.end
		out["end-reason-type"] = e.reason
	}
	return out
}

var stationNumber = regexp.MustCompile(`^st\.([0-9]+)$`)

// AlbumContainer is MusicKit's container of an album. Library IDs have one
// letter and a dot; catalog IDs use album-adam-id and the album-page feature.
func AlbumContainer(id string) Container {
	c := Container{Type: ContainerAlbum, IDs: map[string]any{}, Feature: AlbumFeature}
	if len(id) > 2 && id[1] == '.' {
		c.IDs["cloud-album-id"] = id
		c.Feature = DefaultFeature
	} else if id != "" {
		c.IDs["album-adam-id"] = id
	}
	return c.normalized()
}

// PlaylistContainer is MusicKit's container of a playlist. catalogID and
// version are the catalog pairing and version hash of a library playlist,
// where Apple has them.
func PlaylistContainer(id, catalogID, version string) Container {
	c := Container{Type: ContainerPlaylist, IDs: map[string]any{}, Feature: DefaultFeature}
	library := len(id) > 2 && id[1] == '.'
	switch {
	case library && catalogID != "":
		c.IDs["global-playlist-id"] = catalogID
		c.IDs["universal-library-id"] = id
	case library:
		c.IDs["universal-library-id"] = id
	case id != "":
		c.IDs["global-playlist-id"] = id
		c.Feature = PlaylistFeature
	}
	if version != "" {
		c.IDs["playlist-version-hash"] = version
	}
	return c.normalized()
}

// StationContainer is MusicKit's container of a station, including the
// numeric personalized id of st.N stations.
func StationContainer(id string) Container {
	ids := map[string]any{}
	if id != "" {
		ids["station-id"] = id
	}
	if m := stationNumber.FindStringSubmatch(id); m != nil {
		n, _ := strconv.Atoi(m[1])
		ids["station-personalized-id"] = n
	}
	return Container{Type: ContainerRadio, IDs: ids, Feature: DefaultFeature}.normalized()
}
