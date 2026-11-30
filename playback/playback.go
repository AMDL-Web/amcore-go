// Package playback resolves an Apple Music song and quality into the local
// stream a player opens. It is the shared stream-resolution layer used by
// desktop apps and plugin helpers: Apple WebPlayback and Widevine AAC-LC,
// FairPlay HLS through a wrapper-backed amhelper, and uploaded library songs.
package playback

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/AMDL-Web/amcore-go/amhelper"
	"github.com/AMDL-Web/amcore-go/ampapi"
)

// Kind is how a song is identified to Apple Music.
type Kind string

const (
	// KindCatalog is a catalog song ID (the salable Adam ID).
	KindCatalog Kind = "catalog"
	// KindLibrary is a library song that Apple can still play as a catalog
	// song. The current apps identify uploads separately; a library ID whose
	// catalog pairing is unknown falls back to the upload path.
	KindLibrary Kind = "library"
	// KindUpload is a library song uploaded or matched as an unencrypted M4A,
	// identified by its universalLibraryId.
	KindUpload Kind = "upload"
)

// Request is one stream-resolution request. Quality is either an Apple Music
// level ("efficient", "high", "lossless", "hires"), one of the plugin's
// combined Dolby Atmos qualities ("atmos-headphones", "atmos-speakers"), or
// Ringo's level+atmos form ("hires+headphones"). Ahead marks speculative work
// so wrapper-backed preparation may yield to playback the listener started.
type Request struct {
	ID      string
	Kind    Kind
	Quality string
	Ahead   bool
}

// Stream is everything a player needs to open a resolved track. URL is
// normally amhelper's loopback URL. Headers is nil for those URLs; it is
// retained for players and tests that open a direct stream.
type Stream struct {
	URL        string
	Headers    http.Header
	Type       string
	Duration   time.Duration
	Codec      string
	SampleRate int
	BitDepth   int
	BitRate    int
	// Atmos says the stream is one of the stereo Dolby Atmos renderings.
	Atmos bool
	// Quality is the quality actually supplied: the Atmos quality, the
	// requested FairPlay level, or "high" after AAC fallback.
	Quality string
	// NoAtmos says the catalog positively says the song has no Dolby Atmos
	// version while Atmos playback was requested.
	NoAtmos  bool
	Size     int64
	Loudness *amhelper.Loudness
}

// Endpoint is the active wrapper endpoint. URL need not be examined by the
// resolver; asking the provider has the side effect of starting a local
// wrapper when the app uses one.
type Endpoint struct {
	URL  string
	Key  string
	Mode string
}

// MediaUserTokenFunc returns the current media-user-token. When refresh is
// true, the app first tries to replace a refused token (for example by asking
// a wrapper-manager again). Returning an empty token means signed out.
type MediaUserTokenFunc func(ctx context.Context, refresh bool) (string, error)

// StorefrontFunc returns the account storefront, or "" to ask Apple.
type StorefrontFunc func(ctx context.Context) (string, error)

// EndpointFunc returns the active wrapper endpoint. It should return an error
// wrapping ErrNoWrapper when no wrapper is configured or supported. Other
// errors already carrying a playback code are passed on; transient wrapper
// errors normally fall back to AAC.
type EndpointFunc func(ctx context.Context) (Endpoint, error)

// HelperBaseFunc returns the embedded amhelper server's secret-prefixed
// loopback base URL, starting it if necessary.
type HelperBaseFunc func(ctx context.Context) (string, error)

// Config configures a Resolver.
type Config struct {
	HTTPClient *http.Client

	// API may be a preconfigured ampapi client (useful in tests). Otherwise
	// APIConfig is used; playback fills in its HTTP client and developer-token
	// provider when those fields are empty.
	API       *ampapi.Client
	APIConfig ampapi.Config

	DeveloperTokenProvider ampapi.DeveloperTokenProvider
	MediaUserToken         MediaUserTokenFunc
	Storefront             StorefrontFunc
	WrapperEndpoint        EndpointFunc
	HelperBase             HelperBaseFunc

	// CacheDir persists AAC keys, catalog audio traits, and negative FairPlay
	// results. Empty keeps them for the process only.
	CacheDir string
}

// Error is a typed stream-resolution failure. Code is one of the interface
// codes the apps already understand: signIn, setup, unavailable, unsupported,
// or internal. Region distinguishes failureType 3076/3077 from other
// unavailability without making the text part of the API.
type Error struct {
	Op      string
	Code    string
	Message string
	Err     error
	Region  bool
}

