package wrapperhost

import (
	"bytes"
	"context"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math/rand/v2"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"
)

// DefaultMaxAccounts is the default cap on simultaneously managed Apple Music
// accounts in a NativeHub.
const DefaultMaxAccounts = 10

const (
	hubPrefetchKeyURI        = "skd://itunes.apple.com/P000000000/s1/e1"
	hubSlotWait              = 15 * time.Second
	hubUpstreamLimit         = 30 * time.Second
	hubRequestBudget         = 45 * time.Second
	hubMaxLiteReply          = 64 << 20
	hubDefaultReadyTimeout   = 60 * time.Second
	hubDefaultRestartMin     = 500 * time.Millisecond
	hubDefaultRestartMax     = 30 * time.Second
	hubDefaultHealthInterval = 15 * time.Second
	hubDegradeThreshold      = 3
)

// NativeHubConfig configures an in-process loopback HTTP hub that supervises
// one native-lite-server child process per signed-in Apple Music account using
// CLI protocol v2.
type NativeHubConfig struct {
	// RuntimeDir is the unpacked native-lite runtime root containing
	// native-lite-server (or native-lite-server.exe on Windows).
	RuntimeDir string
	// ServerBin optionally overrides the native-lite-server executable path.
	// When empty, it is resolved inside RuntimeDir.
	ServerBin string
	// DataDir stores instances.json and per-account directories under instances/<id>/.
	DataDir string
	// Host is the loopback address to bind. Defaults to "127.0.0.1".
	Host string
	// Port is the loopback TCP port to listen on. 0 picks an ephemeral port.
	Port int
	// APIKey, when non-empty, requires callers to present it via
	// Authorization: Bearer <key> or X-API-Key: <key>.
	APIKey string
	// MaxAccounts caps simultaneously managed accounts. Defaults to DefaultMaxAccounts (10).
	MaxAccounts int
	// Proxy optionally forwards --proxy <URL> to native-lite-server child processes.
	Proxy string
	// Log receives redacted hub and child diagnostic lines. Defaults to io.Discard.
	Log io.Writer
	// OnEpochChange is called when a managed account restarts, rotates its
	// keyEpoch, or is removed so callers can invalidate cached FairPlay templates.
	// Callbacks run synchronously and must not call Close().
	OnEpochChange func()
	// CatalogClient overrides the HTTP client used for multi-region storefront
	// probing. Defaults to a 30-second timeout client.
	CatalogClient *http.Client
	// ReadyTimeout bounds waiting for a child process to answer /status.
	// Defaults to 60s.
	ReadyTimeout time.Duration
	// LoginTimeout bounds waiting for one login or 2FA step. Defaults to 90s.
	LoginTimeout time.Duration
	// HealthPollInterval sets how often ready child processes are polled for
	// keyEpoch updates. Defaults to 15s.
	HealthPollInterval time.Duration
	// RestartMin and RestartMax bound crash-recovery backoff.
	// Defaults to 500ms and 30s.
	RestartMin time.Duration
	RestartMax time.Duration
	// MaxRSSBytes and MaxHandles optionally override per-child recycle budgets.
	// Zero uses environment/platform defaults (Linux: 512 MiB; Windows: 1536 MiB /
	// 500000 handles). Set WRAPPERHOST_MAX_RSS_MB=0 to disable RSS recycling.
	MaxRSSBytes uint64
	MaxHandles  uint64
}

type hubReply struct {
	Code int    `json:"code"`
	Msg  string `json:"msg"`
	Data any    `json:"data,omitempty"`
}

func hubSuccess(data any) hubReply {
	return hubReply{Code: 0, Msg: "SUCCESS", Data: data}
}

func hubFailure(code int, msg string) hubReply {
	if code == 0 {
		code = 1
	}
	return hubReply{Code: code, Msg: msg}
}

func (r hubReply) write(w http.ResponseWriter) {
	r.writeStatus(w, http.StatusOK)
}

func (r hubReply) writeStatus(w http.ResponseWriter, httpStatus int) {
	raw, _ := json.Marshal(r)
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(httpStatus)
	_, _ = w.Write(raw)
}

type nativeHubAccount struct {
	id         string
	name       string
	slots      chan struct{}
	tokenSlots chan struct{}

	// Guarded by NativeHub.mu.
	region      string
	port        int
	degraded    bool
	keyFails    int
	caps        *nativeCapabilities
	epochBase   uint64
	lastChildEp uint64
	pubEpoch    uint64
	proc        *nativeProcess
	stopCh      chan struct{}
	doneCh      chan struct{}
	stopOnce    sync.Once
	graceful    bool
}

func newNativeHubAccount(id, name, region string) *nativeHubAccount {
	return &nativeHubAccount{
		id:         id,
		name:       name,
		region:     strings.ToLower(strings.TrimSpace(region)),
		slots:      make(chan struct{}, 2),
		tokenSlots: make(chan struct{}, 2),
	}
}

func (a *nativeHubAccount) readyLocked() bool {
	return a.port != 0 && a.region != "" && !a.degraded
}

func (a *nativeHubAccount) end(graceful bool) {
	if a.stopCh == nil {
		return
	}
	a.stopOnce.Do(func() {
		a.graceful = graceful
		close(a.stopCh)
	})
}

type nativeHubLogin struct {
	id         string
	username   string
	stagingDir string
	finalDir   string

	done      chan struct{}
	settled   chan struct{}
	aborted   chan struct{}
	abortOnce sync.Once

	mu        sync.Mutex
	auth      *nativeAuthSession
	answered  bool
	verifying bool
	reply     hubReply
}

func (l *nativeHubLogin) attachAuth(auth *nativeAuthSession) bool {
	l.mu.Lock()
	l.auth = auth
	aborted := isClosedCh(l.aborted)
	l.mu.Unlock()
	if aborted {
		auth.Abort()
		return false
	}
	return true
}

func (l *nativeHubLogin) getAuth() *nativeAuthSession {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.auth
}

