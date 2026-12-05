package wrapperhost

import (
	"bufio"
	"context"
	"crypto/sha1"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

const (
	nativeMaxUsernameLen = 319
	nativeMaxPasswordLen = 700
	nativePollEvery      = 150 * time.Millisecond
	nativeCancelWait     = 10 * time.Second
	nativeLoginTimeout   = 90 * time.Second
	nativeTwoFactorDef   = 180
)

var (
	canonicalUUID = regexp.MustCompile(`^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$`)
	twoStepCode   = regexp.MustCompile(`^[0-9]{6}$`)
	// redactSecretPattern masks secret fields that diagnostic output might include.
	redactSecretPattern = regexp.MustCompile(`(?i)\b(music_token|media-user-token|media_user_token|developer_token|authorization|bearer|cookie|set-cookie|password|x-dsid|dsid|token)\s*[:=]\s*[^\s,;"]+`)
)

// InstanceID returns wrapper-manager's canonical UUIDv5 over the nil namespace
// so signed-in accounts keep stable directory names across migrations and hubs.
func InstanceID(username string) string {
	h := sha1.New()
	h.Write(make([]byte, 16))
	h.Write([]byte(username))
	b := h.Sum(nil)[:16]
	b[6] = b[6]&0x0f | 0x50
	b[8] = b[8]&0x3f | 0x80
	s := hex.EncodeToString(b)
	return s[:8] + "-" + s[8:12] + "-" + s[12:16] + "-" + s[16:20] + "-" + s[20:]
}

func nativeServerBinary(goos string) string {
	if goos == "windows" {
		return "native-lite-server.exe"
	}
	return "native-lite-server"
}

// nativeServeArgs builds the unified CLI protocol v2 server arguments.
// All three platforms (Linux, Windows, macOS) use the exact same arguments.
func nativeServeArgs(runtimeDir, sessionDir string, port int, proxy string) []string {
	args := []string{
		"--runtime-dir", runtimeDir,
		"--base-dir", sessionDir,
		"--host", "127.0.0.1",
		"--port", strconv.Itoa(port),
	}
	if proxy = strings.TrimSpace(proxy); proxy != "" {
		args = append(args, "--proxy", proxy)
	}
	return args
}

// nativeAuthArgs builds the unified CLI protocol v2 authentication arguments.
// All three platforms (Linux, Windows, macOS) use the exact same arguments.
func nativeAuthArgs(runtimeDir, sessionDir, proxy string) []string {
	args := []string{
		"--runtime-dir", runtimeDir,
		"--base-dir", sessionDir,
		"--authenticate",
	}
	if proxy = strings.TrimSpace(proxy); proxy != "" {
		args = append(args, "--proxy", proxy)
	}
	return args
}

func checkNativeCredentials(username, password string) string {
	if username == "" || password == "" {
		return "missing username or password"
	}
	if len(username) > nativeMaxUsernameLen {
		return "username exceeds maximum length"
	}
	if len(password) > nativeMaxPasswordLen {
		return "password exceeds maximum length"
	}
	if strings.ContainsAny(username, "\x00\r\n") {
		return "the username must not contain a NUL or a line break"
	}
	if strings.ContainsAny(password, "\x00\r\n") {
		return "the password must not contain a NUL or a line break"
	}
	return ""
}

func formatNativeAuthCredentials(username, password string) ([]byte, error) {
	raw, err := json.Marshal(struct {
		Username string `json:"username"`
		Password string `json:"password"`
	}{Username: username, Password: password})
	if err != nil {
		return nil, fmt.Errorf("encode credentials: %w", err)
	}
	return append(raw, '\n'), nil
}

func redactNativeLogLine(line string) string {
	return redactSecretPattern.ReplaceAllString(line, "$1=<redacted>")
}

// nativeProcess wraps one native-lite-server child in its own process group
// (Unix, with Linux Pdeathsig) or Job Object (Windows) with hidden console
// window so it never pops a terminal window and never survives host teardown.
type nativeProcess struct {
	cmd           *exec.Cmd
	stdin         io.WriteCloser
	done          chan struct{}
	output        chan struct{}
	err           error
	groupCleanup  func(kill bool)
	groupOnce     sync.Once
	budgetRecycle atomic.Bool
}

type nativeProcessOptions struct {
	wantStdin bool
	onStdout  func(string)
	onStderr  func(string)
}

func startNativeProcess(path, dir string, args []string, opts nativeProcessOptions) (*nativeProcess, error) {
	if absPath, err := filepath.Abs(path); err == nil {
		path = absPath
	}
	if dir != "" {
		if absDir, err := filepath.Abs(dir); err == nil {
			dir = absDir
		}
	}
	cmd := exec.Command(path, args...)
	cmd.Dir = dir

	var stdin io.WriteCloser
	if opts.wantStdin {
		var err error
		stdin, err = cmd.StdinPipe()
		if err != nil {
			return nil, err
		}
	}

	outR, outW, err := os.Pipe()
	if err != nil {
		if stdin != nil {
			_ = stdin.Close()
		}
		return nil, err
	}
	errR, errW, err := os.Pipe()
	if err != nil {
		if stdin != nil {
			_ = stdin.Close()
		}
		_ = outR.Close()
		_ = outW.Close()
		return nil, err
	}

	cmd.Stdout = outW
	cmd.Stderr = errW
	ownGroup(cmd)
	if err := cmd.Start(); err != nil {
		if stdin != nil {
			_ = stdin.Close()
		}
		_ = outR.Close()
		_ = outW.Close()
		_ = errR.Close()
		_ = errW.Close()
		return nil, err
	}
	_ = outW.Close()
	_ = errW.Close()

	p := &nativeProcess{
		cmd:          cmd,
		stdin:        stdin,
		done:         make(chan struct{}),
		output:       make(chan struct{}),
		groupCleanup: attachGroup(cmd),
	}

	var outWG sync.WaitGroup
	outWG.Add(2)
	scanPipe := func(r *os.File, fn func(string)) {
		defer outWG.Done()
		defer r.Close()
		sc := bufio.NewScanner(r)
		sc.Buffer(make([]byte, 64<<10), 1<<20)
		for sc.Scan() {
			if fn != nil {
				fn(strings.TrimRight(sc.Text(), "\r"))
			}
		}
	}
	go scanPipe(outR, opts.onStdout)
	go scanPipe(errR, opts.onStderr)
	go func() {
		outWG.Wait()
		close(p.output)
	}()
	go func() {
		p.err = cmd.Wait()
		close(p.done)
	}()
	return p, nil
}

func (p *nativeProcess) exitCode() int {
	if p == nil || p.err == nil {
		return 0
	}
	var ee *exec.ExitError
	if errors.As(p.err, &ee) {
		return ee.ExitCode()
	}
	return -1
}

func (p *nativeProcess) markBudgetRecycle()   { p.budgetRecycle.Store(true) }
func (p *nativeProcess) budgetRecycled() bool { return p.budgetRecycle.Load() }

func (p *nativeProcess) kill() {
	if p == nil {
		return
	}
	if p.stdin != nil {
		_ = p.stdin.Close()
	}
	if p.groupCleanup != nil {
		p.groupCleanup(true)
	}
	signalGroup(p.cmd, true)
	<-p.done
	if p.groupCleanup != nil {
		p.groupCleanup(true)
		p.groupOnce.Do(func() { p.groupCleanup(false) })
	}
	signalGroup(p.cmd, true)
}

func (p *nativeProcess) terminate(grace time.Duration) {
	if p == nil {
		return
	}
	if p.stdin != nil {
		_ = p.stdin.Close()
	}
	signalGroup(p.cmd, false)
	select {
	case <-p.done:
	case <-time.After(grace):
	}
	p.kill()
}

// nativeAuthEvent represents a single JSON line emitted on stdout by
// native-lite-server --authenticate under CLI protocol v2.
type nativeAuthEvent struct {
	Event          string `json:"event"`
	Challenge      string
	TimeoutSeconds int    `json:"timeoutSeconds"`
	OK             bool   `json:"ok"`
	Account        string `json:"account"`
	Region         string `json:"region"`
	Reason         string `json:"reason"`
}

func parseNativeAuthEvent(line string) (nativeAuthEvent, bool) {
	line = strings.TrimSpace(line)
	if !strings.HasPrefix(line, "{") {
		return nativeAuthEvent{}, false
	}
	var raw struct {
		Event          string          `json:"event"`
		Challenge      json.RawMessage `json:"challenge"`
		TimeoutSeconds int             `json:"timeoutSeconds"`
		OK             bool            `json:"ok"`
		Account        string          `json:"account"`
		Region         string          `json:"region"`
		Reason         string          `json:"reason"`
	}
	if json.Unmarshal([]byte(line), &raw) != nil || raw.Event == "" {
		return nativeAuthEvent{}, false
	}
	ev := nativeAuthEvent{
		Event:          raw.Event,
		TimeoutSeconds: raw.TimeoutSeconds,
		OK:             raw.OK,
		Account:        strings.TrimSpace(raw.Account),
		Region:         strings.ToLower(strings.TrimSpace(raw.Region)),
		Reason:         strings.TrimSpace(raw.Reason),
	}
	if len(raw.Challenge) > 0 {
		var s string
		if json.Unmarshal(raw.Challenge, &s) == nil {
			ev.Challenge = s
		} else {
			ev.Challenge = strings.TrimSpace(string(raw.Challenge))
		}
	}
	return ev, true
}

// nativeAuthOutcome is the terminal result of one CLI v2 --authenticate run.
type nativeAuthOutcome struct {
	OK           bool
	Account      string
	Region       string
	Reason       string
	ExitCode     int
	Aborted      bool
	TimedOut     bool
	InvalidInput bool
}

// nativeAuthSession drives a single CLI v2 --authenticate subprocess shared by
// both Host and NativeHub.
type nativeAuthSession struct {
	stagingDir string
	username   string
	proc       *nativeProcess

	prompted   chan struct{}
	promptOnce sync.Once
	aborted    chan struct{}
	abortOnce  sync.Once
	done       chan struct{}

	mu             sync.Mutex
	challenge      string
	timeoutSeconds int
	hasResult      bool
	resultEvent    nativeAuthEvent
	outcome        nativeAuthOutcome
}

func startNativeAuth(serverBin, runtimeDir, stagingDir, proxy, username, password string, onStderr func(string)) (*nativeAuthSession, error) {
	payload, err := formatNativeAuthCredentials(username, password)
	if err != nil {
		return nil, err
	}
	s := &nativeAuthSession{
		stagingDir:     stagingDir,
		username:       username,
		prompted:       make(chan struct{}),
		aborted:        make(chan struct{}),
		done:           make(chan struct{}),
		timeoutSeconds: nativeTwoFactorDef,
	}

	args := nativeAuthArgs(runtimeDir, stagingDir, proxy)
	p, err := startNativeProcess(serverBin, runtimeDir, args, nativeProcessOptions{
		wantStdin: true,
		onStdout: func(line string) {
			ev, ok := parseNativeAuthEvent(line)
			if !ok {
				return
			}
			switch ev.Event {
			case "twoFactorRequired":
				s.mu.Lock()
				s.challenge = ev.Challenge
				if ev.TimeoutSeconds > 0 {
					s.timeoutSeconds = ev.TimeoutSeconds
				}
				s.mu.Unlock()
				s.promptOnce.Do(func() { close(s.prompted) })
			case "authResult":
				s.mu.Lock()
				s.hasResult = true
				s.resultEvent = ev
				s.mu.Unlock()
			}
		},
		onStderr: func(line string) {
			if onStderr == nil {
				return
			}
			// Never leak raw password into diagnostic logs even if a faulty build echoes it.
			if password != "" && strings.Contains(line, password) {
				line = strings.ReplaceAll(line, password, "<redacted>")
			}
			onStderr(redactNativeLogLine(line))
		},
	})
	if err != nil {
		return nil, err
	}
	s.proc = p

	_, writeErr := p.stdin.Write(payload)
	clear(payload)
	closeErr := p.stdin.Close()
	if writeErr != nil {
		p.kill()
		return nil, fmt.Errorf("sending login credentials: %w", writeErr)
	}
	if closeErr != nil {
		p.kill()
		return nil, fmt.Errorf("closing credentials stdin: %w", closeErr)
	}

	go s.wait()
	return s, nil
}

func (s *nativeAuthSession) wait() {
	select {
	case <-s.proc.done:
	case <-s.aborted:
	}
	// Always release process-group/Job Object handles, even on normal exit.
	s.proc.kill()
	<-s.proc.output
	code := s.proc.exitCode()
	aborted := isClosedCh(s.aborted)

	s.mu.Lock()
	hasEv := s.hasResult
	ev := s.resultEvent
	s.mu.Unlock()

	var out nativeAuthOutcome
	out.ExitCode = code
	out.Aborted = aborted

	switch {
	case aborted:
		out.Reason = "login canceled"
	case code == 0 && (!hasEv || ev.OK):
		if hasNativeSessionFiles(s.stagingDir) {
			out.OK = true
			out.Account = firstNonEmpty(ev.Account, s.username)
			out.Region = firstNonEmpty(ev.Region, strings.ToLower(readTrimmedFile(filepath.Join(s.stagingDir, "STOREFRONT_ID"))))
		} else {
			out.Reason = "login failed: login process exited without caching tokens"
		}
	case code == 124:
		out.TimedOut = true
		out.Reason = firstNonEmpty(ev.Reason, "login timeout")
	case code == 2:
		out.InvalidInput = true
		out.Reason = firstNonEmpty(ev.Reason, "invalid login arguments or credentials (exit code 2)")
	default:
		out.Reason = firstNonEmpty(ev.Reason, fmt.Sprintf("login failed (exit code %d)", code))
	}

	s.mu.Lock()
	s.outcome = out
	s.mu.Unlock()
	close(s.done)
}

func (s *nativeAuthSession) Prompted() <-chan struct{} { return s.prompted }
func (s *nativeAuthSession) Done() <-chan struct{}     { return s.done }

func (s *nativeAuthSession) PromptInfo() (challenge string, timeoutSeconds int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.challenge, s.timeoutSeconds
}

func (s *nativeAuthSession) Outcome() nativeAuthOutcome {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.outcome
}

func (s *nativeAuthSession) Abort() {
	s.abortOnce.Do(func() { close(s.aborted) })
}

func (s *nativeAuthSession) Aborted() bool {
	return isClosedCh(s.aborted)
}

// SubmitCode atomically writes code into SESSION/2fa.txt with mode 0600.
func (s *nativeAuthSession) SubmitCode(code string) error {
	return writeFileDurably(filepath.Join(s.stagingDir, "2fa.txt"), []byte(strings.TrimSpace(code)+"\n"), 0o600)
}

// --- Shared filesystem, registry, status, and budget helpers ---

type registryEntry struct {
	ID     string `json:"id"`
	Region string `json:"region"`
	Port   int    `json:"port,omitempty"`
	Name   string `json:"name"`
}

func writeFileDurably(path string, data []byte, perm os.FileMode) error {
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	f, err := os.CreateTemp(dir, ".tmp-*")
	if err != nil {
		return err
	}
	tmp := f.Name()
	cleanup := func() {
		_ = f.Close()
		_ = os.Remove(tmp)
	}
	if err := f.Chmod(perm); err != nil {
		cleanup()
		return err
	}
	if _, err := f.Write(data); err != nil {
		cleanup()
		return err
	}
	if err := f.Sync(); err != nil {
		cleanup()
		return err
	}
	if err := f.Close(); err != nil {
		_ = os.Remove(tmp)
		return err
	}
	if err := os.Rename(tmp, path); err != nil {
		_ = os.Remove(tmp)
		return err
	}
	_ = syncDir(dir)
	return nil
}

// swapAccountDir replaces finalDir with stagingDir while preserving any
// existing session on rename failure via a recoverable backup directory.
func swapAccountDir(stagingDir, finalDir string) error {
	backupDir := finalDir + ".bak"
	_ = os.RemoveAll(backupDir)

	hadBackup := false
	if _, err := os.Stat(finalDir); err == nil {
		if err := os.Rename(finalDir, backupDir); err != nil {
			return err
		}
		hadBackup = true
	} else if !errors.Is(err, fs.ErrNotExist) {
		return err
	}

	if err := os.Rename(stagingDir, finalDir); err != nil {
		if hadBackup {
			_ = os.Rename(backupDir, finalDir)
		}
		return err
	}
	if hadBackup {
		_ = os.RemoveAll(backupDir)
	}
	_ = syncDir(filepath.Dir(finalDir))
	return nil
}

func readNativeRegistry(path string) ([]registryEntry, error) {
	raw, err := os.ReadFile(path)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var entries []registryEntry
	if err := json.Unmarshal(raw, &entries); err != nil {
		return nil, err
	}
	return entries, nil
}

func writeNativeRegistry(path string, entries []registryEntry) error {
	if entries == nil {
		entries = []registryEntry{}
	}
	raw, err := json.MarshalIndent(entries, "", "  ")
	if err != nil {
		return err
	}
	return writeFileDurably(path, append(raw, '\n'), 0o600)
}

func hasNativeSessionFiles(dir string) bool {
	return isRegularFile(filepath.Join(dir, "MUSIC_TOKEN")) &&
		isRegularFile(filepath.Join(dir, "STOREFRONT_ID"))
}

func readTrimmedFile(path string) string {
	raw, err := os.ReadFile(path)
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(raw))
}