func (e *Error) Error() string {
	msg := strings.TrimSpace(e.Message)
	if msg == "" && e.Err != nil {
		msg = e.Err.Error()
	}
	if msg == "" {
		msg = e.Code
	}
	if e.Op == "" {
		return msg
	}
	return e.Op + ": " + msg
}

func (e *Error) Unwrap() error { return e.Err }

func errorf(op, code string, err error, format string, args ...any) error {
	if format != "" {
		if err == nil {
			err = fmt.Errorf(format, args...)
		} else {
			err = fmt.Errorf(format+": %w", append(args, err)...)
		}
	} else if err == nil {
		err = errors.New("failed")
	}
	return &Error{Op: op, Code: code, Err: err}
}

func wrapError(op string, err error) error {
	if err == nil {
		return nil
	}
	var pe *Error
	if errors.As(err, &pe) {
		if pe.Op == "" {
			pe.Op = op
		}
		return pe
	}
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return err
	}
	var apiErr ampapi.PlaybackError
	if errors.As(err, &apiErr) {
		switch {
		case apiErr.UserTokenRejected():
			return &Error{Op: op, Code: "signIn", Message: "Apple Music didn't accept the sign-in", Err: err}
		case apiErr.UnavailableInRegion():
			return &Error{Op: op, Code: "unavailable", Message: "this song isn't available in your country or region", Err: err, Region: true}
		default:
			return &Error{Op: op, Code: "unavailable", Err: err}
		}
	}
	if ampapi.IsNotFound(err) {
		return &Error{Op: op, Code: "unavailable", Err: err}
	}
	return &Error{Op: op, Code: "unavailable", Err: err}
}

// CodeOf returns the typed playback code of err, or "" for an untyped error.
func CodeOf(err error) string {
	var pe *Error
	if errors.As(err, &pe) {
		return pe.Code
	}
	return ""
}

// InRegionError reports whether err is Apple's regional-unavailability answer.
func InRegionError(err error) bool {
	var pe *Error
	return errors.As(err, &pe) && pe.Region
}

// ErrNoWrapper says no wrapper is configured or available. Endpoint providers
// wrap or return it; the resolver then chooses AAC without treating it as a failure.
var ErrNoWrapper = errors.New("no wrapper configured")

// NoWrapper reports whether err means playback should skip FairPlay and use AAC.
func NoWrapper(err error) bool { return errors.Is(err, ErrNoWrapper) }

type state struct {
	AAC           map[string]aacEntry   `json:"aac,omitempty"`
	AACOrder      []string              `json:"aacOrder,omitempty"`
	Widevine      map[string]string     `json:"widevine,omitempty"`
	WidevineOrder []string              `json:"widevineOrder,omitempty"`
	Audio         map[string]audioEntry `json:"audio,omitempty"`
	NoAudio       map[string]int64      `json:"noAudio,omitempty"`
}

type aacEntry struct {
	Media   string  `json:"media"`
	Key     string  `json:"key"`
	Seconds float64 `json:"seconds,omitempty"`
}

type audioEntry struct {
	Lossless bool   `json:"lossless"`
	HiRes    bool   `json:"hiRes"`
	Atmos    bool   `json:"atmos"`
	Master   string `json:"master,omitempty"`
	At       int64  `json:"at"`
}

type prepareCall struct {
	done chan struct{}
	plan *streamPlan
	err  error
}

// Resolver resolves songs to local playable streams. It is safe for
// concurrent use; duplicate concurrent resolution of the same request is
// single-flighted.
type Resolver struct {
	http           *http.Client
	api            *ampapi.Client
	mediaUserToken MediaUserTokenFunc
	storefront     StorefrontFunc
	wrapper        EndpointFunc
	helperBase     HelperBaseFunc
	cacheDir       string

	mu        sync.Mutex
	state     state
	calls     map[string]*prepareCall
	prepared  map[string]bool
	plans     map[string]*streamPlan
	statePath string
}