// isParkedForCode reports whether l is waiting at the 2FA prompt with no
// verification attempt in flight so a fresh login can safely replace it.
func (l *nativeHubLogin) isParkedForCode() bool {
	auth := l.getAuth()
	if auth == nil || !isClosedCh(auth.Prompted()) || isClosedCh(l.done) || isClosedCh(l.aborted) || auth.Aborted() || isClosedCh(l.settled) {
		return false
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.answered && !l.verifying
}

func (l *nativeHubLogin) abort() {
	l.abortOnce.Do(func() {
		close(l.aborted)
		auth := l.getAuth()
		if auth != nil {
			auth.Abort()
		}
	})
}

func (l *nativeHubLogin) waitSettled(d time.Duration) {
	select {
	case <-l.settled:
	case <-time.After(d):
	}
}

// NativeHub runs an in-process loopback HTTP server exposing wrapper-manager's
// multi-account API over per-account native-lite-server child processes.
type NativeHub struct {
	runtimeDir     string
	serverBin      string
	dataDir        string
	instancesDir   string
	registryPath   string
	host           string
	port           int
	apiKey         string
	maxAccounts    int
	proxy          string
	log            io.Writer
	onEpochChange  func()
	readyTimeout   time.Duration
	loginTimeout   time.Duration
	healthInterval time.Duration
	restartMin     time.Duration
	restartMax     time.Duration
	maxRSSBytes    uint64
	maxHandles     uint64
	lites          *http.Client
	catalog        *nativeCatalog

	srv  *http.Server
	ln   net.Listener
	done chan struct{}

	mu       sync.Mutex
	regMu    sync.Mutex
	accounts []*nativeHubAccount
	logins   map[string]*nativeHubLogin
	removing map[string]chan struct{}
	pending  map[string]bool
	hubEpoch uint64
	ready    bool
	stopping bool
}

func isLoopbackHost(host string) bool {
	h := strings.ToLower(strings.Trim(strings.TrimSpace(host), "[]"))
	if h == "" || h == "localhost" {
		return true
	}
	ip := net.ParseIP(h)
	return ip != nil && ip.IsLoopback()
}

// StartNativeHub validates cfg, binds its loopback listener, starts supervising
// persisted accounts under cfg.DataDir, and begins serving the hub HTTP API.
func StartNativeHub(cfg NativeHubConfig) (*NativeHub, error) {
	if strings.TrimSpace(cfg.RuntimeDir) == "" {
		return nil, errors.New("missing RuntimeDir")
	}
	if strings.TrimSpace(cfg.DataDir) == "" {
		return nil, errors.New("missing DataDir")
	}
	runtimeDir, err := filepath.Abs(strings.TrimSpace(cfg.RuntimeDir))
	if err != nil {
		return nil, fmt.Errorf("resolve RuntimeDir: %w", err)
	}
	dataDir, err := filepath.Abs(strings.TrimSpace(cfg.DataDir))
	if err != nil {
		return nil, fmt.Errorf("resolve DataDir: %w", err)
	}
	serverBin := strings.TrimSpace(cfg.ServerBin)
	if serverBin == "" {
		serverBin = filepath.Join(runtimeDir, nativeServerBinary(runtime.GOOS))
	} else {
		serverBin, err = filepath.Abs(serverBin)
		if err != nil {
			return nil, fmt.Errorf("resolve ServerBin: %w", err)
		}
	}
	if !isRegularFile(serverBin) {
		return nil, fmt.Errorf("missing native-lite server binary at %s", serverBin)
	}

	bindHost := strings.TrimSpace(cfg.Host)
	if bindHost == "" {
		bindHost = "127.0.0.1"
	}
	apiKey := strings.TrimSpace(cfg.APIKey)
	if !isLoopbackHost(bindHost) && apiKey == "" {
		return nil, fmt.Errorf("refusing to bind non-loopback address %q without APIKey", bindHost)
	}

	instancesDir := filepath.Join(dataDir, "instances")
	if err := os.MkdirAll(instancesDir, 0o700); err != nil {
		return nil, err
	}

	ln, err := net.Listen("tcp", net.JoinHostPort(bindHost, strconv.Itoa(cfg.Port)))
	if err != nil {
		return nil, fmt.Errorf("listen on %s:%d: %w", bindHost, cfg.Port, err)
	}
	actualPort := ln.Addr().(*net.TCPAddr).Port

	logWriter := cfg.Log
	if logWriter == nil {
		logWriter = io.Discard
	}
	maxAccounts := cfg.MaxAccounts
	if maxAccounts <= 0 {
		maxAccounts = DefaultMaxAccounts
	}
	readyTimeout := cfg.ReadyTimeout
	if readyTimeout <= 0 {
		readyTimeout = hubDefaultReadyTimeout
	}
	loginTimeout := cfg.LoginTimeout
	if loginTimeout <= 0 {
		loginTimeout = nativeLoginTimeout
	}
	healthInterval := cfg.HealthPollInterval
	if healthInterval <= 0 {
		healthInterval = hubDefaultHealthInterval
	}
	restartMin := cfg.RestartMin
	if restartMin <= 0 {
		restartMin = hubDefaultRestartMin
	}
	restartMax := cfg.RestartMax
	if restartMax <= 0 {
		restartMax = hubDefaultRestartMax
	}
	if restartMax < restartMin {
		restartMax = restartMin
	}

	liteTransport := &http.Transport{
		Proxy:               nil,
		DialContext:         (&net.Dialer{Timeout: 5 * time.Second}).DialContext,
		MaxIdleConnsPerHost: 4,
		IdleConnTimeout:     15 * time.Second,
	}
	catClient := cfg.CatalogClient
	if catClient == nil {
		catClient = &http.Client{Timeout: 30 * time.Second}
	}

	h := &NativeHub{
		runtimeDir:     runtimeDir,
		serverBin:      serverBin,
		dataDir:        dataDir,
		instancesDir:   instancesDir,
		registryPath:   filepath.Join(dataDir, "instances.json"),
		host:           bindHost,
		port:           actualPort,
		apiKey:         apiKey,
		maxAccounts:    maxAccounts,
		proxy:          strings.TrimSpace(cfg.Proxy),
		log:            logWriter,
		onEpochChange:  cfg.OnEpochChange,
		readyTimeout:   readyTimeout,
		loginTimeout:   loginTimeout,
		healthInterval: healthInterval,
		restartMin:     restartMin,
		restartMax:     restartMax,
		maxRSSBytes:    cfg.MaxRSSBytes,
		maxHandles:     cfg.MaxHandles,
		lites:          &http.Client{Transport: liteTransport},
		catalog:        newNativeCatalog(catClient),
		ln:             ln,
		done:           make(chan struct{}),
		logins:         map[string]*nativeHubLogin{},
		removing:       map[string]chan struct{}{},
		pending:        map[string]bool{},
		hubEpoch:       1,
	}

	mux := http.NewServeMux()
	mux.HandleFunc("/status", h.handleStatus)
	mux.HandleFunc("GET /accounts", h.handleAccounts)
	mux.HandleFunc("POST /accounts/login", h.handleLogin)
	mux.HandleFunc("POST /accounts/2fa", h.handleTwoFactor)
	mux.HandleFunc("DELETE /accounts/{id}", h.handleDeleteAccount)
	mux.HandleFunc("/token", h.handleToken)
	mux.HandleFunc("/login", h.handleLogin)
	mux.HandleFunc("/logout", h.handleLogout)
	mux.HandleFunc("/check", h.handleCheck)
	mux.HandleFunc("/m3u8", h.handleResource("/m3u8"))
	mux.HandleFunc("/key", h.handleResource("/key"))
	mux.HandleFunc("/lyrics", h.handleResource("/lyrics"))
	mux.HandleFunc("/webplayback", h.handleResource("/webplayback"))
	mux.HandleFunc("/license", h.handleLicense)

	var handler http.Handler = mux
	if h.apiKey != "" {
		handler = h.authMiddleware(mux)
	}

	h.srv = &http.Server{
		Handler:           handler,
		ReadHeaderTimeout: 10 * time.Second,
	}

	h.bootAccounts()

	go func() {
		defer close(h.done)
		if err := h.srv.Serve(ln); err != nil && !errors.Is(err, http.ErrServerClosed) {
			h.logLine(fmt.Sprintf("[wrapperhost] native-lite hub HTTP error: %v", err))
		}
	}()
	return h, nil
}

// Addr returns the hub's loopback host:port address.
func (h *NativeHub) Addr() string { return net.JoinHostPort(h.host, strconv.Itoa(h.port)) }

// Port returns the actual TCP port the hub is listening on.
func (h *NativeHub) Port() int { return h.port }

// URL returns the hub's base HTTP URL (e.g. "http://127.0.0.1:12340").
func (h *NativeHub) URL() string { return "http://" + h.Addr() }

// Done is closed when the hub's HTTP server has stopped.
func (h *NativeHub) Done() <-chan struct{} { return h.done }

// Exited reports whether the hub's HTTP server has exited.
func (h *NativeHub) Exited() bool { return isClosedCh(h.done) }

// Stop is a convenience alias for Close.
func (h *NativeHub) Stop() { _ = h.Close() }

// Close gracefully shuts down the HTTP server, aborts any pending login
// processes, and terminates all managed native-lite-server child processes.
func (h *NativeHub) Close() error {
	if h == nil {
		return nil
	}
	h.mu.Lock()
	if h.stopping {
		h.mu.Unlock()
		return nil
	}
	h.stopping = true
	logins := make([]*nativeHubLogin, 0, len(h.logins))
	for _, l := range h.logins {
		logins = append(logins, l)
	}
	h.mu.Unlock()

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	err := h.srv.Shutdown(ctx)
	cancel()
	<-h.done

	for _, l := range logins {
		l.abort()
		l.waitSettled(5 * time.Second)
	}

	h.mu.Lock()
	accounts := make([]*nativeHubAccount, len(h.accounts))
	copy(accounts, h.accounts)
	h.mu.Unlock()

	var wg sync.WaitGroup
	for _, a := range accounts {
		a.end(true)
		if a.doneCh != nil {
			wg.Add(1)
			go func(ch <-chan struct{}) {
				defer wg.Done()
				<-ch
			}(a.doneCh)
		}
	}
	wg.Wait()
	h.lites.CloseIdleConnections()
	return err
}

func (h *NativeHub) authMiddleware(next http.Handler) http.Handler {
	want := []byte(h.apiKey)
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		presented := extractAPIKey(r)
		if len(presented) == 0 || subtle.ConstantTimeCompare([]byte(presented), want) != 1 {
			hubFailure(http.StatusUnauthorized, "unauthorized").writeStatus(w, http.StatusUnauthorized)
			return
		}
		next.ServeHTTP(w, r)
	})
}

