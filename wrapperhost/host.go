package wrapperhost

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/AMDL-Web/amcore-go/amhelper"
)

const (
	localGuestPort      = 12340
	defaultReadyTimeout = 45 * time.Second
	defaultIdleTimeout  = 5 * time.Minute
)

// Error carries one of the standard error codes host apps pass on to their
// interfaces: signIn, setup, unavailable, unsupported, or internal.
type Error struct {
	Code    string `json:"code"`
	Message string `json:"message"`
}

func (e *Error) Error() string { return e.Message }

// Account describes one Apple Music account registered on a wrapper.
type Account struct {
	ID     string `json:"id"`
	Name   string `json:"name,omitempty"`
	Region string `json:"region,omitempty"`
	Ready  bool   `json:"ready"`
}

// Status describes the active wrapper's state.
type Status struct {
	Mode     string    `json:"mode"` // "local" | "remote" | "none"
	Ready    bool      `json:"ready"`
	Regions  []string  `json:"regions"`
	Accounts []Account `json:"accounts"`
}

// RemoteProbe describes a remote wrapper inspected without modifying the host's
// active configuration or stopping a running local wrapper.
type RemoteProbe struct {
	URL             string    `json:"url"`
	Ready           bool      `json:"ready"`
	StatusSupported bool      `json:"statusSupported"`
	Regions         []string  `json:"regions"`
	Accounts        []Account `json:"accounts"`
}

// Token describes a media-user-token fetched from a wrapper.
type Token struct {
	Token   string `json:"token"`
	Region  string `json:"region"`
	Account string `json:"account"`
	// Instance is the wrapper's canonical instance ID for the account, when
	// the wrapper has IDs. Selectors may instead be Apple IDs; this is the ID
	// to keep for exact later refreshes.
	Instance string `json:"instance,omitempty"`
	Source   string `json:"source"` // "local" | "remote"
	Next     int64  `json:"next,omitempty"`
}

// Endpoint is the active wrapper endpoint.
type Endpoint struct {
	URL  string
	Key  string
	Mode string
}

// Config selects the wrapper the host uses. Mode is "auto", "local", or
// "remote". Automatic uses the remote address when one is set, otherwise the
// local native-lite runtime (or macOS amdl-vz fallback). ArtifactRoots are
// directories to search for native-runtime/native-lite-server or bin/amdl-vz;
// the runtime directory itself may also be passed as a root. LocalAccount
// optionally selects which locally stored Apple ID account the single local
// native-lite-server should serve. SignInWindowCommand optionally supplies the
// command prefix (e.g. [amhelper, "--signin-window"]) used by ShowSignIn to
// show a cross-platform native sign-in window.
type Config struct {
	DataDir             string
	ArtifactRoots       []string
	SignInAppRoots      []string
	SignInWindowCommand []string
	Mode                string
	RemoteURL           string
	RemoteKey           string
	LocalAccount        string
}

// AmhelperServer is the embedded amcore-go/amhelper server the host keeps in
// sync. amhelper.Server implements it.
type AmhelperServer interface {
	Base() string
	Close() error
	SetWrapper(wrapperURL, wrapperKey string) error
}

// Options customizes a Host. The zero values are the production behavior.
type Options struct {
	// HTTPClient is used for ordinary wrapper requests.
	HTTPClient *http.Client
	// AppleTestURL is passed to the embedded amhelper for tests that stand in
	// for Apple's CDN. Empty reads AMHELPER_APPLE, as amhelper's users did.
	AppleTestURL string
	// StartAmhelper is injectable so host apps and tests can stand in for the
	// embedded server. The default is amhelper.Start.
	StartAmhelper func(amhelper.Config) (AmhelperServer, error)
	// ReadyTimeout bounds one local amdl-vz boot.
	ReadyTimeout time.Duration
	// IdleTimeout is how long the local wrapper may sit unused before it is
	// shut down.
	IdleTimeout time.Duration
}

// startCall is one local amdl-vz boot in progress.
type startCall struct {
	done chan struct{}
	err  error
}

// Host coordinates remote and local wrapper backends. It is safe for
// concurrent use.
type Host struct {
	mu            sync.Mutex
	client        *http.Client
	cfg           Config
	appleTestURL  string
	startAmhelper func(amhelper.Config) (AmhelperServer, error)
	readyTimeout  time.Duration
	idleTimeout   time.Duration

	amSrv        AmhelperServer
	amWrapperURL string
	amWrapperKey string

	localCmd      *exec.Cmd
	localStdin    io.WriteCloser
	localNative   *nativeRun
	localRegion   string
	localLogins   map[string]*localNativeLogin
	localRegMu    sync.Mutex
	localBackend  string
	localURL      string
	localKey      string
	localDone     chan struct{}
	localStarting *startCall
	localEpoch    int
	idleTimer     *time.Timer
	busyCount     int
	closed        bool

	lb *loopbackHTTP
}

var (
	localGOOS   = runtime.GOOS
	localGOARCH = runtime.GOARCH
)

