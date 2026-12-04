package amhelper

import (
	"context"
	"crypto/rand"
	"crypto/sha1"
	"crypto/tls"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"net/url"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/AMDL-Web/amcore-go/fairplay"
	"github.com/AMDL-Web/amcore-go/hls"
	ammp4 "github.com/AMDL-Web/amcore-go/mp4"
	"github.com/AMDL-Web/amcore-go/wrapper"
)

const (
	aheadPriority = 100
	awakeWindow   = 4 * time.Minute
)

// Config configures a running [Server].
type Config struct {
	Wrapper string `json:"wrapper"` // AMDL-Web/wrapper address; empty disables FairPlay/wrapper routes
	Token   string `json:"token"`   // Bearer API key for the wrapper
	Cache   string `json:"cache"`   // Directory for keys/ and tracks.json; empty disables disk cache
	Covers  string `json:"covers"`  // Directory for playlist covers; empty disables /cover
	Uploads string `json:"uploads"` // Directory for uploaded songs; empty keeps only temp files
	Apple   string `json:"apple"`   // Optional test stand-in base URL for Apple CDN / blobstore requests
}

// Server is a running local amhelper HTTP server bound to 127.0.0.1.
type Server struct {
	srv    *http.Server
	inner  *server
	base   string
	secret string
	port   int
	cancel context.CancelFunc
}

// Start starts an amhelper HTTP server on 127.0.0.1:0 under a random 128-bit
// secret path prefix. Call [Server.Close] to shut it down cleanly.
func Start(cfg Config) (*Server, error) {
	ctx, cancel := context.WithCancel(context.Background())

	var store *wrapper.DirStore
	if cfg.Cache != "" {
		store = wrapper.NewDirStore(filepath.Join(cfg.Cache, "keys"), keysKept)
	}
	var wb *wrapperBridge
	if strings.TrimSpace(cfg.Wrapper) != "" {
		var err error
		wb, err = newWrapperBridge(ctx, cfg.Wrapper, cfg.Token, store)
		if err != nil {
			cancel()
			return nil, err
		}
	}

	cdn, err := cdnClient(cfg.Apple)
	if err != nil {
		if wb != nil {
			wb.close()
		}
		cancel()
		return nil, err
	}

	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		if wb != nil {
			wb.close()
		}
		cancel()
		return nil, err
	}

	var secretBytes [16]byte
	if _, err := rand.Read(secretBytes[:]); err != nil {
		_ = ln.Close()
		if wb != nil {
			wb.close()
		}
		cancel()
		return nil, err
	}
	secretHex := hex.EncodeToString(secretBytes[:])
	prefix := "/" + secretHex

	ts := &trackStore{dir: cfg.Cache}
	s := &server{
		ctx:        ctx,
		keyStore:   store,
		trackStore: ts,
		cdn:        cdn,
		covers:     newCovers(cfg.Covers, cdn.Transport),
		uploads:    newUploads(ctx, cfg.Uploads, cdn),
		tracks:     newLRU[cachedTrack](tracksKept),
		prefixes:   newLRU[mediaPrefix](prefixesKept),
		resolving:  map[string]*resolveCall{},
		aac:        newLRU[aacSong](aacKept),
		aacOpened:  map[string]*openedMedia{},
		wvSessions: newLRU[wvEntry](wvMaxActive),
	}
	s.wrapperMu.Lock()
	s.wrapper = wb
	s.wrapperMu.Unlock()

	for k, t := range ts.load() {
		s.tracks.put(k, t)
	}

	mux := http.NewServeMux()
	mux.HandleFunc("GET "+prefix+"/health", s.health)
	mux.HandleFunc("POST "+prefix+"/aac/{id}", s.aacRegister)
	mux.HandleFunc("GET "+prefix+"/aac/{file}", s.aacSongFile)
	mux.HandleFunc("POST "+prefix+"/widevine/challenge", s.widevineChallenge)
	mux.HandleFunc("POST "+prefix+"/widevine/keys", s.widevineKeys)
	mux.HandleFunc("POST "+prefix+"/cover/{name}", s.cover)
	mux.HandleFunc("POST "+prefix+"/upload/{id}", s.uploadRegister)
	mux.HandleFunc("GET "+prefix+"/upload/{file}", s.uploadFile)

	needsWrapper := func(h func(*wrapperBridge, http.ResponseWriter, *http.Request)) http.HandlerFunc {
		return func(rw http.ResponseWriter, r *http.Request) {
			w := s.getWrapper()
			if w == nil {
				reply(rw, http.StatusBadGateway, errorBody{"wrapper", "no wrapper set"})
				return
			}
			h(w, rw, r)
		}
	}
	mux.HandleFunc("GET "+prefix+"/status", needsWrapper(s.status))
	mux.HandleFunc("POST "+prefix+"/wake", needsWrapper(s.wake))
	mux.HandleFunc("GET "+prefix+"/accounts", needsWrapper(s.accountList))
	mux.HandleFunc("GET "+prefix+"/token", needsWrapper(s.token))
	mux.HandleFunc("GET "+prefix+"/find/{id}", needsWrapper(s.findOnly))
	mux.HandleFunc("GET "+prefix+"/prepare/{id}", needsWrapper(s.prepare))
	mux.HandleFunc("GET "+prefix+"/song/{file}", needsWrapper(s.song))

	httpSrv := &http.Server{Handler: mux}
	go func() {
		if err := httpSrv.Serve(ln); !errors.Is(err, http.ErrServerClosed) {
			log.Printf("amhelper: serve: %v", err)
		}
	}()

	tcpAddr := ln.Addr().(*net.TCPAddr)
	return &Server{
		srv:    httpSrv,
		inner:  s,
		base:   "http://" + ln.Addr().String() + prefix,
		secret: secretHex,
		port:   tcpAddr.Port,
		cancel: cancel,
	}, nil
}