func extractAPIKey(r *http.Request) string {
	if auth := strings.TrimSpace(r.Header.Get("Authorization")); auth != "" {
		if len(auth) > 7 && strings.EqualFold(auth[:7], "Bearer ") {
			return strings.TrimSpace(auth[7:])
		}
	}
	return strings.TrimSpace(r.Header.Get("X-API-Key"))
}

func (h *NativeHub) logLine(line string) {
	if h.log == nil {
		return
	}
	_, _ = fmt.Fprintln(h.log, redactNativeLogLine(line))
}

func (h *NativeHub) bootAccounts() {
	stored := listStoredAccounts(h.instancesDir, h.registryPath)
	toStart := make([]*nativeHubAccount, 0, len(stored))
	for _, a := range stored {
		toStart = append(toStart, newNativeHubAccount(a.ID, a.Name, a.Region))
	}
	if len(toStart) > h.maxAccounts {
		toStart = toStart[:h.maxAccounts]
	}

	h.mu.Lock()
	h.accounts = toStart
	if len(toStart) == 0 {
		h.ready = true
	} else {
		for _, a := range toStart {
			h.pending[a.id] = true
		}
	}
	for _, a := range toStart {
		h.startAccountLocked(a)
	}
	h.mu.Unlock()
}

func (h *NativeHub) startAccountLocked(a *nativeHubAccount) {
	a.stopCh = make(chan struct{})
	a.doneCh = make(chan struct{})
	a.stopOnce = sync.Once{}
	a.graceful = false
	go h.superviseAccount(a)
}

func (h *NativeHub) superviseAccount(a *nativeHubAccount) {
	defer close(a.doneCh)
	acctDir := filepath.Join(h.instancesDir, a.id)
	backoff := h.restartMin

	for {
		if isClosedCh(a.stopCh) {
			return
		}
		if err := prepareAccountDir(acctDir); err != nil {
			h.logLine(fmt.Sprintf("[native-lite %s] prepare dir failed: %v", a.id[:8], err))
			h.clearPending(a.id)
			if !waitOrStopCh(a.stopCh, backoff) {
				return
			}
			backoff = min(backoff*2, h.restartMax)
			continue
		}
		port, err := pickFreePort()
		if err != nil {
			h.logLine(fmt.Sprintf("[native-lite %s] pick port failed: %v", a.id[:8], err))
			if !waitOrStopCh(a.stopCh, backoff) {
				return
			}
			backoff = min(backoff*2, h.restartMax)
			continue
		}
		args := nativeServeArgs(h.runtimeDir, acctDir, port, h.proxy)

		var (
			procMu      sync.Mutex
			procRef     *nativeProcess
			recycleOnce sync.Once
		)
		maxRSSKB := nativeMaxRSSKB(runtime.GOOS, h.maxRSSBytes)
		maxHandles := nativeMaxHandles(runtime.GOOS, h.maxHandles)
		handleLine := func(line string) {
			h.logLine(fmt.Sprintf("[native-lite %s] %s", a.id[:8], line))
			checkBudgetRecycle(line, maxRSSKB, maxHandles, &procMu, &procRef, &recycleOnce, func(rssKB, handles uint64) {
				h.logLine(fmt.Sprintf("[native-lite %s] exceeded budget (rss_kb=%d handles=%d); recycling", a.id[:8], rssKB, handles))
			})
		}

		p, err := startNativeProcess(h.serverBin, h.runtimeDir, args, nativeProcessOptions{
			onStdout: handleLine,
			onStderr: handleLine,
		})
		if err != nil {
			h.logLine(fmt.Sprintf("[native-lite %s] start failed: %v", a.id[:8], err))
			h.clearPending(a.id)
			if !waitOrStopCh(a.stopCh, backoff) {
				return
			}
			backoff = min(backoff*2, h.restartMax)
			continue
		}
		procMu.Lock()
		procRef = p
		procMu.Unlock()

		h.mu.Lock()
		a.proc = p
		h.mu.Unlock()

		baseURL := fmt.Sprintf("http://127.0.0.1:%d", port)
		statusInfo, readyErr := waitNativeReady(context.Background(), h.lites, p, a.stopCh, baseURL, h.readyTimeout)
		if readyErr != nil {
			if isClosedCh(a.stopCh) {
				p.terminate(5 * time.Second)
				return
			}
			p.kill()
			h.clearPending(a.id)
			h.logLine(fmt.Sprintf("[native-lite %s] did not become ready: %v", a.id[:8], readyErr))
			if !waitOrStopCh(a.stopCh, backoff) {
				return
			}
			backoff = min(backoff*2, h.restartMax)
			continue
		}
		region, childEp := statusInfo.region, statusInfo.keyEpoch

		var notifyStale bool
		h.mu.Lock()
		prevPub := a.pubEpoch
		if a.lastChildEp > 0 {
			a.epochBase += a.lastChildEp
		}
		if childEp == 0 {
			childEp = 1
		}
		a.lastChildEp = childEp
		a.pubEpoch = a.epochBase + childEp
		if prevPub != 0 && a.pubEpoch != prevPub {
			h.hubEpoch++
			notifyStale = true
		}
		a.port = port
		a.region = region
		a.caps = statusInfo.caps
		a.degraded = false
		a.keyFails = 0
		delete(h.pending, a.id)
		if len(h.pending) == 0 {
			h.ready = true
		}
		h.mu.Unlock()
		if notifyStale && h.onEpochChange != nil {
			h.onEpochChange()
		}

		up := time.Now()
		ticker := time.NewTicker(h.healthInterval)
		exited := false
		for !exited {
			select {
			case <-a.stopCh:
				ticker.Stop()
				if a.graceful {
					p.terminate(5 * time.Second)
				} else {
					p.kill()
				}
				h.clearAccountPort(a)
				return
			case <-p.done:
				ticker.Stop()
				p.kill()
				exited = true
			case <-ticker.C:
				if info, ok := probeNativeStatus(context.Background(), h.lites, baseURL); ok {
					h.mu.Lock()
					a.keyFails = 0
					a.degraded = false
					if info.caps != nil {
						a.caps = info.caps
					}
					h.mu.Unlock()
					if info.keyEpoch > 0 {
						h.observeChildEpoch(a, info.keyEpoch)
					}
				}
			}
		}

		h.clearAccountPort(a)
		if isClosedCh(a.stopCh) {
			return
		}
		if time.Since(up) > time.Minute {
			backoff = h.restartMin
		}
		if p.budgetRecycled() || p.exitCode() == 124 {
			if !waitOrStopCh(a.stopCh, 250*time.Millisecond) {
				return
			}
			backoff = h.restartMin
			continue
		}
		h.logLine(fmt.Sprintf("[native-lite %s] exited (code %d); restarting in %s", a.id[:8], p.exitCode(), backoff))
		if !waitOrStopCh(a.stopCh, backoff) {
			return
		}
		backoff = min(backoff*2, h.restartMax)
	}
}