// prepareAccountDir ensures dir exists with private permissions and keeps
// ANDROID_ID and device-id synchronized across platforms without any OS hacks.
func prepareAccountDir(dir string) error {
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	androidIDPath := filepath.Join(dir, "ANDROID_ID")
	deviceIDPath := filepath.Join(dir, "device-id")
	hasAndroid := isRegularFile(androidIDPath)
	hasDevice := isRegularFile(deviceIDPath)
	switch {
	case hasAndroid && !hasDevice:
		if id := readTrimmedFile(androidIDPath); id != "" {
			_ = writeFileDurably(deviceIDPath, []byte(id), 0o600)
		}
	case hasDevice && !hasAndroid:
		if id := readTrimmedFile(deviceIDPath); id != "" {
			_ = writeFileDurably(androidIDPath, []byte(id+"\n"), 0o600)
		}
	}
	return nil
}

func listStoredAccounts(instancesDir, registryPath string) []Account {
	entries, err := readNativeRegistry(registryPath)
	if err != nil {
		entries = nil
	}
	seen := map[string]bool{}
	out := make([]Account, 0, len(entries))
	for _, e := range entries {
		id := strings.ToLower(strings.TrimSpace(e.ID))
		if !canonicalUUID.MatchString(id) || seen[id] {
			continue
		}
		dir := filepath.Join(instancesDir, id)
		if !hasNativeSessionFiles(dir) {
			continue
		}
		seen[id] = true
		name := strings.TrimSpace(e.Name)
		if name == "" {
			name = readTrimmedFile(filepath.Join(dir, "APPLE_ID"))
		}
		region := strings.ToLower(strings.TrimSpace(e.Region))
		if region == "" {
			region = strings.ToLower(readTrimmedFile(filepath.Join(dir, "STOREFRONT_ID")))
		}
		out = append(out, Account{
			ID:     id,
			Name:   name,
			Region: region,
			Ready:  true,
		})
	}
	if dirEntries, err := os.ReadDir(instancesDir); err == nil {
		for _, de := range dirEntries {
			if !de.IsDir() {
				continue
			}
			id := strings.ToLower(de.Name())
			if !canonicalUUID.MatchString(id) || seen[id] {
				continue
			}
			dir := filepath.Join(instancesDir, de.Name())
			if !hasNativeSessionFiles(dir) {
				continue
			}
			seen[id] = true
			out = append(out, Account{
				ID:     id,
				Name:   readTrimmedFile(filepath.Join(dir, "APPLE_ID")),
				Region: strings.ToLower(readTrimmedFile(filepath.Join(dir, "STOREFRONT_ID"))),
				Ready:  true,
			})
		}
	}
	return out
}