// BaseURL returns the secret-prefixed base URL: http://127.0.0.1:<port>/<secret>.
func (s *Server) BaseURL() string { return s.base }

// Base is an alias for [Server.BaseURL] preserving compatibility with Ringo.
func (s *Server) Base() string { return s.base }

// Secret returns the hex-encoded random URL secret.
func (s *Server) Secret() string { return s.secret }

// Port returns the ephemeral localhost TCP port.
func (s *Server) Port() int { return s.port }

// SetWrapper hot-swaps the active AMDL-Web/wrapper endpoint and Bearer token
// at runtime. Passing an empty address disables wrapper-backed routes.
func (s *Server) SetWrapper(address, token string) error {
	var next *wrapperBridge
	if strings.TrimSpace(address) != "" {
		var err error
		next, err = newWrapperBridge(s.inner.ctx, address, token, s.inner.keyStore)
		if err != nil {
			return err
		}
	}
	s.inner.wrapperMu.Lock()
	old := s.inner.wrapper
	s.inner.wrapper = next
	s.inner.wrapperMu.Unlock()
	if old != nil {
		old.close()
	}
	return nil
}

// Close shuts down the HTTP server, cancels all background goroutines, closes
// pre-opened CDN streams, and stops pending cache timers.
func (s *Server) Close() error {
	s.cancel()
	err := s.srv.Close()
	s.inner.trackStore.close()
	s.inner.closeOpened()
	s.inner.uploads.closeAll()
	if w := s.inner.getWrapper(); w != nil {
		w.close()
	}
	return err
}

// wrapperBridge wraps amcore-go/wrapper.Client with Cloudflare wake throttling
// and account selection helpers.
type wrapperBridge struct {
	ctx     context.Context
	client  *wrapper.Client
	baseURL string
	token   string
	store   *wrapper.DirStore
	asked   atomic.Int64
}