func (h *NativeHub) observeChildEpoch(a *nativeHubAccount, childEp uint64) {
	h.mu.Lock()
	var notify bool
	if childEp != a.lastChildEp {
		a.lastChildEp = childEp
		a.pubEpoch = a.epochBase + childEp
		h.hubEpoch++
		notify = true
	}
	h.mu.Unlock()
	if notify && h.onEpochChange != nil {
		h.onEpochChange()
	}
}

func (h *NativeHub) clearAccountPort(a *nativeHubAccount) {
	h.mu.Lock()
	a.port = 0
	a.proc = nil
	h.mu.Unlock()
}

func (h *NativeHub) clearPending(id string) {
	h.mu.Lock()
	delete(h.pending, id)
	if len(h.pending) == 0 {
		h.ready = true
	}
	h.mu.Unlock()
}

func (h *NativeHub) stopAccountByID(id string, remove bool) {
	h.mu.Lock()
	var target *nativeHubAccount
	idx := -1
	for i, a := range h.accounts {
		if a.id == id {
			target = a
			idx = i
			break
		}
	}
	if remove && idx >= 0 {
		h.accounts = append(h.accounts[:idx], h.accounts[idx+1:]...)
		delete(h.pending, id)
		if len(h.pending) == 0 {
			h.ready = true
		}
	}
	h.mu.Unlock()
	if target != nil {
		target.end(false)
		if target.doneCh != nil {
			<-target.doneCh
		}
	}
}

func (h *NativeHub) upsertAccount(id, name, region string) {
	h.regMu.Lock()
	_ = upsertRegistryEntry(h.registryPath, id, name, region)
	h.regMu.Unlock()

	h.mu.Lock()
	if h.stopping {
		h.mu.Unlock()
		return
	}
	var acct *nativeHubAccount
	for _, a := range h.accounts {
		if a.id == id {
			acct = a
			if name != "" {
				acct.name = name
			}
			if region != "" {
				acct.region = strings.ToLower(strings.TrimSpace(region))
			}
			break
		}
	}
	if acct == nil {
		acct = newNativeHubAccount(id, name, region)
		h.accounts = append(h.accounts, acct)
	}
	h.startAccountLocked(acct)
	h.mu.Unlock()
}

func (h *NativeHub) waitAccountReady(id string, timeout time.Duration) error {
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		h.mu.Lock()
		ready := false
		for _, a := range h.accounts {
			if a.id == id && a.readyLocked() {
				ready = true
				break
			}
		}
		stopping := h.stopping
		h.mu.Unlock()
		if ready {
			return nil
		}
		if stopping {
			return errors.New("stopped")
		}
		time.Sleep(150 * time.Millisecond)
	}
	return errors.New("timed out waiting for account")
}

// --- HTTP Handlers ---

func (h *NativeHub) snapshotInstancesLocked() (regions []string, instances []map[string]any) {
	regionsSet := map[string]bool{}
	regions = []string{}
	instances = make([]map[string]any, 0, len(h.accounts))
	for _, a := range h.accounts {
		rdy := a.readyLocked()
		if rdy && !regionsSet[a.region] {
			regionsSet[a.region] = true
			regions = append(regions, a.region)
		}
		inst := map[string]any{
			"id":       a.id,
			"region":   a.region,
			"name":     a.name,
			"ready":    rdy,
			"degraded": a.degraded,
		}
		if a.pubEpoch > 0 {
			inst["keyEpoch"] = a.pubEpoch
		}
		if a.caps != nil {
			inst["capabilities"] = a.caps
		}
		instances = append(instances, inst)
	}
	return regions, instances
}

func (h *NativeHub) aggregateCapabilitiesLocked() *nativeCapabilities {
	var (
		readyCount int
		allKey     = true
		anyDecrypt bool
		haveCommon bool
		common     []string
	)
	for _, a := range h.accounts {
		if !a.readyLocked() {
			continue
		}
		readyCount++
		if a.caps == nil {
			return nil
		}
		if !a.caps.Key {
			allKey = false
		}
		if a.caps.DecryptSample {
			anyDecrypt = true
		}
		if !haveCommon {
			common = append([]string(nil), a.caps.KeyFormats...)
			haveCommon = true
		} else {
			filtered := common[:0]
			for _, f := range common {
				if slices.Contains(a.caps.KeyFormats, f) {
					filtered = append(filtered, f)
				}
			}
			common = filtered
		}
	}
	if readyCount == 0 {
		return nil
	}
	out := &nativeCapabilities{
		Key:           allKey,
		DecryptSample: !allKey && anyDecrypt,
	}
	if len(common) > 0 {
		out.KeyFormats = common
	}
	return out
}

func (h *NativeHub) handleStatus(w http.ResponseWriter, r *http.Request) {
	h.mu.Lock()
	regions, instances := h.snapshotInstancesLocked()
	caps := h.aggregateCapabilitiesLocked()
	ready := h.ready
	clientCount := len(h.accounts)
	hubEpoch := h.hubEpoch
	h.mu.Unlock()

	data := map[string]any{
		"regions":     regions,
		"clientCount": clientCount,
		"ready":       ready,
		"keyEpoch":    hubEpoch,
		"instances":   instances,
	}
	if caps != nil {
		data["capabilities"] = caps
	}
	hubSuccess(data).write(w)
}

func (h *NativeHub) handleAccounts(w http.ResponseWriter, r *http.Request) {
	h.mu.Lock()
	_, instances := h.snapshotInstancesLocked()
	h.mu.Unlock()

	hubSuccess(map[string]any{
		"accounts":  instances,
		"instances": instances,
	}).write(w)
}