// New creates a host and its loopback sign-in server. No wrapper or embedded
// amhelper starts until Configure, AmhelperBase, or a wrapper operation asks.
func New(opts Options) (*Host, error) {
	client := opts.HTTPClient
	if client == nil {
		client = &http.Client{Timeout: 30 * time.Second}
	}
	start := opts.StartAmhelper
	if start == nil {
		start = func(cfg amhelper.Config) (AmhelperServer, error) { return amhelper.Start(cfg) }
	}
	ready := opts.ReadyTimeout
	if ready <= 0 {
		ready = defaultReadyTimeout
	}
	idle := opts.IdleTimeout
	if idle <= 0 {
		idle = defaultIdleTimeout
	}
	apple := opts.AppleTestURL
	if apple == "" {
		apple = os.Getenv("AMHELPER_APPLE")
	}
	h := &Host{
		client:        client,
		appleTestURL:  apple,
		startAmhelper: start,
		readyTimeout:  ready,
		idleTimeout:   idle,
	}
	lb, err := newLoopbackHTTP(h)
	if err != nil {
		return nil, err
	}
	h.lb = lb
	return h, nil
}

func normalizeConfig(cfg Config) Config {
	cfg.DataDir = strings.TrimSpace(cfg.DataDir)
	cfg.Mode = strings.ToLower(strings.TrimSpace(cfg.Mode))
	if cfg.Mode == "" {
		cfg.Mode = "auto"
	}
	cfg.RemoteURL = strings.TrimRight(strings.TrimSpace(cfg.RemoteURL), "/")
	if cfg.RemoteURL != "" {
		if normalized, err := NormalizeRemoteURL(cfg.RemoteURL); err == nil {
			cfg.RemoteURL = normalized
		}
	}
	cfg.RemoteKey = strings.TrimSpace(cfg.RemoteKey)
	cfg.LocalAccount = strings.TrimSpace(cfg.LocalAccount)
	cfg.ArtifactRoots = append([]string(nil), cfg.ArtifactRoots...)
	cfg.SignInAppRoots = append([]string(nil), cfg.SignInAppRoots...)
	cfg.SignInWindowCommand = append([]string(nil), cfg.SignInWindowCommand...)
	return cfg
}

func sameArtifactRoots(a, b []string) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

// Configure selects the wrapper backend and points the embedded amhelper at
// the endpoint already active. Local amdl-vz still does not boot until an
// operation needs it.
func (h *Host) Configure(cfg Config) error {
	cfg = normalizeConfig(cfg)
	h.mu.Lock()
	if h.closed {
		h.mu.Unlock()
		return errors.New("wrapper host closed")
	}
	dirChanged := cfg.DataDir != h.cfg.DataDir
	h.cfg = cfg
	activeMode := h.resolvedModeLocked()
	stopNative := false
	if activeMode == "local" && h.localNative != nil {
		if dirChanged {
			stopNative = true
		} else if cfg.LocalAccount != "" &&
			!strings.EqualFold(cfg.LocalAccount, h.localNative.accountID) &&
			(h.localNative.accountName == "" || !strings.EqualFold(cfg.LocalAccount, h.localNative.accountName)) {
			stopNative = true
		}
	}
	var activeURL, activeKey string
	switch activeMode {
	case "remote":
		activeURL, activeKey = cfg.RemoteURL, cfg.RemoteKey
	case "local":
		if !stopNative {
			activeURL, activeKey = h.localURL, h.localKey
		}
	}
	oldSrv := h.amSrv
	if dirChanged && oldSrv != nil {
		h.amSrv = nil
		h.amWrapperURL, h.amWrapperKey = "", ""
	}
	h.mu.Unlock()

	if dirChanged && oldSrv != nil {
		_ = oldSrv.Close()
	}
	if activeMode != "local" {
		h.stopLocal()
	} else if stopNative {
		h.stopLocalServerOnly(false)
	}
	// Configuring is passive: host apps ask it often while drawing their
	// settings. The embedded server starts when playback or an account needs
	// it; one already running follows the new endpoint at once.
	h.mu.Lock()
	running := h.amSrv != nil
	h.mu.Unlock()
	if !running {
		return nil
	}
	return h.syncAmhelper(activeURL, activeKey)
}

func (h *Host) resolvedModeLocked() string {
	switch h.cfg.Mode {
	case "none":
		return "none"
	case "remote":
		if h.cfg.RemoteURL != "" {
			return "remote"
		}
		return "none"
	case "local":
		if h.localArtifactsPresentLocked() {
			return "local"
		}
		return "none"
	default: // "auto"
		if h.cfg.RemoteURL != "" {
			return "remote"
		}
		if h.localArtifactsPresentLocked() {
			return "local"
		}
		return "none"
	}
}

// Mode reports the backend currently selected: local, remote, or none.
func (h *Host) Mode() string {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.resolvedModeLocked()
}

// LocalSupported reports whether a local wrapper backend (native runtime or
// macOS arm64 amdl-vz virtualization) is available with its required artifacts.
func (h *Host) LocalSupported() bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.localArtifactsPresentLocked()
}

// LocalBackend reports which local wrapper backend is available: "native",
// "vz", or "" when none is installed.
func (h *Host) LocalBackend() string {
	h.mu.Lock()
	defer h.mu.Unlock()
	kind, _, _, _ := h.localBackendLocked()
	return kind
}

func firstEnv(names ...string) string {
	for _, name := range names {
		if v := strings.TrimSpace(os.Getenv(name)); v != "" {
			return v
		}
	}
	return ""
}