func newWrapperBridge(ctx context.Context, address, token string, store *wrapper.DirStore) (*wrapperBridge, error) {
	norm := wrapper.NormalizeAddress(address)
	u, err := url.Parse(norm)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
		return nil, fmt.Errorf("amhelper: invalid wrapper address %q", address)
	}
	opts := []wrapper.ClientOption{
		wrapper.WithTemplateCacheSize(64),
	}
	if strings.TrimSpace(token) != "" {
		opts = append(opts, wrapper.WithStaticToken(token))
	}
	if store != nil {
		opts = append(opts, wrapper.WithTemplateStore(store))
	}
	c, err := wrapper.NewClient(wrapper.Config{Address: norm}, opts...)
	if err != nil {
		return nil, err
	}
	return &wrapperBridge{
		ctx:     ctx,
		client:  c,
		baseURL: norm,
		token:   strings.TrimSpace(token),
		store:   store,
	}, nil
}

func (w *wrapperBridge) close() {
	if w != nil && w.client != nil {
		w.client.Close()
	}
}

func (w *wrapperBridge) noteAsked() {
	w.asked.Store(time.Now().UnixNano())
}

// wake sends an uncached GET /key for PrefetchKeyURI at most once per
// awakeWindow so a sleeping Cloudflare wrapper container warms up while the
// user browses. It never discards an existing cached key if the wake fails.
func (w *wrapperBridge) wake() bool {
	last := w.asked.Load()
	if last != 0 && time.Since(time.Unix(0, last)) < awakeWindow {
		return false
	}
	if !w.asked.CompareAndSwap(last, time.Now().UnixNano()) {
		return false
	}
	go func() {
		ctx, cancel := context.WithTimeout(w.ctx, 2*time.Minute)
		defer cancel()
		if w.client.UsesDecryptSample(ctx) {
			return
		}
		params := url.Values{"adamId": {wrapper.PrefetchAdamID}, "uri": {wrapper.PrefetchKeyURI}}
		if w.client.SupportsCompactKey() {
			params.Set("format", "aes128cbc")
		}
		u := w.baseURL + "/key?" + params.Encode()
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
		if err != nil {
			return
		}
		if w.token != "" {
			req.Header.Set("Authorization", "Bearer "+w.token)
		}
		client := &http.Client{Timeout: 30 * time.Second}
		res, err := client.Do(req)
		if err != nil {
			if ctx.Err() == nil {
				log.Printf("amhelper: wake wrapper: %v", err)
			}
			return
		}
		defer res.Body.Close()
		raw, err := io.ReadAll(io.LimitReader(res.Body, 4<<20))
		if err != nil || res.StatusCode != http.StatusOK {
			return
		}
		var env struct {
			Code int             `json:"code"`
			Data json.RawMessage `json:"data"`
		}
		if json.Unmarshal(raw, &env) != nil || env.Code != 0 || len(env.Data) == 0 {
			return
		}
		if tmpl, err := fairplay.ParseTemplate(env.Data); err == nil && w.store != nil {
			toSave := env.Data
			if compact, ok := tmpl.CompactJSON(); ok {
				toSave = compact
			}
			_ = w.store.Save(wrapper.PrefetchKeyURI, toSave)
		}
	}()
	return true
}

type server struct {
	ctx        context.Context
	wrapperMu  sync.RWMutex
	wrapper    *wrapperBridge
	keyStore   *wrapper.DirStore
	trackStore *trackStore
	cdn        *http.Client
	covers     *covers
	uploads    *uploads

	mu         sync.Mutex
	tracks     *lru[cachedTrack]
	prefixes   *lru[mediaPrefix]
	resolving  map[string]*resolveCall
	aac        *lru[aacSong]
	aacOpened  map[string]*openedMedia
	wvSessions *lru[wvEntry]
}

type resolveCall struct {
	done chan struct{}
	t    Track
	tm   Timings
	err  error
}

type cachedTrack struct {
	t  Track
	at time.Time
}

func (s *server) getWrapper() *wrapperBridge {
	s.wrapperMu.RLock()
	w := s.wrapper
	s.wrapperMu.RUnlock()
	return w
}

func (s *server) base() context.Context {
	if s.ctx == nil {
		return context.Background()
	}
	return s.ctx
}

func (s *server) closeOpened() {
	s.mu.Lock()
	opened := s.aacOpened
	s.aacOpened = map[string]*openedMedia{}
	s.mu.Unlock()
	for _, o := range opened {
		o.close()
	}
}