func (h *NativeHub) handleToken(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	wantAccount := firstNonEmpty(q.Get("instance"), q.Get("account"))
	wantRegion := strings.ToLower(strings.TrimSpace(q.Get("region")))

	h.mu.Lock()
	var chosen *nativeHubAccount
	for _, a := range h.accounts {
		if !a.readyLocked() {
			continue
		}
		if wantAccount != "" {
			if a.id == wantAccount || strings.EqualFold(a.name, wantAccount) {
				chosen = a
				break
			}
			continue
		}
		if wantRegion != "" {
			if a.region == wantRegion {
				chosen = a
				break
			}
			continue
		}
		chosen = a
		break
	}
	h.mu.Unlock()

	if chosen == nil {
		hubFailure(http.StatusServiceUnavailable, "no matching logged-in account").writeStatus(w, http.StatusServiceUnavailable)
		return
	}
	reply, err := h.callChild(r.Context(), chosen, chosen.tokenSlots, http.MethodGet, "/token", "", nil)
	if err != nil {
		hubFailure(http.StatusServiceUnavailable, err.Error()).writeStatus(w, http.StatusServiceUnavailable)
		return
	}
	var env struct {
		Code int            `json:"code"`
		Msg  string         `json:"msg"`
		Data map[string]any `json:"data"`
	}
	if json.Unmarshal(reply, &env) == nil && env.Code == 0 && env.Data != nil {
		if chosen.name != "" {
			env.Data["account"] = chosen.name
		}
		env.Data["instance"] = chosen.id
		if enriched, err := json.Marshal(env); err == nil {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write(enriched)
			return
		}
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(reply)
}

func (h *NativeHub) handleLogin(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		hubFailure(http.StatusMethodNotAllowed, "method not allowed").write(w)
		return
	}
	var req struct {
		Username string `json:"username"`
		Password string `json:"password"`
		Code     string `json:"code"`
	}
	if err := json.NewDecoder(io.LimitReader(r.Body, 64<<10)).Decode(&req); err != nil {
		hubFailure(http.StatusBadRequest, "invalid login request").write(w)
		return
	}
	req.Username = strings.TrimSpace(req.Username)
	req.Code = strings.TrimSpace(req.Code)
	if msg := checkNativeCredentials(req.Username, req.Password); msg != "" {
		hubFailure(http.StatusBadRequest, msg).write(w)
		return
	}

	id := InstanceID(req.Username)
	if req.Code != "" {
		if !twoStepCode.MatchString(req.Code) {
			hubFailure(http.StatusBadRequest, "invalid 2fa code: expected 6 digits").write(w)
			return
		}
		h.submitLoginCode(r.Context(), id, req.Code).write(w)
		return
	}

	var l *nativeHubLogin
	stagingDir := filepath.Join(h.instancesDir, id+".login")
	finalDir := filepath.Join(h.instancesDir, id)
	for {
		h.mu.Lock()
		if h.stopping {
			h.mu.Unlock()
			hubFailure(http.StatusServiceUnavailable, "wrapper hub is stopping").write(w)
			return
		}
		if waitCh := h.removing[id]; waitCh != nil {
			h.mu.Unlock()
			select {
			case <-waitCh:
				continue
			case <-r.Context().Done():
				hubFailure(http.StatusRequestTimeout, "login canceled").write(w)
				return
			}
		}
		if prev, pending := h.logins[id]; pending {
			if !prev.isParkedForCode() {
				h.mu.Unlock()
				hubFailure(http.StatusConflict, "login already pending for this account").write(w)
				return
			}
			delete(h.logins, id)
			h.mu.Unlock()
			prev.abort()
			prev.waitSettled(nativeCancelWait)
			continue
		}
		existing := false
		for _, a := range h.accounts {
			if a.id == id {
				existing = true
				break
			}
		}
		if !existing && len(h.accounts)+len(h.logins) >= h.maxAccounts {
			h.mu.Unlock()
			hubFailure(http.StatusConflict, fmt.Sprintf("account limit reached (%d)", h.maxAccounts)).write(w)
			return
		}

		_ = os.RemoveAll(stagingDir)
		if err := os.MkdirAll(stagingDir, 0o700); err != nil {
			h.mu.Unlock()
			hubFailure(http.StatusInternalServerError, fmt.Sprintf("prepare login dir: %v", err)).write(w)
			return
		}

		l = &nativeHubLogin{
			id:         id,
			username:   req.Username,
			stagingDir: stagingDir,
			finalDir:   finalDir,
			done:       make(chan struct{}),
			settled:    make(chan struct{}),
			aborted:    make(chan struct{}),
		}
		h.logins[id] = l
		h.mu.Unlock()
		break
	}

	if isClosedCh(l.aborted) {
		_ = os.RemoveAll(stagingDir)
		close(l.settled)
		h.finishLogin(l, hubFailure(http.StatusRequestTimeout, "login canceled"))
		l.reply.write(w)
		return
	}

	auth, err := startNativeAuth(h.serverBin, h.runtimeDir, stagingDir, h.proxy, req.Username, req.Password, func(line string) {
		h.logLine(fmt.Sprintf("[native-lite login %s] %s", id[:8], line))
	})
	if err != nil {
		_ = os.RemoveAll(stagingDir)
		close(l.settled)
		h.finishLogin(l, hubFailure(http.StatusInternalServerError, fmt.Sprintf("start login process: %v", err)))
		l.reply.write(w)
		return
	}
	l.attachAuth(auth)

	go h.watchLogin(l, auth)
	h.waitLogin(r.Context(), l, auth, true).write(w)
}

func (h *NativeHub) handleTwoFactor(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		hubFailure(http.StatusMethodNotAllowed, "method not allowed").write(w)
		return
	}
	var req struct {
		LoginID  string `json:"loginId"`
		ID       string `json:"id"`
		Username string `json:"username"`
		Code     string `json:"code"`
	}
	if err := json.NewDecoder(io.LimitReader(r.Body, 16<<10)).Decode(&req); err != nil {
		hubFailure(http.StatusBadRequest, "invalid 2fa request").write(w)
		return
	}
	code := strings.TrimSpace(req.Code)
	if !twoStepCode.MatchString(code) {
		hubFailure(http.StatusBadRequest, "invalid 2fa code: expected 6 digits").write(w)
		return
	}
	selector := firstNonEmpty(req.LoginID, req.ID)
	if selector == "" && strings.TrimSpace(req.Username) != "" {
		selector = InstanceID(strings.TrimSpace(req.Username))
	}
	if selector == "" {
		hubFailure(http.StatusBadRequest, "missing loginId, id, or username").write(w)
		return
	}
	h.submitLoginCode(r.Context(), strings.ToLower(selector), code).write(w)
}

func formatLoginFailureMsg(reason string, exitCode int) string {
	reason = strings.TrimSpace(reason)
	if reason == "" {
		return fmt.Sprintf("login failed (exit code %d)", exitCode)
	}
	if strings.HasPrefix(reason, "login failed") {
		return reason
	}
	return "login failed: " + reason
}

func (h *NativeHub) watchLogin(l *nativeHubLogin, auth *nativeAuthSession) {
	// Guard against a misbehaving child hanging forever after prompting for 2FA.
	hardCap := max(h.loginTimeout+time.Duration(nativeTwoFactorDef)*time.Second+30*time.Second, 210*time.Second)
	guard := time.AfterFunc(hardCap, l.abort)
	<-auth.Done()
	guard.Stop()
	out := auth.Outcome()
	if out.OK {
		h.finalizeLogin(l, out)
		return
	}
	_ = os.RemoveAll(l.stagingDir)
	close(l.settled)

	switch {
	case out.Aborted:
		h.finishLogin(l, hubFailure(http.StatusRequestTimeout, "login canceled"))
	case out.TimedOut:
		rep := hubFailure(http.StatusGatewayTimeout, "login timeout")
		if r := strings.TrimSpace(out.Reason); r != "" && r != "login timeout" {
			rep.Data = map[string]any{"reason": r}
		}
		h.finishLogin(l, rep)
	case out.InvalidInput:
		h.finishLogin(l, hubFailure(http.StatusBadRequest, firstNonEmpty(out.Reason, "invalid login input")))
	default:
		h.finishLogin(l, hubFailure(http.StatusUnauthorized, formatLoginFailureMsg(out.Reason, out.ExitCode)))
	}
}