// New returns a resolver. MediaUserToken and HelperBase are required.
func New(cfg Config) (*Resolver, error) {
	if cfg.MediaUserToken == nil {
		return nil, errors.New("playback: MediaUserToken provider is required")
	}
	if cfg.HelperBase == nil {
		return nil, errors.New("playback: HelperBase provider is required")
	}
	hc := cfg.HTTPClient
	if hc == nil {
		hc = &http.Client{Timeout: 60 * time.Second}
	}
	api := cfg.API
	if api == nil {
		acfg := cfg.APIConfig
		if acfg.HTTPClient == nil {
			acfg.HTTPClient = hc
		}
		if acfg.DeveloperTokenProvider == nil {
			acfg.DeveloperTokenProvider = cfg.DeveloperTokenProvider
		}
		api = ampapi.NewClient(acfg)
	}
	r := &Resolver{
		http:           hc,
		api:            api,
		mediaUserToken: cfg.MediaUserToken,
		storefront:     cfg.Storefront,
		wrapper:        cfg.WrapperEndpoint,
		helperBase:     cfg.HelperBase,
		cacheDir:       cfg.CacheDir,
		state: state{
			AAC:     map[string]aacEntry{},
			Audio:   map[string]audioEntry{},
			NoAudio: map[string]int64{},
		},
		calls:    map[string]*prepareCall{},
		prepared: map[string]bool{},
		plans:    map[string]*streamPlan{},
	}
	r.loadState()
	return r, nil
}

func requestKey(req Request) string {
	return string(req.Kind) + "|" + req.ID + "|" + strings.ToLower(strings.TrimSpace(req.Quality))
}

// PreparedOrPreparing reports whether a request was resolved successfully in
// this process (or its AAC half is in the persistent cache), or is being
// resolved now. Apps use it only to pace speculative warming.
func (r *Resolver) PreparedOrPreparing(req Request) bool {
	key := requestKey(req)
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.prepared[key] || r.calls[key] != nil {
		return true
	}
	if req.Kind != KindUpload {
		_, ok := r.state.AAC[req.ID]
		return ok
	}
	return false
}

// Warm resolves what can be reused later without handing a fresh upload or AAC
// media registration to amhelper. For FairPlay it performs the same playlist
// and key preparation as Resolve; for AAC it obtains and caches the WebPlayback
// key. It is the right primitive for browse-ahead warming.
func (r *Resolver) Warm(ctx context.Context, req Request) error {
	_, err := r.prepare(ctx, req, false)
	return err
}

// Resolve resolves req and registers the chosen media with amhelper as needed,
// returning the local stream a player opens.
func (r *Resolver) Resolve(ctx context.Context, req Request) (*Stream, error) {
	plan, err := r.prepare(ctx, req, false)
	if err != nil {
		return nil, err
	}
	st, err := r.materialize(ctx, plan)
	if err == nil {
		return st, nil
	}
	// A persistent AAC key can outlive Apple's media URL. amhelper reports that
	// case with code "media"; forget the entry, resolve once more, and retry.
	if plan.kind == planAAC && helperErrorCode(err) == "media" {
		r.forgetAAC(req.ID)
		plan, err = r.prepare(ctx, req, true)
		if err != nil {
			return nil, err
		}
		return r.materialize(ctx, plan)
	}
	return nil, err
}

func (r *Resolver) prepare(ctx context.Context, req Request, force bool) (*streamPlan, error) {
	normalizeRequest(&req)
	if err := validateRequest(req); err != nil {
		return nil, err
	}
	if force {
		return r.executePrepare(ctx, req)
	}
	key := requestKey(req)
	r.mu.Lock()
	if plan := r.plans[key]; plan != nil {
		r.mu.Unlock()
		return plan, nil
	}
	if call := r.calls[key]; call != nil {
		r.mu.Unlock()
		select {
		case <-call.done:
			return call.plan, call.err
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
	call := &prepareCall{done: make(chan struct{})}
	r.calls[key] = call
	r.mu.Unlock()

	call.plan, call.err = r.executePrepare(ctx, req)

	r.mu.Lock()
	delete(r.calls, key)
	if call.err == nil {
		r.prepared[key] = true
		r.plans[key] = call.plan
	}
	r.mu.Unlock()
	close(call.done)
	return call.plan, call.err
}

func normalizeRequest(req *Request) {
	req.ID = strings.TrimSpace(req.ID)
	if req.Kind == "" {
		if strings.HasPrefix(req.ID, "i.") {
			req.Kind = KindUpload
		} else {
			req.Kind = KindCatalog
		}
	}
	req.Quality = strings.ToLower(strings.TrimSpace(req.Quality))
	if req.Quality == "" {
		req.Quality = "high"
	}
}

func validateRequest(req Request) error {
	if req.ID == "" {
		return errorf("resolve", "unavailable", nil, "track id is required")
	}
	switch req.Kind {
	case KindCatalog, KindLibrary, KindUpload:
		return nil
	default:
		return errorf("resolve", "unsupported", nil, "unsupported track kind %q", req.Kind)
	}
}