func (h *Host) artifactRootsLocked() []string {
	roots := append([]string(nil), h.cfg.ArtifactRoots...)
	if h.cfg.DataDir != "" {
		roots = append(roots, h.cfg.DataDir)
	}
	if exe, err := os.Executable(); err == nil {
		exeDir := filepath.Dir(exe)
		roots = append(roots, exeDir, filepath.Dir(exeDir))
	}
	out := roots[:0]
	seen := map[string]bool{}
	for _, root := range roots {
		root = strings.TrimSpace(root)
		if root == "" || seen[root] {
			continue
		}
		seen[root] = true
		out = append(out, root)
	}
	return out
}

// localPathsLocked resolves the amdl-vz runner and guest runtime. Environment
// variables are explicit overrides; the artifact roots are the injectable
// application locations.
func (h *Host) localPathsLocked() (vzBin, kernelPath, initrdPath string) {
	if envBin := firstEnv("WRAPPERHOST_VZ_BIN", "AMHELPER_VZ_BIN"); envBin != "" {
		vzBin = envBin
	}
	runtimeDirs := []string{}
	if envRT := firstEnv("WRAPPERHOST_VZ_RUNTIME", "AMHELPER_VZ_RUNTIME"); envRT != "" {
		runtimeDirs = append(runtimeDirs, envRT)
	}
	for _, root := range h.artifactRootsLocked() {
		if vzBin == "" {
			for _, cand := range []string{filepath.Join(root, "bin", "amdl-vz"), filepath.Join(root, "amdl-vz")} {
				if isExecutableFile(cand) {
					vzBin = cand
					break
				}
			}
		}
		runtimeDirs = append(runtimeDirs, filepath.Join(root, "vz-runtime"), root)
	}
	for _, rt := range runtimeDirs {
		k := filepath.Join(rt, "Image")
		i := filepath.Join(rt, "amdl-vz-initramfs.cpio.gz")
		if isRegularFile(k) && isRegularFile(i) {
			kernelPath, initrdPath = k, i
			break
		}
	}
	return vzBin, kernelPath, initrdPath
}

func nativeExeNames(base string) []string {
	if localGOOS == "windows" {
		return []string{base + ".exe", base}
	}
	return []string{base}
}

// localNativePathsLocked resolves the native-lite-server binary and runtime
// directory directly (without wrapper-manager). Works across macOS, Linux, and
// Windows.
func (h *Host) localNativePathsLocked() (serverBin, runtimeDir string) {
	runtimeDirs := []string{}
	if envRT := firstEnv("WRAPPERHOST_NATIVE_RUNTIME", "AMHELPER_NATIVE_RUNTIME"); envRT != "" {
		runtimeDirs = append(runtimeDirs, envRT)
	}
	serverNames := nativeExeNames("native-lite-server")
	for _, root := range h.artifactRootsLocked() {
		runtimeDirs = append(runtimeDirs,
			filepath.Join(root, "native-runtime"),
			filepath.Join(root, "native-lite"),
			root,
		)
	}
	for _, rt := range runtimeDirs {
		for _, name := range serverNames {
			cand := filepath.Join(rt, name)
			if isExecutableFile(cand) {
				return cand, rt
			}
		}
	}
	return "", ""
}

// localBackendLocked selects the local backend according to
// WRAPPERHOST_LOCAL_BACKEND ("auto" prefers native and falls back to vz on
// darwin/arm64; "native" and "vz" force one backend).
func (h *Host) localBackendLocked() (kind, bin, arg1, arg2 string) {
	pref := strings.ToLower(strings.TrimSpace(os.Getenv("WRAPPERHOST_LOCAL_BACKEND")))
	if pref != "vz" {
		if srv, rt := h.localNativePathsLocked(); srv != "" && rt != "" {
			return "native", srv, rt, ""
		}
	}
	if pref != "native" && localGOOS == "darwin" && localGOARCH == "arm64" {
		vzBin, kernelPath, initrdPath := h.localPathsLocked()
		if vzBin != "" && kernelPath != "" && initrdPath != "" && isExecutableFile(vzBin) {
			return "vz", vzBin, kernelPath, initrdPath
		}
	}
	return "", "", "", ""
}

func (h *Host) isLocalNative() bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.resolvedModeLocked() != "local" {
		return false
	}
	kind, _, _, _ := h.localBackendLocked()
	return kind == "native"
}

func (h *Host) localArtifactsPresentLocked() bool {
	kind, _, _, _ := h.localBackendLocked()
	return kind != ""
}

func isRegularFile(path string) bool {
	st, err := os.Stat(path)
	return err == nil && st.Mode().IsRegular()
}

func isExecutableFile(path string) bool {
	st, err := os.Stat(path)
	if err != nil || !st.Mode().IsRegular() {
		return false
	}
	if localGOOS == "windows" || runtime.GOOS == "windows" {
		return true
	}
	return (st.Mode() & 0o111) != 0
}