func (h *NativeHub) finalizeLogin(l *nativeHubLogin, out nativeAuthOutcome) {
	h.stopAccountByID(l.id, false)

	_ = os.Remove(filepath.Join(l.stagingDir, "2fa.txt"))
	accountName := firstNonEmpty(out.Account, l.username)
	_ = writeFileDurably(filepath.Join(l.stagingDir, "APPLE_ID"), []byte(accountName+"\n"), 0o600)
	_ = prepareAccountDir(l.stagingDir)
	if err := swapAccountDir(l.stagingDir, l.finalDir); err != nil {
		_ = os.RemoveAll(l.stagingDir)
		close(l.settled)
		h.finishLogin(l, hubFailure(http.StatusInternalServerError, fmt.Sprintf("save session failed: %v", err)))
		return
	}
	region := firstNonEmpty(out.Region, strings.ToLower(readTrimmedFile(filepath.Join(l.finalDir, "STOREFRONT_ID"))))
	h.upsertAccount(l.id, accountName, region)
	close(l.settled)

	if err := h.waitAccountReady(l.id, h.readyTimeout); err != nil {
		h.finishLogin(l, hubFailure(http.StatusInternalServerError, fmt.Sprintf("logged in, but native-lite did not become ready: %v", err)))
		return
	}
	h.finishLogin(l, hubSuccess(map[string]any{
		"loginId": l.id,
		"id":      l.id,
		"account": accountName,
		"region":  region,
	}))
}

func (h *NativeHub) finishLogin(l *nativeHubLogin, rep hubReply) {
	h.mu.Lock()
	l.reply = rep
	if h.logins[l.id] == l {
		delete(h.logins, l.id)
	}
	h.mu.Unlock()
	close(l.done)
}

func (h *NativeHub) waitLogin(ctx context.Context, l *nativeHubLogin, auth *nativeAuthSession, mayPrompt bool) hubReply {
	timer := time.NewTimer(h.loginTimeout)
	defer timer.Stop()
	var prompted <-chan struct{}
	if mayPrompt {
		prompted = auth.Prompted()
	}
	for {
		select {
		case <-l.done:
			return l.reply
		case <-prompted:
			prompted = nil
			if isClosedCh(l.done) {
				return l.reply
			}
			l.mu.Lock()
			first := !l.answered
			l.answered = true
			l.mu.Unlock()
			if first {
				challenge, timeoutSec := auth.PromptInfo()
				data := map[string]any{
					"loginId":        l.id,
					"timeoutSeconds": timeoutSec,
				}
				if challenge != "" {
					data["challenge"] = challenge
				}
				return hubReply{
					Code: 2,
					Msg:  "2fa code require",
					Data: data,
				}
			}
		case <-ctx.Done():
			l.abort()
			l.waitSettled(nativeCancelWait)
			return hubFailure(http.StatusRequestTimeout, "login canceled")
		case <-timer.C:
			l.abort()
			return hubFailure(http.StatusGatewayTimeout, "login timeout")
		}
	}
}

func (h *NativeHub) submitLoginCode(ctx context.Context, id, code string) hubReply {
	h.mu.Lock()
	l := h.logins[id]
	h.mu.Unlock()
	if l == nil {
		return hubFailure(http.StatusNotFound, "no pending login for this account, restart login without code")
	}
	auth := l.getAuth()
	if auth == nil || !isClosedCh(auth.Prompted()) || isClosedCh(l.aborted) || auth.Aborted() || isClosedCh(l.settled) {
		return hubFailure(http.StatusNotFound, "no pending login for this account, restart login without code")
	}
	l.mu.Lock()
	if l.verifying {
		l.mu.Unlock()
		return hubFailure(http.StatusConflict, "two-step verification already in progress")
	}
	l.verifying = true
	l.mu.Unlock()
	if err := auth.SubmitCode(code); err != nil {
		l.mu.Lock()
		l.verifying = false
		l.mu.Unlock()
		return hubFailure(http.StatusInternalServerError, fmt.Sprintf("write 2fa code: %v", err))
	}
	return h.waitLogin(ctx, l, auth, false)
}

func (h *NativeHub) handleLogout(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		hubFailure(http.StatusMethodNotAllowed, "method not allowed").write(w)
		return
	}
	var req struct {
		ID       string `json:"id"`
		Username string `json:"username"`
	}
	if err := json.NewDecoder(io.LimitReader(r.Body, 16<<10)).Decode(&req); err != nil {
		hubFailure(http.StatusBadRequest, "invalid logout request").write(w)
		return
	}
	selector := firstNonEmpty(req.ID, req.Username)
	if selector == "" {
		hubFailure(http.StatusBadRequest, "missing id or username").write(w)
		return
	}
	h.logoutAccount(selector)
	hubSuccess(map[string]any{}).write(w)
}

func (h *NativeHub) handleDeleteAccount(w http.ResponseWriter, r *http.Request) {
	selector := strings.TrimSpace(r.PathValue("id"))
	if selector == "" {
		hubFailure(http.StatusBadRequest, "missing account id").write(w)
		return
	}
	h.logoutAccount(selector)
	hubSuccess(map[string]any{}).write(w)
}

func (h *NativeHub) logoutAccount(selector string) {
	var (
		targetID string
		pending  *nativeHubLogin
		doneCh   chan struct{}
	)
	for {
		h.mu.Lock()
		targetID = ""
		for _, a := range h.accounts {
			if a.id == selector || (a.name != "" && strings.EqualFold(a.name, selector)) {
				targetID = a.id
				break
			}
		}
		if targetID == "" {
			if canonicalUUID.MatchString(strings.ToLower(selector)) {
				targetID = strings.ToLower(selector)
			} else {
				targetID = InstanceID(selector)
			}
		}
		if waitCh := h.removing[targetID]; waitCh != nil {
			h.mu.Unlock()
			<-waitCh
			continue
		}
		doneCh = make(chan struct{})
		h.removing[targetID] = doneCh
		pending = h.logins[targetID]
		h.mu.Unlock()
		break
	}
	defer func() {
		h.mu.Lock()
		if h.removing[targetID] == doneCh {
			delete(h.removing, targetID)
		}
		h.mu.Unlock()
		close(doneCh)
	}()

	if pending != nil {
		pending.abort()
		pending.waitSettled(nativeCancelWait)
	}
	h.stopAccountByID(targetID, true)
	if dir, ok := safeJoinUnder(h.instancesDir, targetID); ok {
		_ = os.RemoveAll(dir)
	}
	if loginDir, ok := safeJoinUnder(h.instancesDir, targetID+".login"); ok {
		_ = os.RemoveAll(loginDir)
	}
	if bakDir, ok := safeJoinUnder(h.instancesDir, targetID+".bak"); ok {
		_ = os.RemoveAll(bakDir)
	}

	h.regMu.Lock()
	_ = removeRegistryEntry(h.registryPath, targetID)
	h.regMu.Unlock()

	h.mu.Lock()
	h.hubEpoch++
	h.mu.Unlock()
	if h.onEpochChange != nil {
		h.onEpochChange()
	}
}

