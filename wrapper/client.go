package wrapper

import (
	"bytes"
	"context"
	"crypto/tls"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"runtime"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

var (
	ErrAuthenticationFailed = errors.New("wrapper authentication failed")
	ErrAlreadyLoggedIn      = errors.New("wrapper account already logged in")
	ErrLoginPending         = errors.New("a wrapper login for this account is already pending")
	ErrLoginSessionNotFound = errors.New("wrapper login session not found")
	ErrLoginSessionBusy     = errors.New("wrapper login session is already being verified")
	ErrLoginTimeout         = errors.New("wrapper login timed out")
	ErrAccountNotFound      = errors.New("wrapper account not found")
	ErrAccountLimit         = errors.New("the wrapper holds its most accounts (10); delete one first")
	ErrWrapperResponse      = errors.New("wrapper returned an unexpected response")
	ErrLoginUnsupported     = errors.New("the wrapper has no login API; log in on the wrapper host")
	ErrCredentialsUnusable  = errors.New("the username or password contains a line break or NUL, or the username a colon")
	ErrInvalidTwoStepCode   = errors.New("invalid two-step code")
	ErrUnavailable          = errors.New("the wrapper is not running")
)

const (
	LoginStatusLoggedIn     = "logged_in"
	LoginStatusNeedsTwoStep = "needs_2fa"
)

const (
	// DefaultTimeout bounds ordinary wrapper HTTP requests.
	DefaultTimeout = 30 * time.Second
	// DefaultLoginTimeout bounds one /login call on wrapper-manager.
	DefaultLoginTimeout = 120 * time.Second

	// DefaultDataLimit bounds concurrent /lyrics, /webplayback, and /license requests.
	DefaultDataLimit = 4
	// DefaultPlaybackLimit bounds concurrent /key and /m3u8 requests in flight.
	// wrapper-lite serializes both behind one mutex; keeping at most 2 in flight
	// prevents queueing inside wrapper-lite's HTTP thread pool.
	DefaultPlaybackLimit = 2
	// DefaultManifestLimit bounds /m3u8 requests and speculative /key prefetches
	// so needed /key calls always retain one playback permit.
	DefaultManifestLimit = 1
	// DefaultConnectionLimit keeps active TCP connections inside wrapper-lite's
	// 8-thread server (4 data + 2 playback + 1 status/token = 7, leaving 1 spare).
	DefaultConnectionLimit = DefaultDataLimit + DefaultPlaybackLimit + 1
	// DefaultIdleConnTimeout closes idle connections well before wrapper-lite's
	// 30-second keep-alive timeout so worker threads return promptly.
	DefaultIdleConnTimeout = 5 * time.Second

	// DefaultTemplateCacheSize bounds in-memory unpinned FairPlay templates (~72 KiB each).
	DefaultTemplateCacheSize = 256

	maxReplyBytes        = 16 << 20
	playbackWaitTimeouts = 10
)

var errPlaybackWait = errors.New("no playback slot became free")

// Config holds the settings needed to construct a [Client].
type Config struct {
	// Address is the wrapper base URL ("http://host:port" or "https://host:port",
	// optionally with a path prefix).
	Address string
	// Token is an optional static Bearer API key. Passing [WithToken] overrides
	// this with a dynamic key reader.
	Token string
	// Timeout bounds one HTTP request (defaults to [DefaultTimeout]).
	Timeout time.Duration
	// LoginTimeout bounds one /login request (defaults to [DefaultLoginTimeout]).
	LoginTimeout time.Duration
	// MaxParallelDecrypts bounds concurrent goroutines inside sample decryption
	// (defaults to runtime.GOMAXPROCS(0)).
	MaxParallelDecrypts int
	// DataLimit bounds concurrent /lyrics, /webplayback, and /license requests
	// (defaults to [DefaultDataLimit]).
	DataLimit int
}

// LoginResult is the outcome of [Client.StartLogin] or [Client.SubmitTwoStepCode].
type LoginResult struct {
	Status  string `json:"status"`
	LoginID string `json:"login_id,omitempty"`
}

// Capabilities reports which FairPlay decryption routes and key formats the
// wrapper supports.
type Capabilities struct {
	Key           bool     `json:"key"`
	DecryptSample bool     `json:"decryptSample"`
	KeyFormats    []string `json:"keyFormats,omitempty"`
}

// Status describes the wrapper state returned by GET /status.
type Status struct {
	Ready          bool          `json:"ready"`
	LoggedIn       bool          `json:"logged_in"`
	Regions        []string      `json:"regions"`
	LoginSupported bool          `json:"login_supported"`
	Instances      []Instance    `json:"instances,omitempty"`
	Capabilities   *Capabilities `json:"capabilities,omitempty"`
	KeyEpoch       uint64        `json:"keyEpoch,omitempty"`
	// Listed reports whether the wrapper sent an explicit instances array
	// (wrapper-manager v2) as opposed to a bare wrapper-lite single account.
	Listed bool   `json:"-"`
	Name   string `json:"name,omitempty"`
}

// Instance is one account entry reported by wrapper-manager's GET /status.
type Instance struct {
	ID           string        `json:"id"`
	Region       string        `json:"region"`
	Name         string        `json:"name"`
	Ready        bool          `json:"ready"`
	Degraded     bool          `json:"degraded,omitempty"`
	KeyEpoch     uint64        `json:"keyEpoch,omitempty"`
	Capabilities *Capabilities `json:"capabilities,omitempty"`
}

// CheckResult is the result of wrapper-manager's POST /check health probe.
type CheckResult struct {
	ID        string `json:"id"`
	LatencyMS int64  `json:"ms"`
}

// LyricsRequestOptions configures GET /lyrics query parameters.
type LyricsRequestOptions struct {
	Language string
	Syllable bool
	Script   string
}

// ReplyError is a non-success response from the wrapper.
type ReplyError struct {
	Endpoint   string
	HTTPStatus int
	Code       int
	Msg        string
}

func (e *ReplyError) Error() string {
	if e.Code == 0 {
		return fmt.Sprintf("wrapper %s: HTTP %d: %s", e.Endpoint, e.HTTPStatus, e.Msg)
	}
	return fmt.Sprintf("wrapper %s: code %d: %s", e.Endpoint, e.Code, e.Msg)
}

func (e *ReplyError) Unwrap() error { return ErrWrapperResponse }

func (e *ReplyError) clientFault() bool {
	status := e.Code
	if status == 0 {
		status = e.HTTPStatus
	}
	return status >= 400 && status < 500
}

// Client talks to one wrapper-lite or wrapper-manager v2 instance. It is safe
// for concurrent use.
type Client struct {
	base          *url.URL
	http          *http.Client
	customHTTP    *http.Client
	timeout       time.Duration
	loginTimeout  time.Duration
	dataLimit     *semaphore
	playbackLimit *semaphore
	manifestLimit *semaphore

	parse        TemplateParser
	customParser bool
	store        TemplateStore
	templates    *templateCache
	samples      *samplePool
	retryDelays  []time.Duration
	cacheSize    int
	tokenSupport atomic.Int32
	// decryptMode caches whether the wrapper requires POST /decrypt-sample:
	// 0 = unknown, 1 = /key templates supported, 2 = /decrypt-sample only.
	decryptMode atomic.Int32
	compactKey  atomic.Bool

	// epochMu guards lastKeyEpoch and instanceEpochs, used to drop cached
	// FairPlay templates when a native-lite backend rotates its playback lease.
	epochMu        sync.Mutex
	lastKeyEpoch   uint64
	instanceEpochs map[string]uint64

	logins     loginBook
	token      func() string
	workersDev bool

	life     context.Context
	shutdown context.CancelFunc
}

// ClientOption customizes a [Client] constructed by [NewClient].
type ClientOption func(*Client)

// WithTemplateParser replaces the default FairPlay template parser
// ([fairplay.ParseTemplate]).
func WithTemplateParser(parse TemplateParser) ClientOption {
	return func(c *Client) {
		c.parse = parse
		c.customParser = true
	}
}

// WithTemplateStore attaches a persistent [TemplateStore] (such as
// [NewDirStore]) behind the in-memory LRU cache so key templates survive
// restarts.
func WithTemplateStore(store TemplateStore) ClientOption {
	return func(c *Client) { c.store = store }
}

// WithTemplateCacheSize sets the in-memory unpinned LRU capacity (defaults to
// [DefaultTemplateCacheSize]).
func WithTemplateCacheSize(size int) ClientOption {
	return func(c *Client) { c.cacheSize = size }
}

// WithRetryDelays overrides the /key retry backoff schedule (defaults to
// 1s, 2s, 4s).
func WithRetryDelays(delays []time.Duration) ClientOption {
	return func(c *Client) { c.retryDelays = append([]time.Duration(nil), delays...) }
}

// WithHTTPClient replaces the underlying HTTP client transport (Bearer auth
// wrapping still applies).
func WithHTTPClient(hc *http.Client) ClientOption {
	return func(c *Client) { c.customHTTP = hc }
}

// NewClient creates a [Client] for cfg.Address without making any network calls.
func NewClient(cfg Config, options ...ClientOption) (*Client, error) {
	base, err := url.Parse(strings.TrimSpace(cfg.Address))
	if err != nil {
		return nil, fmt.Errorf("parse wrapper address %q: %w", cfg.Address, err)
	}
	if (base.Scheme != "http" && base.Scheme != "https") || base.Host == "" {
		return nil, fmt.Errorf("wrapper address %q is not an http:// or https:// URL", cfg.Address)
	}
	timeout := cfg.Timeout
	if timeout <= 0 {
		timeout = DefaultTimeout
	}
	loginTimeout := cfg.LoginTimeout
	if loginTimeout <= 0 {
		loginTimeout = DefaultLoginTimeout
	}
	decrypts := cfg.MaxParallelDecrypts
	if decrypts <= 0 {
		decrypts = runtime.GOMAXPROCS(0)
	}
	dataLimit := cfg.DataLimit
	if dataLimit <= 0 {
		dataLimit = DefaultDataLimit
	}
	connLimit := dataLimit + DefaultPlaybackLimit + 1

	life, shutdown := context.WithCancel(context.Background())
	c := &Client{
		base:          base,
		timeout:       timeout,
		loginTimeout:  loginTimeout,
		dataLimit:     newSemaphore(dataLimit),
		playbackLimit: newSemaphore(DefaultPlaybackLimit),
		manifestLimit: newSemaphore(DefaultManifestLimit),
		parse:         parseFairPlayTemplate,
		cacheSize:     DefaultTemplateCacheSize,
		samples:       newSamplePool(decrypts),
		retryDelays:   append([]time.Duration(nil), defaultKeyRetryDelays...),
		workersDev:    isWorkersDev(base.Hostname()),
		life:          life,
		shutdown:      shutdown,
	}
	if strings.TrimSpace(cfg.Token) != "" {
		static := strings.TrimSpace(cfg.Token)
		c.token = func() string { return static }
	}
	for _, option := range options {
		option(c)
	}
	if c.parse == nil {
		shutdown()
		return nil, errors.New("wrapper: nil template parser")
	}
	if c.cacheSize <= 0 {
		c.cacheSize = DefaultTemplateCacheSize
	}
	c.templates = newTemplateCache(c.cacheSize)

	var baseTransport http.RoundTripper
	if c.customHTTP != nil && c.customHTTP.Transport != nil {
		baseTransport = c.customHTTP.Transport
	} else {
		transport := http.DefaultTransport.(*http.Transport).Clone()
		transport.TLSClientConfig = &tls.Config{MinVersion: tls.VersionTLS12}
		transport.MaxConnsPerHost = connLimit
		transport.MaxIdleConnsPerHost = connLimit
		transport.IdleConnTimeout = DefaultIdleConnTimeout
		baseTransport = transport
	}
	c.http = &http.Client{
		Transport: tokenTransport{token: c.token, next: baseTransport},
	}
	return c, nil
}

// Close cancels background template fetches and closes idle connections.
func (c *Client) Close() error {
	c.shutdown()
	c.http.CloseIdleConnections()
	return nil
}

type envelope struct {
	Code int             `json:"code"`
	Msg  string          `json:"msg"`
	Data json.RawMessage `json:"data"`
}

func (c *Client) call(ctx context.Context, method, endpoint string, query url.Values, body any) (json.RawMessage, error) {
	return c.callWithin(ctx, c.timeout, method, endpoint, query, body)
}

func (c *Client) callWithin(parent context.Context, timeout time.Duration, method, endpoint string, query url.Values, body any) (json.RawMessage, error) {
	ctx, cancel := context.WithTimeout(parent, timeout)
	defer cancel()
	target := c.base.JoinPath(endpoint)
	target.RawQuery = query.Encode()
	var reader io.Reader
	if body != nil {
		raw, err := json.Marshal(body)
		if err != nil {
			return nil, fmt.Errorf("encode wrapper %s body: %w", endpoint, err)
		}
		reader = bytes.NewReader(raw)
	}
	req, err := http.NewRequestWithContext(ctx, method, target.String(), reader)
	if err != nil {
		return nil, fmt.Errorf("build wrapper %s request: %w", endpoint, err)
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := c.http.Do(req)
	if err != nil {
		return nil, c.requestError(parent, endpoint, timeout, err)
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, maxReplyBytes))
	if err != nil {
		return nil, fmt.Errorf("read wrapper %s reply: %w", endpoint, err)
	}
	var env envelope
	if err := json.Unmarshal(raw, &env); err != nil {
		return nil, &ReplyError{Endpoint: endpoint, HTTPStatus: resp.StatusCode, Msg: snippet(raw)}
	}
	if env.Code != 0 || resp.StatusCode != http.StatusOK {
		return nil, &ReplyError{Endpoint: endpoint, HTTPStatus: resp.StatusCode, Code: env.Code, Msg: env.Msg}
	}
	return env.Data, nil
}

func formatRequestError(parent context.Context, endpoint string, timeout time.Duration, err error) error {
	var urlErr *url.Error
	if errors.As(err, &urlErr) {
		err = urlErr.Err
	}
	if errors.Is(err, ErrUnauthorized) {
		return ErrUnauthorized
	}
	if parent.Err() == nil && errors.Is(err, context.DeadlineExceeded) {
		return &timeoutError{endpoint: endpoint, after: timeout, err: err}
	}
	return fmt.Errorf("wrapper %s: %w", endpoint, err)
}

type timeoutError struct {
	endpoint string
	after    time.Duration
	err      error
}

func (e *timeoutError) Error() string {
	return fmt.Sprintf("wrapper %s: no reply within %s", e.endpoint, e.after)
}

func (e *timeoutError) Unwrap() error { return e.err }

func snippet(raw []byte) string {
	const n = 200
	if len(raw) > n {
		return string(raw[:n]) + "..."
	}
	return string(raw)
}

func (c *Client) get(ctx context.Context, endpoint string, query url.Values, out any) error {
	data, err := c.call(ctx, http.MethodGet, endpoint, query, nil)
	if err != nil {
		return err
	}
	if err := json.Unmarshal(data, out); err != nil {
		return fmt.Errorf("%w: wrapper %s data: %v", ErrWrapperResponse, endpoint, err)
	}
	return nil
}

func (c *Client) withPlaybackPermits(ctx context.Context, endpoint string, sems []*semaphore, run func() error) error {
	wait := playbackWaitTimeouts * c.timeout
	waitCtx, cancel := context.WithTimeout(ctx, wait)
	defer cancel()
	for _, sem := range sems {
		release, err := sem.acquire(waitCtx)
		if err != nil {
			return playbackWaitError(ctx, endpoint, wait, err)
		}
		defer release()
	}
	return run()
}

func playbackWaitError(ctx context.Context, endpoint string, wait time.Duration, err error) error {
	if ctx.Err() == nil && errors.Is(err, context.DeadlineExceeded) {
		return fmt.Errorf("wrapper %s: %w within %s", endpoint, errPlaybackWait, wait)
	}
	return err
}

func (c *Client) withPermit(ctx context.Context, limit *semaphore, run func() error) error {
	release, err := limit.acquire(ctx)
	if err != nil {
		return err
	}
	defer release()
	return run()
}

type statusBody struct {
	Regions      []string      `json:"regions"`
	ClientCount  *int          `json:"clientCount"`
	Ready        *bool         `json:"ready"`
	Instances    *[]Instance   `json:"instances"`
	Capabilities *Capabilities `json:"capabilities"`
	KeyEpoch     uint64        `json:"keyEpoch"`
	Name         string        `json:"name"`
}

func (c *Client) fetchStatus(ctx context.Context) (statusBody, error) {
	var body statusBody
	err := c.get(ctx, "/status", nil, &body)
	return body, err
}

// SupportsCompactKey reports whether the wrapper has advertised support for
// compact "aes128cbc" /key templates (via /status capabilities.keyFormats) and
// this client is using the built-in FairPlay parser.
func (c *Client) SupportsCompactKey() bool {
	return !c.customParser && c.compactKey.Load()
}

func (c *Client) recordCapabilities(caps *Capabilities) {
	if caps == nil {
		return
	}
	c.compactKey.Store(slices.Contains(caps.KeyFormats, "aes128cbc"))
	if !caps.Key && caps.DecryptSample {
		c.decryptMode.Store(2)
		return
	}
	c.decryptMode.Store(1)
}

func (c *Client) recordStatusCapabilities(body statusBody) {
	if body.Capabilities != nil {
		c.recordCapabilities(body.Capabilities)
		return
	}
	if body.Instances == nil {
		return
	}
	// Multi-account hubs without a top-level capabilities block may report
	// capabilities per instance; enable compact /key only when every ready
	// instance explicitly advertises "aes128cbc".
	readyWithCaps := 0
	allCompact := true
	for _, inst := range *body.Instances {
		if !inst.Ready {
			continue
		}
		if inst.Capabilities == nil || !slices.Contains(inst.Capabilities.KeyFormats, "aes128cbc") {
			allCompact = false
			break
		}
		readyWithCaps++
	}
	if readyWithCaps > 0 {
		c.compactKey.Store(allCompact)
	}
}

// ClearTemplates drops all cached in-memory FairPlay key templates, including
// the pinned prefetch template, so later decryptions fetch fresh templates from
// the wrapper. Any in-flight fetch started before ClearTemplates will not
// populate the cleared cache when it completes.
func (c *Client) ClearTemplates() {
	if c.templates != nil {
		c.templates.clear()
	}
}

// observeKeyEpochs clears cached FairPlay templates whenever a native-lite
// wrapper (or any managed instance in a multi-account status reply) reports a
// changed non-zero keyEpoch after a lease rotation or restart.
func (c *Client) observeKeyEpochs(body statusBody) {
	changed := false
	c.epochMu.Lock()
	if body.KeyEpoch != 0 {
		if c.lastKeyEpoch != 0 && c.lastKeyEpoch != body.KeyEpoch {
			changed = true
		}
		c.lastKeyEpoch = body.KeyEpoch
	}
	if body.Instances != nil {
		seen := make(map[string]struct{}, len(*body.Instances))
		for _, in := range *body.Instances {
			if in.ID == "" {
				continue
			}
			seen[in.ID] = struct{}{}
			if in.KeyEpoch == 0 {
				continue
			}
			if c.instanceEpochs == nil {
				c.instanceEpochs = make(map[string]uint64, len(*body.Instances))
			}
			if prev := c.instanceEpochs[in.ID]; prev != 0 && prev != in.KeyEpoch {
				changed = true
			}
			c.instanceEpochs[in.ID] = in.KeyEpoch
		}
		for id := range c.instanceEpochs {
			if _, ok := seen[id]; !ok {
				delete(c.instanceEpochs, id)
			}
		}
	}
	c.epochMu.Unlock()
	if changed {
		c.ClearTemplates()
	}
}

// Status queries GET /status and returns connectivity, regions, and account
// instances (for wrapper-manager v2).
func (c *Client) Status(ctx context.Context) (Status, error) {
	body, err := c.fetchStatus(ctx)
	if err != nil {
		return Status{}, err
	}
	c.recordStatusCapabilities(body)
	c.observeKeyEpochs(body)
	status := Status{
		Ready:          true,
		LoggedIn:       len(body.Regions) > 0,
		Regions:        nonNil(body.Regions),
		LoginSupported: body.ClientCount != nil,
		Listed:         body.Instances != nil,
		Capabilities:   body.Capabilities,
		KeyEpoch:       body.KeyEpoch,
		Name:           body.Name,
	}
	if body.Instances != nil {
		status.Instances = []Instance{}
		for _, in := range *body.Instances {
			if in.ID != "" {
				status.Instances = append(status.Instances, in)
			}
		}
	}
	if body.Ready != nil {
		status.Ready = *body.Ready
	}
	return status, nil
}

// Check asks wrapper-manager's POST /check to verify that instanceID can fetch
// a live prefetch key from Apple, returning its round-trip latency.
func (c *Client) Check(ctx context.Context, instanceID string) (CheckResult, error) {
	data, err := c.call(ctx, http.MethodPost, "/check", nil, map[string]string{"id": instanceID})
	if err != nil {
		var reply *ReplyError
		if errors.As(err, &reply) && reply.Msg == msgNoSuchAccount {
			return CheckResult{}, ErrAccountNotFound
		}
		return CheckResult{}, err
	}
	var out CheckResult
	if err := json.Unmarshal(data, &out); err != nil {
		return CheckResult{}, fmt.Errorf("%w: wrapper /check data: %v", ErrWrapperResponse, err)
	}
	return out, nil
}

func nonNil(values []string) []string {
	if values == nil {
		return []string{}
	}
	return values
}