func (s *server) health(w http.ResponseWriter, _ *http.Request) {
	reply(w, http.StatusOK, map[string]bool{"ok": true})
}

func (s *server) status(wb *wrapperBridge, w http.ResponseWriter, r *http.Request) {
	st, err := wb.client.Status(r.Context())
	if err != nil {
		fail(w, err)
		return
	}
	regions := st.Regions
	if regions == nil {
		regions = []string{}
	}
	reply(w, http.StatusOK, struct {
		Ready   bool     `json:"ready"`
		Regions []string `json:"regions"`
	}{Ready: st.Ready, Regions: regions})
}

func (s *server) wake(wb *wrapperBridge, w http.ResponseWriter, _ *http.Request) {
	reply(w, http.StatusOK, map[string]bool{"woke": wb.wake()})
}

func (s *server) accountList(wb *wrapperBridge, w http.ResponseWriter, r *http.Request) {
	res, err := wb.client.Accounts(r.Context())
	if err != nil {
		fail(w, err)
		return
	}
	type account struct {
		ID     string `json:"id,omitempty"`
		Region string `json:"region"`
		Name   string `json:"name,omitempty"`
	}
	out := []account{}
	if res.TokenSupported {
		for _, a := range res.Accounts {
			out = append(out, account{ID: a.ID, Region: strings.ToLower(a.Region), Name: a.Name})
		}
	}
	reply(w, http.StatusOK, map[string]any{"accounts": out})
}

var errAccount = errors.New("account")
var errWrapper = errors.New("wrapper")

type tokenResponse struct {
	Token    string `json:"token"`
	Region   string `json:"region"`
	Next     int64  `json:"next"`
	Account  string `json:"account"`
	Instance string `json:"instance,omitempty"`
}

func (s *server) token(wb *wrapperBridge, w http.ResponseWriter, r *http.Request) {
	named := r.URL.Query().Get("account")
	st, err := wb.client.Status(r.Context())
	if err != nil {
		fail(w, err)
		return
	}
	accounts := statusAccounts(st)
	inst, ok := pickAccount(accounts, named)
	if !ok {
		fail(w, fmt.Errorf("%w: the wrapper holds no account %q; it holds %s", errAccount, named, describeAccounts(accounts)))
		return
	}
	if !inst.Ready {
		fail(w, fmt.Errorf("%w: the wrapper's account %s isn't ready", errAccount, accountLabel(inst)))
		return
	}
	var q wrapper.TokenQuery
	if inst.ID != "" {
		q.Instance = inst.ID
	}
	tok, err := wb.client.Token(r.Context(), q)
	if err != nil {
		if errors.Is(err, wrapper.ErrTokenUnsupported) {
			fail(w, fmt.Errorf("%w: this wrapper does not support /token", errWrapper))
			return
		}
		fail(w, err)
		return
	}
	reply(w, http.StatusOK, tokenResponse{
		Token:    tok.MusicToken,
		Region:   tok.Region,
		Next:     tok.NextRefreshAt,
		Account:  accountLabel(inst),
		Instance: inst.ID,
	})
}

func statusAccounts(st wrapper.Status) []wrapper.Instance {
	if st.Listed {
		return st.Instances
	}
	if len(st.Regions) == 0 {
		return nil
	}
	return []wrapper.Instance{{Region: st.Regions[0], Name: st.Name, Ready: st.Ready}}
}

// instanceID mirrors wrapper-manager's deterministic UUID v5 (nil namespace)
// so callers can address legacy accounts by Apple ID even before Name was stored.
func instanceID(username string) string {
	h := sha1.New()
	h.Write(make([]byte, 16))
	h.Write([]byte(username))
	b := h.Sum(nil)[:16]
	b[6] = b[6]&0x0f | 0x50
	b[8] = b[8]&0x3f | 0x80
	s := hex.EncodeToString(b)
	return s[:8] + "-" + s[8:12] + "-" + s[12:16] + "-" + s[16:20] + "-" + s[20:]
}