func (h *NativeHub) handleCheck(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		hubFailure(http.StatusMethodNotAllowed, "method not allowed").write(w)
		return
	}
	var req struct {
		ID string `json:"id"`
	}
	if err := json.NewDecoder(io.LimitReader(r.Body, 16<<10)).Decode(&req); err != nil {
		hubFailure(http.StatusBadRequest, "invalid check request").write(w)
		return
	}
	h.mu.Lock()
	if h.stopping {
		h.mu.Unlock()
		hubFailure(http.StatusServiceUnavailable, "wrapper hub is stopping").write(w)
		return
	}
	var acct *nativeHubAccount
	var compactCheck bool
	for _, a := range h.accounts {
		if a.id == req.ID || (req.ID == "" && a.port != 0) {
			acct = a
			compactCheck = a.caps != nil && slices.Contains(a.caps.KeyFormats, "aes128cbc")
			break
		}
	}
	h.mu.Unlock()
	if acct == nil {
		hubFailure(http.StatusNotFound, "account not found").write(w)
		return
	}
	start := time.Now()
	checkQuery := "adamId=0&uri=" + hubPrefetchKeyURI
	if compactCheck {
		checkQuery += "&format=aes128cbc"
	}
	reply, err := h.callChild(r.Context(), acct, acct.slots, http.MethodGet, "/key", checkQuery, nil)
	if err != nil {
		hubFailure(http.StatusServiceUnavailable, err.Error()).write(w)
		return
	}
	code, ok := hubReplyCode(reply)
	if !ok {
		hubFailure(http.StatusBadGateway, "invalid key probe reply from native-lite-server").write(w)
		return
	}
	if code != 0 {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write(reply)
		return
	}
	h.mu.Lock()
	acct.degraded = false
	acct.keyFails = 0
	h.mu.Unlock()
	hubSuccess(map[string]any{"id": acct.id, "ms": time.Since(start).Milliseconds()}).write(w)
}

func (h *NativeHub) handleResource(route string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		q := r.URL.Query()
		adamID := q.Get("adamId")
		if adamID == "" {
			hubFailure(http.StatusBadRequest, "missing adamId").write(w)
			return
		}
		if route == "/key" {
			uri := q.Get("uri")
			if uri == "" {
				hubFailure(http.StatusBadRequest, "missing uri").write(w)
				return
			}
			if uri == hubPrefetchKeyURI && adamID != "0" {
				hubFailure(http.StatusBadRequest, "invalid uri: the prefetch key uri needs adamId 0").write(w)
				return
			}
		}
		accountSel := firstNonEmpty(q.Get("instance"), q.Get("account"))
		regionSel := strings.ToLower(strings.TrimSpace(q.Get("region")))
		fwdQuery := stripHubRouteParams(r.URL.RawQuery, q)
		h.forward(r.Context(), w, r.Method, route, fwdQuery, adamID, accountSel, regionSel, nil)
	}
}

func (h *NativeHub) handleLicense(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		hubFailure(http.StatusMethodNotAllowed, "method not allowed").write(w)
		return
	}
	raw, err := io.ReadAll(io.LimitReader(r.Body, 1<<20))
	if err != nil {
		hubFailure(http.StatusBadRequest, "read body failed").write(w)
		return
	}
	var body struct {
		AdamID    string `json:"adamId"`
		Challenge string `json:"challenge"`
		URI       string `json:"uri"`
	}
	if json.Unmarshal(raw, &body) != nil || body.AdamID == "" || body.Challenge == "" || body.URI == "" {
		hubFailure(http.StatusBadRequest, "adamId, challenge and uri must be non-empty strings").write(w)
		return
	}
	q := r.URL.Query()
	accountSel := firstNonEmpty(q.Get("instance"), q.Get("account"))
	regionSel := strings.ToLower(strings.TrimSpace(q.Get("region")))
	fwdQuery := stripHubRouteParams(r.URL.RawQuery, q)
	h.forward(r.Context(), w, http.MethodPost, "/license", fwdQuery, body.AdamID, accountSel, regionSel, raw)
}

func stripHubRouteParams(rawQuery string, parsed url.Values) string {
	if !parsed.Has("account") && !parsed.Has("instance") && !parsed.Has("region") {
		return rawQuery
	}
	cp := url.Values{}
	for k, vals := range parsed {
		if k == "account" || k == "instance" || k == "region" {
			continue
		}
		cp[k] = append([]string(nil), vals...)
	}
	return cp.Encode()
}

func (h *NativeHub) forward(ctx context.Context, w http.ResponseWriter, method, route, rawQuery, adamID, accountSel, regionSel string, body []byte) {
	budgetCtx, cancelBudget := context.WithTimeout(ctx, hubRequestBudget)
	defer cancelBudget()
	candidates := h.candidates(budgetCtx, adamID, accountSel, regionSel)
	if len(candidates) == 0 {
		hubFailure(http.StatusServiceUnavailable, "no logged-in wrapper account is ready").write(w)
		return
	}
	var last []byte
	for i, a := range candidates {
		if i >= 3 || budgetCtx.Err() != nil {
			break
		}
		reply, err := h.callChild(budgetCtx, a, a.slots, method, route, rawQuery, body)
		if err != nil {
			h.logLine(fmt.Sprintf("[native-lite %s] %s adamId=%s failed: %v", a.id[:8], route, adamID, err))
			if budgetCtx.Err() != nil {
				break
			}
			h.mu.Lock()
			a.keyFails++
			if a.keyFails >= hubDegradeThreshold {
				a.degraded = true
			}
			h.mu.Unlock()
			continue
		}
		code, ok := hubReplyCode(reply)
		if !ok {
			h.logLine(fmt.Sprintf("[native-lite %s] %s adamId=%s invalid envelope", a.id[:8], route, adamID))
			continue
		}
		if code == 0 {
			h.mu.Lock()
			a.keyFails = 0
			a.degraded = false
			h.mu.Unlock()
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write(reply)
			return
		}
		if code == 400 || (route == "/lyrics" && code == 404) {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write(reply)
			return
		}
		last = reply
	}
	if last != nil {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write(last)
		return
	}
	hubFailure(http.StatusServiceUnavailable, "no wrapper account answered").write(w)
}

func (h *NativeHub) candidates(parentCtx context.Context, adamID, accountSel, regionSel string) []*nativeHubAccount {
	h.mu.Lock()
	var ready []*nativeHubAccount
	regions := map[string]bool{}
	for _, a := range h.accounts {
		if !a.readyLocked() {
			continue
		}
		if accountSel != "" {
			if a.id == accountSel || strings.EqualFold(a.name, accountSel) {
				ready = append(ready, a)
				regions[a.region] = true
			}
			continue
		}
		if regionSel != "" {
			if a.region == regionSel {
				ready = append(ready, a)
				regions[a.region] = true
			}
			continue
		}
		ready = append(ready, a)
		regions[a.region] = true
	}
	h.mu.Unlock()

	if accountSel != "" || regionSel != "" || len(ready) <= 1 || len(regions) <= 1 || adamID == "0" {
		rand.Shuffle(len(ready), func(i, j int) { ready[i], ready[j] = ready[j], ready[i] })
		return ready
	}
	ctx, cancel := context.WithTimeout(parentCtx, 10*time.Second)
	defer cancel()
	serves := h.catalog.servingRegions(ctx, regions, adamID)
	if serves != nil {
		var filtered []*nativeHubAccount
		for _, a := range ready {
			if serves[a.region] {
				filtered = append(filtered, a)
			}
		}
		if len(filtered) > 0 {
			ready = filtered
		}
	}
	rand.Shuffle(len(ready), func(i, j int) { ready[i], ready[j] = ready[j], ready[i] })
	return ready
}