func upsertRegistryEntry(registryPath, id, name, region string) error {
	entries, _ := readNativeRegistry(registryPath)
	updated := false
	normRegion := strings.ToLower(strings.TrimSpace(region))
	for i := range entries {
		if strings.EqualFold(entries[i].ID, id) {
			if name != "" {
				entries[i].Name = name
			}
			if normRegion != "" {
				entries[i].Region = normRegion
			}
			updated = true
			break
		}
	}
	if !updated {
		entries = append(entries, registryEntry{
			ID:     id,
			Name:   name,
			Region: normRegion,
		})
	}
	return writeNativeRegistry(registryPath, entries)
}

func removeRegistryEntry(registryPath, id string) error {
	entries, err := readNativeRegistry(registryPath)
	if err != nil {
		return err
	}
	kept := entries[:0]
	for _, e := range entries {
		if !strings.EqualFold(e.ID, id) {
			kept = append(kept, e)
		}
	}
	return writeNativeRegistry(registryPath, kept)
}

func safeJoinUnder(baseDir, name string) (string, bool) {
	if name == "" || strings.ContainsAny(name, `/\`) || name == "." || name == ".." {
		return "", false
	}
	baseAbs, err := filepath.Abs(baseDir)
	if err != nil {
		return "", false
	}
	target := filepath.Join(baseAbs, name)
	rel, err := filepath.Rel(baseAbs, target)
	if err != nil || rel == "." || strings.HasPrefix(rel, "..") {
		return "", false
	}
	return target, true
}

type nativeCapabilities struct {
	Key           bool     `json:"key"`
	DecryptSample bool     `json:"decryptSample,omitempty"`
	KeyFormats    []string `json:"keyFormats,omitempty"`
}

type nativeStatusInfo struct {
	region   string
	keyEpoch uint64
	caps     *nativeCapabilities
}

func probeNativeStatus(ctx context.Context, client *http.Client, baseURL string) (nativeStatusInfo, bool) {
	probeCtx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(probeCtx, http.MethodGet, strings.TrimRight(baseURL, "/")+"/status", nil)
	if err != nil {
		return nativeStatusInfo{}, false
	}
	resp, err := client.Do(req)
	if err != nil {
		return nativeStatusInfo{}, false
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nativeStatusInfo{}, false
	}
	var env struct {
		Code *int `json:"code"`
		Data struct {
			Regions      []string            `json:"regions"`
			KeyEpoch     uint64              `json:"keyEpoch"`
			Capabilities *nativeCapabilities `json:"capabilities"`
		} `json:"data"`
	}
	if json.NewDecoder(io.LimitReader(resp.Body, 1<<20)).Decode(&env) != nil {
		return nativeStatusInfo{}, false
	}
	if env.Code != nil && *env.Code != 0 {
		return nativeStatusInfo{}, false
	}
	if len(env.Data.Regions) == 0 {
		return nativeStatusInfo{}, false
	}
	return nativeStatusInfo{
		region:   strings.ToLower(strings.TrimSpace(env.Data.Regions[0])),
		keyEpoch: env.Data.KeyEpoch,
		caps:     env.Data.Capabilities,
	}, true
}

func waitNativeReady(ctx context.Context, client *http.Client, p *nativeProcess, stop <-chan struct{}, baseURL string, timeout time.Duration) (nativeStatusInfo, error) {
	waitCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	ticker := time.NewTicker(nativePollEvery)
	defer ticker.Stop()
	for {
		if info, ok := probeNativeStatus(waitCtx, client, baseURL); ok {
			return info, nil
		}
		select {
		case <-p.done:
			return nativeStatusInfo{}, fmt.Errorf("native-lite-server exited (code %d) before becoming ready", p.exitCode())
		case <-stop:
			return nativeStatusInfo{}, errors.New("stopped")
		case <-waitCtx.Done():
			return nativeStatusInfo{}, fmt.Errorf("timed out waiting for native-lite-server: %w", waitCtx.Err())
		case <-ticker.C:
		}
	}
}

func isClosedCh(ch <-chan struct{}) bool {
	select {
	case <-ch:
		return true
	default:
		return false
	}
}

func waitOrStopCh(stop <-chan struct{}, d time.Duration) bool {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-stop:
		return false
	case <-t.C:
		return true
	}
}

func nativeBudgetEnv(names []string, def uint64) uint64 {
	for _, name := range names {
		v := strings.TrimSpace(os.Getenv(name))
		if v == "" {
			continue
		}
		if n, err := strconv.ParseUint(v, 10, 64); err == nil {
			return n
		}
	}
	return def
}

func nativeMaxHandles(goos string, override uint64) uint64 {
	if override > 0 {
		return override
	}
	var def uint64
	if goos == "windows" {
		def = 500000
	}
	return nativeBudgetEnv([]string{"WRAPPERHOST_MAX_HANDLES", "NATIVE_MAX_HANDLES"}, def)
}

func nativeMaxRSSKB(goos string, overrideBytes uint64) uint64 {
	if overrideBytes > 0 {
		return overrideBytes / 1024
	}
	var defMB uint64
	switch goos {
	case "windows":
		defMB = 1536
	case "linux":
		defMB = 512
	}
	return nativeBudgetEnv([]string{"WRAPPERHOST_MAX_RSS_MB", "NATIVE_MAX_RSS_MB"}, defMB) * 1024
}

func parseNativeStats(line string) (rssKB, handles uint64) {
	for _, field := range strings.Fields(line) {
		if v, ok := strings.CutPrefix(field, "rss_kb="); ok {
			if n, err := strconv.ParseUint(v, 10, 64); err == nil {
				rssKB = n
			}
		} else if v, ok := strings.CutPrefix(field, "handles="); ok {
			if n, err := strconv.ParseUint(v, 10, 64); err == nil {
				handles = n
			}
		}
	}
	return rssKB, handles
}

func checkBudgetRecycle(line string, maxRSSKB, maxHandles uint64, procMu *sync.Mutex, procRef **nativeProcess, recycleOnce *sync.Once, onRecycle func(rssKB, handles uint64)) {
	if maxRSSKB == 0 && maxHandles == 0 {
		return
	}
	if !strings.Contains(line, "rss_kb=") && !strings.Contains(line, "handles=") {
		return
	}
	rssKB, handles := parseNativeStats(line)
	if (maxHandles > 0 && handles >= maxHandles) || (maxRSSKB > 0 && rssKB >= maxRSSKB) {
		procMu.Lock()
		cur := *procRef
		procMu.Unlock()
		if cur != nil {
			recycleOnce.Do(func() {
				if onRecycle != nil {
					onRecycle(rssKB, handles)
				}
				cur.markBudgetRecycle()
				go cur.kill()
			})
		}
	}
}