func pickAccount(accounts []wrapper.Instance, named string) (wrapper.Instance, bool) {
	named = strings.TrimSpace(named)
	if named == "" {
		for _, a := range accounts {
			if a.Ready {
				return a, true
			}
		}
		return wrapper.Instance{}, false
	}
	id := instanceID(named)
	for _, a := range accounts {
		if (a.ID != "" && (strings.EqualFold(a.ID, named) || a.ID == id)) ||
			(a.Name != "" && strings.EqualFold(a.Name, named)) {
			return a, true
		}
	}
	for _, a := range accounts {
		if a.Ready && strings.EqualFold(a.Region, named) {
			return a, true
		}
	}
	return wrapper.Instance{}, false
}

func accountLabel(a wrapper.Instance) string {
	if a.Name != "" {
		return a.Name
	}
	return strings.ToUpper(a.Region)
}

func describeAccounts(accounts []wrapper.Instance) string {
	if len(accounts) == 0 {
		return "none"
	}
	parts := make([]string, 0, len(accounts))
	for _, a := range accounts {
		s := accountLabel(a)
		if a.Name != "" {
			s += " (" + strings.ToUpper(a.Region) + ")"
		}
		if !a.Ready {
			s += ", not ready"
		}
		parts = append(parts, s)
	}
	return strings.Join(parts, "; ")
}

type trackRequest struct {
	id               string
	ahead            bool
	master           string
	device           bool
	hlsCodec         string
	maxRate, maxBits int
}

func parseTrackRequest(r *http.Request, id string) (trackRequest, error) {
	q := r.URL.Query()
	hlsCodec, ok := normalizeKind(q.Get("kind"))
	req := trackRequest{
		id:       id,
		master:   q.Get("master"),
		device:   q.Get("device") == "1",
		ahead:    q.Get("ahead") == "1",
		hlsCodec: hlsCodec,
	}
	req.maxRate, _ = strconv.Atoi(q.Get("maxRate"))
	req.maxBits, _ = strconv.Atoi(q.Get("maxBits"))
	if !catalogID(id) {
		return req, errors.New("not a catalog ID")
	}
	if !ok {
		return req, errors.New("not a kind of audio")
	}
	if req.master != "" && !appleURL(req.master) {
		return req, errors.New("not one of Apple's playlists")
	}
	return req, nil
}

func (r trackRequest) cacheKey() string {
	key := fmt.Sprintf("%s/%d/%d/%t", r.id, r.maxRate, r.maxBits, r.device || r.master == "")
	if r.hlsCodec != hls.CodecALAC {
		key += "/" + r.hlsCodec
	}
	return key
}

func (s *server) requestContext(r *http.Request, req trackRequest) context.Context {
	if req.ahead {
		return wrapper.WithPriority(r.Context(), aheadPriority)
	}
	return r.Context()
}

func (s *server) resolve(ctx context.Context, wb *wrapperBridge, req trackRequest, tm *Timings, warm bool) (Track, error) {
	cacheKey := req.cacheKey()
	s.mu.Lock()
	if c, ok := s.tracks.get(cacheKey); ok && time.Since(c.at) < trackTTL {
		s.mu.Unlock()
		tm.Source = "cache"
		return c.t, nil
	}
	call, ok := s.resolving[cacheKey]
	if !ok {
		call = &resolveCall{done: make(chan struct{})}
		s.resolving[cacheKey] = call
		go func() {
			// Detached from individual request cancellation, but bound to server shutdown.
			base := s.base()
			if req.ahead {
				base = wrapper.WithPriority(base, aheadPriority)
			}
			c, cancel := context.WithTimeout(base, time.Minute)
			defer cancel()
			call.t, call.err = s.find(c, wb, req, &call.tm, warm)
			s.mu.Lock()
			delete(s.resolving, cacheKey)
			if call.err == nil {
				s.tracks.put(cacheKey, cachedTrack{t: call.t, at: time.Now()})
				s.trackStore.save(s.allTracks)
			}
			s.mu.Unlock()
			close(call.done)
		}()
	}
	s.mu.Unlock()
	select {
	case <-call.done:
		*tm = call.tm
		return call.t, call.err
	case <-ctx.Done():
		return Track{}, ctx.Err()
	}
}