func (h *NativeHub) callChild(parentCtx context.Context, a *nativeHubAccount, slots chan struct{}, method, route, rawQuery string, body []byte) ([]byte, error) {
	slotTimer := time.NewTimer(hubSlotWait)
	select {
	case slots <- struct{}{}:
		slotTimer.Stop()
	case <-parentCtx.Done():
		slotTimer.Stop()
		return nil, parentCtx.Err()
	case <-slotTimer.C:
		return nil, errors.New("the wrapper is busy")
	}
	defer func() { <-slots }()

	h.mu.Lock()
	port := a.port
	h.mu.Unlock()
	if port == 0 {
		return nil, errors.New("the wrapper is not running")
	}
	ctx, cancel := context.WithTimeout(parentCtx, hubUpstreamLimit)
	defer cancel()
	u := "http://127.0.0.1:" + strconv.Itoa(port) + route
	if rawQuery != "" {
		u += "?" + rawQuery
	}
	var rd io.Reader
	if body != nil {
		rd = bytes.NewReader(body)
	}
	req, err := http.NewRequestWithContext(ctx, method, u, rd)
	if err != nil {
		return nil, err
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := h.lites.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, hubMaxLiteReply))
	if err != nil {
		return nil, err
	}
	if len(bytes.TrimSpace(raw)) == 0 {
		return nil, fmt.Errorf("empty reply from native-lite-server (HTTP %d)", resp.StatusCode)
	}
	code, ok := hubReplyCode(raw)
	if !ok {
		return nil, fmt.Errorf("invalid JSON reply from native-lite-server (HTTP %d)", resp.StatusCode)
	}
	if resp.StatusCode >= http.StatusBadRequest && code == 0 {
		return nil, fmt.Errorf("unexpected HTTP %d with code 0 from native-lite-server", resp.StatusCode)
	}
	return raw, nil
}

func hubReplyCode(body []byte) (int, bool) {
	var env struct {
		Code *int `json:"code"`
	}
	if json.Unmarshal(body, &env) != nil || env.Code == nil {
		return 0, false
	}
	return *env.Code, true
}

// --- Lightweight multi-storefront catalog router ---

var (
	catIndexJS   = regexp.MustCompile(`/assets/index~[^"']+\.js`)
	catJWTPat    = regexp.MustCompile(`eyJ[A-Za-z0-9_\-=]+\.[A-Za-z0-9_\-=]+\.[A-Za-z0-9_\-=]+`)
	catRegionPat = regexp.MustCompile(`^[a-z]{2}$`)
	catIDPat     = regexp.MustCompile(`^[0-9]+$`)
)

type nativeCatalog struct {
	client *http.Client
	webURL string
	apiURL string

	tokenMu sync.Mutex
	jwt     string
	jwtAt   time.Time

	mu      sync.Mutex
	answers map[string]catAnswer
	flights map[string]*catFlight
	sem     chan struct{}
}

type catAnswer struct {
	serves bool
	until  time.Time
}

type catFlight struct {
	done          chan struct{}
	serves, known bool
}

func newNativeCatalog(client *http.Client) *nativeCatalog {
	return &nativeCatalog{
		client:  client,
		webURL:  "https://music.apple.com",
		apiURL:  "https://amp-api.music.apple.com",
		answers: map[string]catAnswer{},
		flights: map[string]*catFlight{},
		sem:     make(chan struct{}, 4),
	}
}

func (c *nativeCatalog) servingRegions(ctx context.Context, regions map[string]bool, adamID string) map[string]bool {
	if !catIDPat.MatchString(adamID) {
		return nil
	}
	flights := map[string]*catFlight{}
	for r := range regions {
		flights[r] = c.probe(r, adamID)
	}
	out := map[string]bool{}
	known := 0
	for r, f := range flights {
		select {
		case <-f.done:
		case <-ctx.Done():
			continue
		}
		if f.known {
			known++
			out[r] = f.serves
		}
	}
	if known == 0 {
		return nil
	}
	return out
}

func (c *nativeCatalog) probe(region, adamID string) *catFlight {
	key := region + "/" + adamID
	c.mu.Lock()
	defer c.mu.Unlock()
	if a, ok := c.answers[key]; ok && time.Now().Before(a.until) {
		f := &catFlight{done: make(chan struct{}), serves: a.serves, known: true}
		close(f.done)
		return f
	}
	if f := c.flights[key]; f != nil {
		return f
	}
	f := &catFlight{done: make(chan struct{})}
	c.flights[key] = f
	go func() {
		serves, err := c.ask(region, adamID)
		c.mu.Lock()
		if err == nil {
			f.serves, f.known = serves, true
			ttl := 24 * time.Hour
			if !serves {
				ttl = 5 * time.Minute
			}
			c.answers[key] = catAnswer{serves: serves, until: time.Now().Add(ttl)}
		}
		delete(c.flights, key)
		c.mu.Unlock()
		close(f.done)
	}()
	return f
}

func (c *nativeCatalog) ask(region, adamID string) (bool, error) {
	if !catRegionPat.MatchString(region) {
		return false, fmt.Errorf("region %q", region)
	}
	c.sem <- struct{}{}
	defer func() { <-c.sem }()
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	tok, err := c.token(ctx)
	if err != nil {
		return false, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, c.apiURL+"/v1/catalog/"+region+"/songs/"+adamID, nil)
	if err != nil {
		return false, err
	}
	req.Header.Set("Authorization", "Bearer "+tok)
	req.Header.Set("Origin", "https://music.apple.com")
	resp, err := c.client.Do(req)
	if err != nil {
		return false, err
	}
	defer resp.Body.Close()
	if resp.StatusCode == http.StatusNotFound {
		return false, nil
	}
	if resp.StatusCode != http.StatusOK {
		return false, fmt.Errorf("catalog HTTP %d", resp.StatusCode)
	}
	var body struct {
		Data []json.RawMessage `json:"data"`
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, 4<<20)).Decode(&body); err != nil {
		return false, err
	}
	return len(body.Data) > 0, nil
}

func (c *nativeCatalog) token(ctx context.Context) (string, error) {
	c.tokenMu.Lock()
	defer c.tokenMu.Unlock()
	if c.jwt != "" && time.Since(c.jwtAt) < 24*time.Hour {
		return c.jwt, nil
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, c.webURL, nil)
	if err != nil {
		return "", err
	}
	resp, err := c.client.Do(req)
	if err != nil {
		return "", err
	}
	htmlBytes, err := io.ReadAll(io.LimitReader(resp.Body, 4<<20))
	resp.Body.Close()
	if err != nil {
		return "", err
	}
	jsPath := catIndexJS.FindString(string(htmlBytes))
	if jsPath == "" {
		return "", errors.New("index js bundle not found")
	}
	req2, err := http.NewRequestWithContext(ctx, http.MethodGet, c.webURL+jsPath, nil)
	if err != nil {
		return "", err
	}
	resp2, err := c.client.Do(req2)
	if err != nil {
		return "", err
	}
	jsBytes, err := io.ReadAll(io.LimitReader(resp2.Body, 32<<20))
	resp2.Body.Close()
	if err != nil {
		return "", err
	}
	jwt := catJWTPat.FindString(string(jsBytes))
	if jwt == "" {
		return "", errors.New("developer token not found")
	}
	c.jwt = jwt
	c.jwtAt = time.Now()
	return jwt, nil
}