// AmhelperBase ensures the embedded amhelper server is running and returns its
// secret-prefixed loopback base URL.
func (h *Host) AmhelperBase() (string, error) {
	h.mu.Lock()
	if h.amSrv != nil {
		base := h.amSrv.Base()
		h.mu.Unlock()
		return base, nil
	}
	activeURL, activeKey := h.activeEndpointLocked()
	h.mu.Unlock()

	if err := h.syncAmhelper(activeURL, activeKey); err != nil {
		return "", err
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.amSrv == nil {
		return "", errors.New("amhelper server unavailable")
	}
	return h.amSrv.Base(), nil
}

func (h *Host) activeEndpointLocked() (baseURL, apiKey string) {
	switch h.resolvedModeLocked() {
	case "remote":
		return h.cfg.RemoteURL, h.cfg.RemoteKey
	case "local":
		return h.localURL, h.localKey
	default:
		return "", ""
	}
}

func (h *Host) syncAmhelper(wrapperURL, wrapperKey string) error {
	h.mu.Lock()
	srv := h.amSrv
	dataDir := h.cfg.DataDir
	appleURL := h.appleTestURL
	if srv != nil && h.amWrapperURL == wrapperURL && h.amWrapperKey == wrapperKey {
		h.mu.Unlock()
		return nil
	}
	h.mu.Unlock()

	if srv != nil {
		if err := srv.SetWrapper(wrapperURL, wrapperKey); err != nil {
			return err
		}
		h.mu.Lock()
		if h.amSrv == srv {
			h.amWrapperURL, h.amWrapperKey = wrapperURL, wrapperKey
		}
		h.mu.Unlock()
		return nil
	}

	var cacheDir, coversDir, uploadsDir string
	if dataDir != "" {
		cacheDir = filepath.Join(dataDir, "lossless")
		coversDir = dataDir
		uploadsDir = filepath.Join(dataDir, "uploads")
	}
	started, err := h.startAmhelper(amhelper.Config{
		Wrapper: wrapperURL,
		Token:   wrapperKey,
		Cache:   cacheDir,
		Covers:  coversDir,
		Uploads: uploadsDir,
		Apple:   appleURL,
	})
	if err != nil {
		return err
	}
	h.mu.Lock()
	if h.amSrv != nil {
		currentURL, currentKey := h.amWrapperURL, h.amWrapperKey
		h.mu.Unlock()
		_ = started.Close()
		return h.syncAmhelper(currentURL, currentKey)
	}
	h.amSrv = started
	h.amWrapperURL, h.amWrapperKey = wrapperURL, wrapperKey
	h.mu.Unlock()
	return nil
}

// Endpoint returns the active wrapper endpoint, starting local amdl-vz on
// demand when local mode is selected.
func (h *Host) Endpoint(ctx context.Context) (Endpoint, error) {
	for {
		h.mu.Lock()
		mode := h.resolvedModeLocked()
		switch mode {
		case "remote":
			ep := Endpoint{URL: h.cfg.RemoteURL, Key: h.cfg.RemoteKey, Mode: mode}
			h.mu.Unlock()
			return ep, nil
		case "local":
			kind, _, _, _ := h.localBackendLocked()
			if kind == "native" {
				h.mu.Unlock()
				return h.ensureLocalNativeEndpoint(ctx, "")
			}
			if h.localURL != "" && h.localCmd != nil {
				ep := Endpoint{URL: h.localURL, Key: h.localKey, Mode: mode}
				h.resetIdleTimerLocked()
				h.mu.Unlock()
				return ep, nil
			}
			starting := h.localStarting
			if starting == nil {
				starting = &startCall{done: make(chan struct{})}
				h.localStarting = starting
				h.mu.Unlock()
				err := h.startLocal(ctx)
				starting.err = err
				close(starting.done)
				h.mu.Lock()
				if h.localStarting == starting {
					h.localStarting = nil
				}
				h.mu.Unlock()
				if err != nil {
					return Endpoint{}, err
				}
				continue
			}
			h.mu.Unlock()
			select {
			case <-starting.done:
				if starting.err != nil {
					return Endpoint{}, starting.err
				}
			case <-ctx.Done():
				return Endpoint{}, ctx.Err()
			}
		default:
			h.mu.Unlock()
			return Endpoint{}, &Error{Code: "setup", Message: "no wrapper configured and local virtualization is unavailable"}
		}
	}
}

func (h *Host) startLocal(ctx context.Context) error {
	h.mu.Lock()
	if h.closed {
		h.mu.Unlock()
		return errors.New("wrapper host closed")
	}
	if h.localURL != "" && h.localCmd != nil {
		h.resetIdleTimerLocked()
		h.mu.Unlock()
		return nil
	}
	epoch := h.localEpoch
	kind, binPath, arg1, arg2 := h.localBackendLocked()
	if kind == "" {
		h.mu.Unlock()
		return &Error{Code: "unsupported", Message: "local wrapper runtime artifacts not found"}
	}
	accountsDir := filepath.Join(h.cfg.DataDir, "wrapper-accounts")
	if h.cfg.DataDir == "" {
		accountsDir = filepath.Join(os.TempDir(), "amhelper-wrapper-accounts")
	}
	h.mu.Unlock()

	if err := os.MkdirAll(accountsDir, 0o700); err != nil {
		return fmt.Errorf("create wrapper accounts dir: %w", err)
	}
	port, err := pickFreePort()
	if err != nil {
		return err
	}
	var keyRaw [32]byte
	if _, err := rand.Read(keyRaw[:]); err != nil {
		return fmt.Errorf("generate local wrapper key: %w", err)
	}
	localKey := base64.RawURLEncoding.EncodeToString(keyRaw[:])

	var cmd *exec.Cmd
	var stdin io.WriteCloser
	args := []string{
		"-kernel", arg1,
		"-initrd", arg2,
		"-accounts-dir", accountsDir,
		"-host-port", strconv.Itoa(port),
		"-guest-port", strconv.Itoa(localGuestPort),
		"-rosetta",
	}
	cmd = exec.Command(binPath, args...)
	cmd.Env = append(os.Environ(), "AMDL_VZ_API_KEY="+localKey)
	stdin, err = cmd.StdinPipe()
	if err != nil {
		return fmt.Errorf("amdl-vz stdin pipe: %w", err)
	}
	cmd.Stdout = os.Stderr
	cmd.Stderr = os.Stderr
	if err := cmd.Start(); err != nil {
		if stdin != nil {
			_ = stdin.Close()
		}
		return fmt.Errorf("start local %s wrapper: %w", kind, err)
	}

	done := make(chan struct{})
	baseURL := fmt.Sprintf("http://127.0.0.1:%d", port)
	go func() {
		_ = cmd.Wait()
		close(done)
		h.mu.Lock()
		if h.localCmd == cmd {
			h.localCmd = nil
			h.localStdin = nil
			h.localBackend = ""
			h.localURL = ""
			h.localKey = ""
			h.localDone = nil
		}
		h.mu.Unlock()
	}()

	waitCtx, cancel := context.WithTimeout(ctx, h.readyTimeout)
	defer cancel()
	ticker := time.NewTicker(250 * time.Millisecond)
	defer ticker.Stop()
	ready := false
	for !ready {
		select {
		case <-done:
			return fmt.Errorf("local %s wrapper exited before becoming ready", kind)
		case <-waitCtx.Done():
			if stdin != nil {
				_ = stdin.Close()
			}
			if cmd.Process != nil {
				_ = cmd.Process.Kill()
			}
			return fmt.Errorf("timed out waiting for local wrapper: %w", waitCtx.Err())
		case <-ticker.C:
			req, _ := http.NewRequestWithContext(waitCtx, http.MethodGet, baseURL+"/status", nil)
			req.Header.Set("Authorization", "Bearer "+localKey)
			if resp, rerr := h.client.Do(req); rerr == nil {
				raw, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
				_ = resp.Body.Close()
				if resp.StatusCode == http.StatusOK && localStatusReady(raw) {
					ready = true
				}
			}
		}
	}

	h.mu.Lock()
	if h.closed || h.localEpoch != epoch || h.resolvedModeLocked() != "local" {
		h.mu.Unlock()
		if stdin != nil {
			_ = stdin.Close()
		}
		if cmd.Process != nil {
			_ = cmd.Process.Kill()
		}
		return errors.New("local wrapper start was superseded")
	}
	h.localCmd = cmd
	h.localStdin = stdin
	h.localBackend = kind
	h.localURL = baseURL
	h.localKey = localKey
	h.localDone = done
	h.resetIdleTimerLocked()
	h.mu.Unlock()

	if err := h.syncAmhelper(baseURL, localKey); err != nil {
		log.Printf("sync amhelper with local wrapper: %v", err)
	}
	return nil
}

func (h *Host) localActiveLocked() bool {
	return h.localNative != nil || h.localCmd != nil
}

// HoldBusy keeps the local wrapper from its idle shutdown until the returned
// function is called. It is used by the sign-in page and may be used around
// playback work that depends on the wrapper.
func (h *Host) HoldBusy() func() {
	h.mu.Lock()
	h.busyCount++
	if h.idleTimer != nil {
		h.idleTimer.Stop()
	}
	h.mu.Unlock()
	var once sync.Once
	return func() {
		once.Do(func() {
			h.mu.Lock()
			h.busyCount--
			if h.busyCount < 0 {
				h.busyCount = 0
			}
			if h.busyCount == 0 && h.localActiveLocked() {
				h.resetIdleTimerLocked()
			}
			h.mu.Unlock()
		})
	}
}

func (h *Host) resetIdleTimerLocked() {
	if !h.localActiveLocked() || h.busyCount > 0 {
		return
	}
	d := h.idleTimeout
	if d <= 0 {
		d = defaultIdleTimeout
	}
	if h.idleTimer != nil {
		h.idleTimer.Reset(d)
		return
	}
	h.idleTimer = time.AfterFunc(d, func() {
		h.mu.Lock()
		busy := h.busyCount > 0 || !h.localActiveLocked()
		backend := h.localBackend
		h.mu.Unlock()
		if !busy {
			log.Printf("local %s wrapper idle; shutting down", backend)
			h.stopLocal()
		}
	})
}

// StopLocal shuts the local wrapper down. It is a no-op in remote mode or when
// the local wrapper was never started.
func (h *Host) StopLocal() { h.stopLocal() }

func (h *Host) stopLocal() {
	h.abortAllLocalNativeLogins()
	h.stopLocalServerOnly(true)
}

func (h *Host) stopLocalServerOnly(graceful bool) {
	h.mu.Lock()
	h.localEpoch++
	native := h.localNative
	cmd := h.localCmd
	stdin := h.localStdin
	baseURL := h.localURL
	apiKey := h.localKey
	done := h.localDone
	if h.idleTimer != nil {
		h.idleTimer.Stop()
		h.idleTimer = nil
	}
	h.localNative = nil
	h.localRegion = ""
	h.localCmd = nil
	h.localStdin = nil
	h.localBackend = ""
	h.localURL = ""
	h.localKey = ""
	h.localDone = nil
	h.mu.Unlock()

	if native != nil {
		native.end(graceful)
		<-native.done
	}
	if cmd == nil {
		return
	}
	if baseURL != "" {
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		req, _ := http.NewRequestWithContext(ctx, http.MethodPost, baseURL+"/shutdown", nil)
		if apiKey != "" {
			req.Header.Set("Authorization", "Bearer "+apiKey)
		}
		if resp, err := h.client.Do(req); err == nil {
			_, _ = io.Copy(io.Discard, resp.Body)
			_ = resp.Body.Close()
		}
		cancel()
	}
	if stdin != nil {
		_ = stdin.Close()
	}
	if done != nil {
		select {
		case <-done:
		case <-time.After(5 * time.Second):
			if cmd.Process != nil {
				_ = cmd.Process.Kill()
			}
		}
	}
}

// Close shuts down the sign-in server, the local wrapper, and the embedded
// amhelper server.
func (h *Host) Close() {
	h.mu.Lock()
	if h.closed {
		h.mu.Unlock()
		return
	}
	h.closed = true
	srv := h.amSrv
	h.amSrv = nil
	h.mu.Unlock()

	if h.lb != nil {
		h.lb.close()
	}
	h.stopLocal()
	if srv != nil {
		_ = srv.Close()
	}
}

func (h *Host) doWrapperJSON(ctx context.Context, method, baseURL, apiKey, path string, reqBody any, out any) (int, []byte, error) {
	var rd io.Reader
	if reqBody != nil {
		raw, err := json.Marshal(reqBody)
		if err != nil {
			return 0, nil, err
		}
		rd = bytes.NewReader(raw)
	}
	req, err := http.NewRequestWithContext(ctx, method, strings.TrimRight(baseURL, "/")+path, rd)
	if err != nil {
		return 0, nil, err
	}
	if reqBody != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	if apiKey != "" {
		req.Header.Set("Authorization", "Bearer "+apiKey)
	}
	resp, err := h.client.Do(req)
	if err != nil {
		return 0, nil, err
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(io.LimitReader(resp.Body, 4<<20))
	if err != nil {
		return resp.StatusCode, nil, err
	}
	if out != nil && len(body) > 0 {
		_ = json.Unmarshal(body, out)
	}
	return resp.StatusCode, body, nil
}

// Status reports the active wrapper's state. It does not boot a stopped local
// wrapper just to answer a passive probe.
func (h *Host) Status(ctx context.Context) (Status, error) {
	mode := h.Mode()
	if mode == "none" {
		return Status{Mode: "none", Ready: false, Regions: []string{}, Accounts: []Account{}}, nil
	}
	h.mu.Lock()
	var baseURL, apiKey string
	switch mode {
	case "remote":
		baseURL, apiKey = h.cfg.RemoteURL, h.cfg.RemoteKey
	case "local":
		baseURL, apiKey = h.localURL, h.localKey
	}
	h.mu.Unlock()

	if mode == "local" && baseURL == "" {
		return Status{Mode: "local", Ready: false, Regions: []string{}, Accounts: []Account{}}, nil
	}
	if mode == "local" && h.isLocalNative() {
		region, ok := h.probeNativeStatus(ctx, baseURL)
		if !ok {
			return Status{Mode: "local", Ready: false, Regions: []string{}, Accounts: h.listLocalAccounts()}, nil
		}
		regions := []string{}
		if region != "" {
			regions = []string{region}
		}
		return Status{Mode: "local", Ready: true, Regions: regions, Accounts: h.listLocalAccounts()}, nil
	}

	var env struct {
		Code int    `json:"code"`
		Msg  string `json:"msg"`
		Data struct {
			Ready     bool      `json:"ready"`
			Regions   []string  `json:"regions"`
			Instances []Account `json:"instances"`
		} `json:"data"`
	}
	code, _, err := h.doWrapperJSON(ctx, http.MethodGet, baseURL, apiKey, "/status", nil, &env)
	if err != nil || code >= 400 {
		return Status{Mode: mode, Ready: false, Regions: []string{}, Accounts: []Account{}}, err
	}
	regions := env.Data.Regions
	if regions == nil {
		regions = []string{}
	}
	accts := env.Data.Instances
	if accts == nil {
		accts = []Account{}
	}
	return Status{Mode: mode, Ready: env.Data.Ready, Regions: regions, Accounts: accts}, nil
}

// localStatusReady reports whether a 200 OK /status response from the local
// wrapper indicates boot is complete. wrapper-manager returns data.ready=false
// while persisted accounts from instances.json are still starting up; waiting
// for data.ready=true prevents the first Accounts/Token call after cold boot
// from racing startup. Responses without a data.ready field (minimal stubs or
// wrapper-lite) are treated as ready immediately.
func localStatusReady(body []byte) bool {
	var env struct {
		Data *struct {
			Ready *bool `json:"ready"`
		} `json:"data"`
	}
	if json.Unmarshal(body, &env) != nil || env.Data == nil || env.Data.Ready == nil {
		return true
	}
	return *env.Data.Ready
}

func accountsFromStatus(instances []Account, regions []string, name string) []Account {
	if len(instances) > 0 {
		out := make([]Account, len(instances))
		copy(out, instances)
		return out
	}
	if len(regions) > 0 {
		return []Account{{
			Name:   strings.TrimSpace(name),
			Region: strings.ToLower(strings.TrimSpace(regions[0])),
			Ready:  true,
		}}
	}
	return []Account{}
}

// NormalizeRemoteURL trims raw and prepends a default scheme when omitted:
// http:// for loopback, local/LAN hosts (localhost, *.local, *.lan, single-label
// hostnames, bare IPs) or explicit non-443 ports; https:// for public domains.
// Explicit non-HTTP schemes (e.g. ftp://) are rejected.
func NormalizeRemoteURL(raw string) (string, error) {
	s := strings.TrimSpace(raw)
	if s == "" {
		return "", &Error{Code: "setup", Message: "enter the wrapper address"}
	}
	if strings.Contains(s, "://") {
		lower := strings.ToLower(s)
		if !strings.HasPrefix(lower, "http://") && !strings.HasPrefix(lower, "https://") {
			return "", &Error{Code: "setup", Message: "wrapper address must start with http:// or https://"}
		}
	} else {
		s = defaultRemoteScheme(s) + "://" + strings.TrimLeft(s, "/")
	}
	u, err := url.Parse(s)
	if err != nil || u.Host == "" || strings.ContainsAny(u.Host, " \t\r\n") {
		return "", &Error{Code: "setup", Message: "invalid wrapper address"}
	}
	return strings.TrimRight(u.String(), "/"), nil
}

func defaultRemoteScheme(rawNoScheme string) string {
	u, err := url.Parse("http://" + strings.TrimLeft(rawNoScheme, "/"))
	if err != nil {
		return "https"
	}
	if port := u.Port(); port != "" {
		if port == "443" {
			return "https"
		}
		return "http"
	}
	host := strings.ToLower(u.Hostname())
	if host == "" {
		return "https"
	}
	if host == "localhost" ||
		strings.HasSuffix(host, ".localhost") ||
		strings.HasSuffix(host, ".local") ||
		strings.HasSuffix(host, ".lan") ||
		strings.HasSuffix(host, ".internal") ||
		strings.HasSuffix(host, ".home") ||
		!strings.Contains(host, ".") ||
		net.ParseIP(host) != nil {
		return "http"
	}
	return "https"
}

// ProbeRemote connects to remoteURL with optional remoteKey and reports its
// available accounts without changing the host's active configuration or
// stopping a running local wrapper. When remoteURL omits a scheme, ProbeRemote
// infers http:// or https:// and falls back to the other scheme if the first
// fails to connect.
func (h *Host) ProbeRemote(ctx context.Context, remoteURL, remoteKey string) (RemoteProbe, error) {
	trimmed := strings.TrimSpace(remoteURL)
	primary, err := NormalizeRemoteURL(trimmed)
	if err != nil {
		return RemoteProbe{}, err
	}
	key := strings.TrimSpace(remoteKey)
	if ctx == nil {
		ctx = context.Background()
	}

	probe, err := h.probeRemoteOnce(ctx, primary, key)
	if err == nil || strings.Contains(trimmed, "://") {
		return probe, err
	}
	// Only fall back to the alternate scheme on connection/TLS failures; an
	// explicit HTTP response (e.g. 401 rejected key) already reached the host.
	var he *Error
	if errors.As(err, &he) && he.Message != "can't reach the wrapper; check the wrapper address and key" {
		return probe, err
	}
	var alt string
	if strings.HasPrefix(primary, "https://") {
		alt = "http://" + strings.TrimPrefix(primary, "https://")
	} else {
		alt = "https://" + strings.TrimPrefix(primary, "http://")
	}
	if altProbe, altErr := h.probeRemoteOnce(ctx, alt, key); altErr == nil {
		return altProbe, nil
	}
	return probe, err
}

func (h *Host) probeRemoteOnce(ctx context.Context, baseURL, key string) (RemoteProbe, error) {
	var env struct {
		Code int    `json:"code"`
		Msg  string `json:"msg"`
		Data struct {
			Ready     *bool     `json:"ready"`
			Name      string    `json:"name"`
			Regions   []string  `json:"regions"`
			Instances []Account `json:"instances"`
		} `json:"data"`
	}
	code, _, err := h.doWrapperJSON(ctx, http.MethodGet, baseURL, key, "/status", nil, &env)
	if err != nil {
		return RemoteProbe{}, &Error{Code: "setup", Message: "can't reach the wrapper; check the wrapper address and key"}
	}
	switch {
	case code == http.StatusUnauthorized || code == http.StatusForbidden:
		return RemoteProbe{}, &Error{Code: "setup", Message: "wrapper rejected the key"}
	case code == http.StatusNotFound:
		// Reachable decrypt-only wrapper without a /status route.
		return RemoteProbe{
			URL:             baseURL,
			Ready:           true,
			StatusSupported: false,
			Regions:         []string{},
			Accounts:        []Account{},
		}, nil
	case code >= 400:
		msg := strings.TrimSpace(env.Msg)
		if msg == "" {
			msg = fmt.Sprintf("wrapper returned HTTP %d", code)
		}
		return RemoteProbe{}, &Error{Code: "setup", Message: msg}
	}
	regions := env.Data.Regions
	if regions == nil {
		regions = []string{}
	}
	accts := accountsFromStatus(env.Data.Instances, regions, env.Data.Name)
	ready := true
	if env.Data.Ready != nil {
		ready = *env.Data.Ready
	}
	return RemoteProbe{
		URL:             baseURL,
		Ready:           ready,
		StatusSupported: true,
		Regions:         regions,
		Accounts:        accts,
	}, nil
}

// Accounts lists the wrapper's accounts, starting the local wrapper when it
// is selected and stopped (local native mode reads stored accounts directly
// from disk without booting a process).
func (h *Host) Accounts(ctx context.Context) ([]Account, string, error) {
	mode := h.Mode()
	if mode == "none" {
		return []Account{}, "none", nil
	}
	if mode == "local" && h.isLocalNative() {
		return h.listLocalAccounts(), "local", nil
	}
	ep, err := h.Endpoint(ctx)
	if err != nil {
		return nil, mode, err
	}
	var env struct {
		Code int `json:"code"`
		Data struct {
			Name      string    `json:"name"`
			Regions   []string  `json:"regions"`
			Instances []Account `json:"instances"`
		} `json:"data"`
	}
	if _, _, err := h.doWrapperJSON(ctx, http.MethodGet, ep.URL, ep.Key, "/status", nil, &env); err != nil {
		return nil, ep.Mode, err
	}
	return accountsFromStatus(env.Data.Instances, env.Data.Regions, env.Data.Name), ep.Mode, nil
}

func (h *Host) fetchTokenFrom(ctx context.Context, baseURL, apiKey, source, account string) (Token, error) {
	q := ""
	account = strings.TrimSpace(account)
	if account != "" {
		q = "?instance=" + url.QueryEscape(account)
	}
	var env struct {
		Code int    `json:"code"`
		Msg  string `json:"msg"`
		Data struct {
			Token         string `json:"token"`
			MusicToken    string `json:"music_token"`
			MediaUserTok  string `json:"media_user_token"`
			Region        string `json:"region"`
			Storefront    string `json:"storefront"`
			StorefrontID  string `json:"storefront_id"`
			Account       string `json:"account"`
			Instance      string `json:"instance"`
			ID            string `json:"id"`
			NextRefreshAt int64  `json:"next_refresh_at"`
		} `json:"data"`
	}
	status, _, err := h.doWrapperJSON(ctx, http.MethodGet, baseURL, apiKey, "/token"+q, nil, &env)
	if err != nil {
		return Token{}, err
	}
	if status >= 400 || env.Code != 0 {
		msg := env.Msg
		if msg == "" {
			msg = fmt.Sprintf("wrapper token HTTP %d", status)
		}
		return Token{}, &Error{Code: "signIn", Message: msg}
	}
	tok := firstNonEmpty(env.Data.Token, env.Data.MusicToken, env.Data.MediaUserTok)
	reg := firstNonEmpty(env.Data.Region, env.Data.Storefront, env.Data.StorefrontID)
	acct := firstNonEmpty(env.Data.Account, env.Data.Instance, env.Data.ID, account)
	inst := firstNonEmpty(env.Data.Instance, env.Data.ID)
	if tok == "" {
		return Token{}, &Error{Code: "signIn", Message: "wrapper returned empty token"}
	}
	return Token{Token: tok, Region: reg, Account: acct, Instance: inst, Source: source, Next: env.Data.NextRefreshAt}, nil
}

// Wake ensures the active wrapper is reachable, starting the local wrapper if
// needed. It does not keep a remote Cloudflare wrapper awake beyond this one
// status request.
func (h *Host) Wake(ctx context.Context) error {
	ep, err := h.Endpoint(ctx)
	if err != nil {
		return err
	}
	_, _, err = h.doWrapperJSON(ctx, http.MethodGet, ep.URL, ep.Key, "/status", nil, nil)
	return err
}

type loginReply struct {
	Code int    `json:"code"`
	Msg  string `json:"msg"`
	Data struct {
		LoginID string `json:"loginId"`
	} `json:"data"`
}

func (h *Host) login(ctx context.Context, username, password, code string) (loginReply, Endpoint, error) {
	if h.isLocalNative() {
		return h.localNativeLoginStep(ctx, username, password, code)
	}
	ep, err := h.Endpoint(ctx)
	if err != nil {
		return loginReply{}, Endpoint{}, err
	}
	payload := map[string]string{
		"username": username,
		"password": password,
	}
	if strings.TrimSpace(code) != "" {
		payload["code"] = strings.TrimSpace(code)
	}
	// wrapper-manager login waits for Apple's answer, which can take much
	// longer than an ordinary wrapper request.
	loginClient := &http.Client{Timeout: 120 * time.Second}
	raw, _ := json.Marshal(payload)
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, strings.TrimRight(ep.URL, "/")+"/login", bytes.NewReader(raw))
	if err != nil {
		return loginReply{}, ep, err
	}
	req.Header.Set("Content-Type", "application/json")
	if ep.Key != "" {
		req.Header.Set("Authorization", "Bearer "+ep.Key)
	}
	resp, err := loginClient.Do(req)
	if err != nil {
		return loginReply{}, ep, err
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return loginReply{}, ep, err
	}
	var out loginReply
	if err := json.Unmarshal(body, &out); err != nil {
		return loginReply{}, ep, fmt.Errorf("decode login reply: %w", err)
	}
	return out, ep, nil
}

func pickFreePort() (int, error) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return 0, err
	}
	port := ln.Addr().(*net.TCPAddr).Port
	_ = ln.Close()
	return port, nil
}

func firstNonEmpty(vals ...string) string {
	for _, v := range vals {
		if strings.TrimSpace(v) != "" {
			return strings.TrimSpace(v)
		}
	}
	return ""
}