func (s *server) allTracks() map[string]cachedTrack {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.tracks.all()
}

func (s *server) forgetTrack(req trackRequest) {
	s.mu.Lock()
	if c, ok := s.tracks.get(req.cacheKey()); ok && c.t.MediaURL != "" {
		s.prefixes.remove(c.t.MediaURL)
	}
	s.tracks.remove(req.cacheKey())
	s.mu.Unlock()
	s.trackStore.save(s.allTracks)
}

func (s *server) find(ctx context.Context, wb *wrapperBridge, req trackRequest, tm *Timings, warm bool) (Track, error) {
	master, source := req.master, "catalog"
	if req.device || master == "" {
		start := time.Now()
		wb.noteAsked()
		m, err := wb.client.M3U8(ctx, req.id)
		tm.M3U8 = time.Since(start).Milliseconds()
		switch {
		case err == nil:
			master, source = m, "wrapper"
		case master == "" || ctx.Err() != nil:
			return Track{}, err
		default:
			log.Printf("amhelper: song %s: wrapper /m3u8 failed (%v); falling back to catalog playlist", req.id, err)
		}
	}
	tm.Source = source
	var onKeys func([]string)
	var onPrefix func(string, mediaPrefix)
	if warm {
		if !wb.client.UsesDecryptSample(ctx) {
			onKeys = func(uris []string) {
				copied := append([]string(nil), uris...)
				go func() {
					base := s.base()
					if req.ahead {
						base = wrapper.WithPriority(base, aheadPriority)
					}
					c, cancel := context.WithTimeout(base, time.Minute)
					defer cancel()
					wb.noteAsked()
					_, _ = fetchKeys(c, wb, req.id, copied)
				}()
			}
		}
		onPrefix = func(mediaURL string, p mediaPrefix) {
			s.mu.Lock()
			s.prefixes.put(mediaURL, p)
			s.mu.Unlock()
		}
	}
	return resolveTrack(ctx, s.cdn, master, req.hlsCodec, req.maxRate, req.maxBits, tm, onKeys, onPrefix)
}

func (s *server) findOnly(wb *wrapperBridge, w http.ResponseWriter, r *http.Request) {
	req, err := parseTrackRequest(r, r.PathValue("id"))
	if err != nil {
		reply(w, http.StatusBadRequest, errorBody{"badRequest", err.Error()})
		return
	}
	var tm Timings
	t, err := s.resolve(s.requestContext(r, req), wb, req, &tm, false)
	if err != nil {
		fail(w, err)
		return
	}
	reply(w, http.StatusOK, struct {
		Track
		Timings Timings `json:"timings"`
	}{t, tm})
}

func (s *server) prepare(wb *wrapperBridge, w http.ResponseWriter, r *http.Request) {
	req, err := parseTrackRequest(r, r.PathValue("id"))
	if err != nil {
		reply(w, http.StatusBadRequest, errorBody{"badRequest", err.Error()})
		return
	}
	ctx := s.requestContext(r, req)
	var tm Timings
	useSampleAPI := wb.client.UsesDecryptSample(ctx)
	if !useSampleAPI {
		// Warm the global prefetch key in parallel while resolving playlists; bound to s.base().
		go func() {
			c, cancel := context.WithTimeout(s.base(), time.Minute)
			defer cancel()
			_, _ = wb.client.Key(c, wrapper.PrefetchAdamID, wrapper.PrefetchKeyURI)
		}()
	}
	t, err := s.resolve(ctx, wb, req, &tm, true)
	if err != nil {
		fail(w, err)
		return
	}
	start := time.Now()
	wb.noteAsked()
	if !useSampleAPI {
		if _, err := fetchKeys(ctx, wb, req.id, t.Keys); err != nil {
			fail(w, err)
			return
		}
	}
	tm.Keys = time.Since(start).Milliseconds()
	log.Printf("amhelper: prepare %s%s: %s (%s); m3u8 %dms, master %dms, media %dms, head %dms, keys %dms",
		req.id, map[bool]string{true: " (ahead)"}[req.ahead], t.describe(), tm.Source, tm.M3U8, tm.Master, tm.Media, tm.Head, tm.Keys)
	reply(w, http.StatusOK, struct {
		Track
		Timings Timings `json:"timings"`
	}{t, tm})
}

func fetchKeys(ctx context.Context, wb *wrapperBridge, adamID string, uris []string) ([]wrapper.SampleDecrypter, error) {
	keys := make([]wrapper.SampleDecrypter, len(uris))
	errs := make([]error, len(uris))
	var wg sync.WaitGroup
	for i, uri := range uris {
		wg.Add(1)
		go func(idx int, keyURI string) {
			defer wg.Done()
			keys[idx], errs[idx] = wb.client.Key(ctx, adamID, keyURI)
		}(i, uri)
	}
	wg.Wait()
	return keys, errors.Join(errs...)
}

func (s *server) song(wb *wrapperBridge, w http.ResponseWriter, r *http.Request) {
	start := time.Now()
	id, ok := strings.CutSuffix(r.PathValue("file"), ".m4a")
	req, err := parseTrackRequest(r, id)
	if err != nil || !ok {
		reply(w, http.StatusBadRequest, errorBody{"badRequest", "not a song"})
		return
	}
	ctx := s.requestContext(r, req)
	var t Track
	var keys []wrapper.SampleDecrypter
	var ready time.Duration
	var body io.ReadCloser
	useSampleAPI := wb.client.UsesDecryptSample(ctx)

	for attempt := 0; ; attempt++ {
		var tm Timings
		t, err = s.resolve(ctx, wb, req, &tm, true)
		if err != nil {
			fail(w, err)
			return
		}
		wb.noteAsked()
		if !useSampleAPI {
			keys, err = fetchKeys(ctx, wb, id, t.Keys)
			if err != nil {
				fail(w, err)
				return
			}
		}
		ready = time.Since(start)
		var prefix *mediaPrefix
		if attempt == 0 {
			s.mu.Lock()
			if p, ok := s.prefixes.get(t.MediaURL); ok && time.Since(p.at) < mediaPrefixTTL {
				cp := p
				prefix = &cp
			}
			s.mu.Unlock()
		}
		var status int
		body, status, err = openSongMediaWithPrefix(ctx, s.cdn, t.MediaURL, id, prefix)
		if err == nil {
			break
		}
		if status == 0 || tm.Source != "cache" || attempt > 0 {
			fail(w, err)
			return
		}
		log.Printf("amhelper: song %s: cached media URL expired (HTTP %d); re-resolving", id, status)
		s.forgetTrack(req)
	}
	defer body.Close()

	w.Header().Set("Content-Type", "audio/mp4")
	w.Header().Set("X-Sample-Rate", strconv.Itoa(t.SampleRate))
	w.Header().Set("X-Bit-Depth", strconv.Itoa(t.BitDepth))
	w.WriteHeader(http.StatusOK)
	flusher, _ := w.(http.Flusher)
	headers := time.Since(start)
	var firstAudio time.Duration

	err = ammp4.DecryptStream(
		ctx,
		body,
		w,
		func(desc int, fresh bool) (ammp4.SampleDecrypter, error) {
			i := desc - 1
			if useSampleAPI {
				if i < 0 || i >= len(t.Keys) {
					i = 0
				}
				if len(t.Keys) == 0 {
					return nil, errors.New("amhelper: track has no key URIs")
				}
				keyURI := t.Keys[i]
				return ammp4.SampleDecrypterFunc(func(sample []byte, _ ammp4.SampleEncryption) error {
					wb.noteAsked()
					plain, derr := wb.client.DecryptSample(ctx, id, keyURI, sample)
					if derr != nil {
						return derr
					}
					copy(sample, plain)
					return nil
				}), nil
			}
			if i < 0 || i >= len(keys) {
				i = 0
			}
			if fresh {
				wb.client.InvalidateKey(t.Keys[i])
				wb.noteAsked()
				k, kerr := wb.client.Key(ctx, id, t.Keys[i])
				if kerr != nil {
					return nil, kerr
				}
				keys[i] = k
			}
			return ammp4.NewFairPlayDecrypter(keys[i])
		},
		ammp4.StreamOptions{
			Mode:            ammp4.OutputRefragment,
			DurationSeconds: t.Seconds,
			Check:           ammp4.PlausibilityChecker(t.Codec),
			OnFlush: func() {
				if flusher != nil {
					flusher.Flush()
				}
				if firstAudio == 0 && time.Since(start) > headers {
					firstAudio = time.Since(start)
				}
			},
		},
	)
	if err != nil && ctx.Err() == nil {
		log.Printf("amhelper: song %s: %v", id, err)
		panic(http.ErrAbortHandler)
	}
	if err == nil {
		ms := func(d time.Duration) int64 { return d.Milliseconds() }
		log.Printf("amhelper: song %s: %s; keys %dms, headers %dms, first audio %dms, total %dms",
			id, t.describe(), ms(ready), ms(headers), ms(firstAudio), ms(time.Since(start)))
	}
}

func appleURL(raw string) bool {
	u, err := url.Parse(raw)
	return err == nil && u.Scheme == "https" && (u.Hostname() == "apple.com" || strings.HasSuffix(u.Hostname(), ".apple.com"))
}

func cdnClient(stand string) (*http.Client, error) {
	// Use HTTP/1.1 with explicit ALPN so parallel Range workers open
	// independent TCP flows to Apple's CDN instead of multiplexing behind one
	// HTTP/2 TCP congestion window. Apple's CDN closes TLS handshakes that
	// omit ALPN when HTTP/2 is disabled, so NextProtos must advertise http/1.1.
	tr := http.DefaultTransport.(*http.Transport).Clone()
	tr.MaxIdleConnsPerHost = 8
	tr.ForceAttemptHTTP2 = false
	tr.TLSNextProto = make(map[string]func(string, *tls.Conn) http.RoundTripper)
	tr.TLSClientConfig = &tls.Config{NextProtos: []string{"http/1.1"}}
	if stand == "" {
		return &http.Client{Transport: tr}, nil
	}
	base, err := url.Parse(stand)
	if err != nil || base.Host == "" {
		return nil, fmt.Errorf("amhelper: invalid Config.Apple URL %q", stand)
	}
	return &http.Client{Transport: standInTransport{base: base, next: tr}}, nil
}

type standInTransport struct {
	base *url.URL
	next http.RoundTripper
}

func (t standInTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	if appleURL(r.URL.String()) {
		r = r.Clone(r.Context())
		r.URL.Scheme, r.URL.Host, r.Host = t.base.Scheme, t.base.Host, ""
	}
	return t.next.RoundTrip(r)
}

func catalogID(id string) bool {
	if id == "" || len(id) > 20 {
		return false
	}
	for _, c := range id {
		if c < '0' || c > '9' {
			return false
		}
	}
	return true
}

type errorBody struct {
	Code    string `json:"code"`
	Message string `json:"message"`
}

func fail(w http.ResponseWriter, err error) {
	var re *wrapper.ReplyError
	switch {
	case errors.Is(err, errAccount):
		reply(w, http.StatusNotFound, errorBody{"account", strings.TrimPrefix(err.Error(), errAccount.Error()+": ")})
	case errors.Is(err, errNoAudio), errors.Is(err, hls.ErrCodecNotFound):
		reply(w, http.StatusNotFound, errorBody{"noAudio", err.Error()})
	case errors.Is(err, errWrapper), errors.Is(err, wrapper.ErrUnauthorized), errors.Is(err, wrapper.ErrTokenUnsupported), errors.Is(err, wrapper.ErrNoToken), errors.As(err, &re):
		reply(w, http.StatusBadGateway, errorBody{"wrapper", err.Error()})
	default:
		reply(w, http.StatusBadGateway, errorBody{"failed", err.Error()})
	}
}

func reply(w http.ResponseWriter, status int, body any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(body)
}
