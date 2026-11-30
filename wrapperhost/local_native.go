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
	"log"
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
	nativeLoginTimeout = 90 * time.Second
	nativeCancelWait   = 10 * time.Second
	nativePollEvery    = 150 * time.Millisecond
	nativeRestartMin   = 2 * time.Second
	nativeRestartMax   = 15 * time.Second
)

// nativeProcess wraps a direct native-lite-server child in its own process
// group (Unix) or Job Object (Windows) with hidden console window so it never
// pops a terminal window and never survives host teardown.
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
	env       []string
	wantStdin bool
}

func startNativeProcess(path, dir string, args []string, opts nativeProcessOptions, onLine func(string)) (*nativeProcess, error) {
	cmd := exec.Command(path, args...)
	cmd.Dir = dir
	if len(opts.env) > 0 {
		cmd.Env = append(os.Environ(), opts.env...)
	}
	var stdin io.WriteCloser
	if opts.wantStdin {
		var err error
		stdin, err = cmd.StdinPipe()
		if err != nil {
			return nil, err
		}
	}
	r, w, err := os.Pipe()
	if err != nil {
		if stdin != nil {
			_ = stdin.Close()
		}
		return nil, err
	}
	cmd.Stdout, cmd.Stderr = w, w
	ownGroup(cmd)
	if err := cmd.Start(); err != nil {
		if stdin != nil {
			_ = stdin.Close()
		}
		_ = r.Close()
		_ = w.Close()
		return nil, err
	}
	_ = w.Close()
	p := &nativeProcess{
		cmd:          cmd,
		stdin:        stdin,
		done:         make(chan struct{}),
		output:       make(chan struct{}),
		groupCleanup: attachGroup(cmd),
	}
	go func() {
		defer close(p.output)
		defer r.Close()
		sc := bufio.NewScanner(r)
		sc.Buffer(make([]byte, 64<<10), 1<<20)
		for sc.Scan() {
			if onLine != nil {
				onLine(strings.TrimRight(sc.Text(), "\r"))
			}
		}
	}()
	go func() {
		p.err = cmd.Wait()
		close(p.done)
	}()
	return p, nil
}

func (p *nativeProcess) exitCode() int {
	var ee *exec.ExitError
	if p.err == nil {
		return 0
	}
	if errors.As(p.err, &ee) {
		return ee.ExitCode()
	}
	return -1
}

func (p *nativeProcess) markBudgetRecycle() { p.budgetRecycle.Store(true) }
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
	signalGroup(p.cmd, false)
	select {
	case <-p.done:
	case <-time.After(grace):
	}
	p.kill()
}

// instanceID matches wrapper-manager's canonical UUIDv5 over the nil namespace
// so existing signed-in accounts under wrapper-accounts/instances/<id> migrate
// seamlessly without signing in again.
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

var canonicalUUID = regexp.MustCompile(`^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$`)

type localRegEntry struct {
	ID     string `json:"id"`
	Region string `json:"region"`
	Port   int    `json:"port,omitempty"`
	Name   string `json:"name"`
}

func (h *Host) localAccountsDirLocked() string {
	if h.cfg.DataDir != "" {
		return filepath.Join(h.cfg.DataDir, "wrapper-accounts")
	}
	return filepath.Join(os.TempDir(), "amhelper-wrapper-accounts")
}

func (h *Host) localPathsForAccounts() (accountsDir, instancesDir, registryPath string) {
	h.mu.Lock()
	accountsDir = h.localAccountsDirLocked()
	h.mu.Unlock()
	return accountsDir, filepath.Join(accountsDir, "instances"), filepath.Join(accountsDir, "instances.json")
}

func readLocalRegistry(path string) ([]localRegEntry, error) {
	raw, err := os.ReadFile(path)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var entries []localRegEntry
	if err := json.Unmarshal(raw, &entries); err != nil {
		return nil, err
	}
	return entries, nil
}

func writeFileDurably(path string, data []byte, perm os.FileMode) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return err
	}
	tmp := path + ".tmp"
	f, err := os.OpenFile(tmp, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, perm)
	if err != nil {
		return err
	}
	_, err = f.Write(data)
	if err == nil {
		err = f.Sync()
	}
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	if err == nil {
		err = os.Rename(tmp, path)
	}
	if err != nil {
		_ = os.Remove(tmp)
		return err
	}
	_ = syncDir(filepath.Dir(path))
	return nil
}

func writeLocalRegistry(path string, entries []localRegEntry) error {
	if entries == nil {
		entries = []localRegEntry{}
	}
	raw, err := json.MarshalIndent(entries, "", "  ")
	if err != nil {
		return err
	}
	return writeFileDurably(path, append(raw, '\n'), 0o600)
}

func hasLocalSessionFiles(dir string) bool {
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

func (h *Host) listLocalAccounts() []Account {
	h.localRegMu.Lock()
	defer h.localRegMu.Unlock()
	return h.listLocalAccountsLocked()
}

func (h *Host) listLocalAccountsLocked() []Account {
	_, instancesDir, registryPath := h.localPathsForAccounts()
	entries, err := readLocalRegistry(registryPath)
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
		if !hasLocalSessionFiles(dir) {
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
			if !hasLocalSessionFiles(dir) {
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

func (h *Host) upsertLocalRegistry(id, name, region string) {
	h.localRegMu.Lock()
	defer h.localRegMu.Unlock()
	_, _, registryPath := h.localPathsForAccounts()
	entries, _ := readLocalRegistry(registryPath)
	updated := false
	for i := range entries {
		if strings.EqualFold(entries[i].ID, id) {
			if name != "" {
				entries[i].Name = name
			}
			if region != "" {
				entries[i].Region = strings.ToLower(strings.TrimSpace(region))
			}
			updated = true
			break
		}
	}
	if !updated {
		entries = append(entries, localRegEntry{
			ID:     id,
			Name:   name,
			Region: strings.ToLower(strings.TrimSpace(region)),
		})
	}
	_ = writeLocalRegistry(registryPath, entries)
}

func (h *Host) removeLocalRegistry(id string) {
	h.localRegMu.Lock()
	defer h.localRegMu.Unlock()
	_, _, registryPath := h.localPathsForAccounts()
	entries, err := readLocalRegistry(registryPath)
	if err != nil {
		return
	}
	kept := entries[:0]
	for _, e := range entries {
		if !strings.EqualFold(e.ID, id) {
			kept = append(kept, e)
		}
	}
	_ = writeLocalRegistry(registryPath, kept)
}

func nativeRuntimeLibDir(runtimeDir string) string {
	sub := filepath.Join(runtimeDir, "runtime")
	if st, err := os.Stat(sub); err == nil && st.IsDir() {
		return sub
	}
	return runtimeDir
}

func prepareNativeAccountDir(dir string) error {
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
			_ = os.WriteFile(deviceIDPath, []byte(id), 0o600)
		}
	case hasDevice && !hasAndroid:
		if id := readTrimmedFile(deviceIDPath); id != "" {
			_ = os.WriteFile(androidIDPath, []byte(id+"\n"), 0o600)
		}
	}
	if localGOOS == "darwin" {
		mplDir := filepath.Join(dir, "mpl_db")
		if entries, err := os.ReadDir(mplDir); err == nil {
			for _, ent := range entries {
				if ent.IsDir() || !strings.Contains(ent.Name(), ".sqlitedb") {
					continue
				}
				src := filepath.Join(mplDir, ent.Name())
				dst := filepath.Join(dir, ent.Name())
				srcInfo, serr := os.Stat(src)
				if serr != nil || !srcInfo.Mode().IsRegular() {
					continue
				}
				dstInfo, derr := os.Stat(dst)
				if derr == nil && !srcInfo.ModTime().After(dstInfo.ModTime()) {
					continue
				}
				_ = copyPrivateFile(src, dst)
			}
		}
	}
	return nil
}

func copyPrivateFile(src, dst string) error {
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer in.Close()
	tmp := dst + ".tmp"
	out, err := os.OpenFile(tmp, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, 0o600)
	if err != nil {
		return err
	}
	_, err = io.Copy(out, in)
	if cerr := out.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		_ = os.Remove(tmp)
		return err
	}
	return os.Rename(tmp, dst)
}

func nativeServeCommand(runtimeDir, accountDir string, port int) (args []string, env []string) {
	if localGOOS == "darwin" {
		libDir := nativeRuntimeLibDir(runtimeDir)
		args = []string{
			"--runtime-dir", libDir,
			"--base-dir", accountDir,
			"--serve",
			"--host", "127.0.0.1",
			"--port", strconv.Itoa(port),
		}
		env = append(env, "NATIVE_RUNTIME_DIR="+libDir, "NATIVE_LITE_RUNTIME_DIR="+libDir)
		return args, env
	}
	args = []string{
		"--runtime-dir", runtimeDir,
		"--base-dir", accountDir,
		"--host", "127.0.0.1",
		"--port", strconv.Itoa(port),
		"--log-level", "info",
	}
	return args, env
}

func nativeLoginCommand(runtimeDir, accountDir, username, password string) (args []string, env []string, jsonStdin bool) {
	if localGOOS == "darwin" {
		args = []string{
			"--runtime-dir", nativeRuntimeLibDir(runtimeDir),
			"--base-dir", accountDir,
			"--authenticate",
			"--code-from-file", filepath.Join(accountDir, "2fa.txt"),
		}
		return args, env, true
	}
	args = []string{
		"--runtime-dir", runtimeDir,
		"--login", username + ":" + password,
		"--code-from-file",
		"--base-dir", accountDir,
	}
	return args, env, false
}

func parseDarwinAuthTwoFactor(line string) (int, bool) {
	line = strings.TrimSpace(line)
	if !strings.HasPrefix(line, "{") {
		return 0, false
	}
	var ev struct {
		Event     string `json:"event"`
		Challenge int    `json:"challenge"`
	}
	if json.Unmarshal([]byte(line), &ev) != nil || ev.Event != "twoFactorRequired" {
		return 0, false
	}
	if ev.Challenge <= 0 {
		ev.Challenge = 1
	}
	return ev.Challenge, true
}

func parseDarwinAuthError(line string) string {
	line = strings.TrimSpace(line)
	if !strings.HasPrefix(line, "{") {
		return ""
	}
	var ev struct {
		Event   string `json:"event"`
		Message string `json:"message"`
		Error   string `json:"error"`
	}
	if json.Unmarshal([]byte(line), &ev) != nil {
		return ""
	}
	if ev.Event == "error" || ev.Event == "failed" {
		return firstNonEmpty(ev.Message, ev.Error)
	}
	return ""
}

func formatDarwinAuthCredentials(username, password string) ([]byte, error) {
	raw, err := json.Marshal(struct {
		Username string `json:"username"`
		Password string `json:"password"`
	}{Username: username, Password: password})
	if err != nil {
		return nil, fmt.Errorf("encode credentials: %w", err)
	}
	return append(raw, '\n'), nil
}

func checkNativeCredentials(username, password string) string {
	if username == "" || password == "" {
		return "missing username or password"
	}
	if strings.ContainsAny(username, ":\x00\r\n") {
		return "the username must not contain a colon or a control line break"
	}
	if strings.ContainsAny(password, "\x00\r\n") {
		return "the password must not contain a NUL or a line break"
	}
	return ""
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

func nativeMaxHandles() uint64 {
	var def uint64
	if localGOOS == "windows" {
		def = 500000
	}
	return nativeBudgetEnv([]string{"WRAPPERHOST_MAX_HANDLES", "NATIVE_MAX_HANDLES"}, def)
}

func nativeMaxRSSKB() uint64 {
	var defMB uint64
	if localGOOS == "windows" {
		defMB = 1536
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

// nativeRun supervises the single active local native-lite-server process.
type nativeRun struct {
	accountID   string
	accountName string
	accountDir  string
	serverBin   string
	runtimeDir  string
	stop        chan struct{}
	done        chan struct{}
	stopOnce    sync.Once
	graceful    bool
}

func (r *nativeRun) end(graceful bool) {
	r.stopOnce.Do(func() {
		r.graceful = graceful
		close(r.stop)
	})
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

func (h *Host) probeNativeStatus(ctx context.Context, baseURL string) (region string, ok bool) {
	probeCtx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(probeCtx, http.MethodGet, baseURL+"/status", nil)
	if err != nil {
		return "", false
	}
	resp, err := h.client.Do(req)
	if err != nil {
		return "", false
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return "", false
	}
	var env struct {
		Code *int `json:"code"`
		Data struct {
			Regions []string `json:"regions"`
		} `json:"data"`
	}
	if json.NewDecoder(io.LimitReader(resp.Body, 1<<20)).Decode(&env) != nil {
		return "", false
	}
	if env.Code != nil && *env.Code != 0 {
		return "", false
	}
	if len(env.Data.Regions) == 0 {
		return "", false
	}
	return strings.ToLower(strings.TrimSpace(env.Data.Regions[0])), true
}

func (h *Host) spawnNativeServerOnce(ctx context.Context, run *nativeRun) (*nativeProcess, string, string, error) {
	if err := prepareNativeAccountDir(run.accountDir); err != nil {
		return nil, "", "", fmt.Errorf("prepare native account dir: %w", err)
	}
	port, err := pickFreePort()
	if err != nil {
		return nil, "", "", err
	}
	args, env := nativeServeCommand(run.runtimeDir, run.accountDir, port)
	prefix := "[native-lite " + run.accountID[:8] + "] "

	var (
		procMu      sync.Mutex
		procRef     *nativeProcess
		recycleOnce sync.Once
	)
	p, err := startNativeProcess(run.serverBin, run.runtimeDir, args, nativeProcessOptions{env: env}, func(line string) {
		log.Print(prefix + line)
		if !strings.Contains(line, "rss_kb=") && !strings.Contains(line, "handles=") {
			return
		}
		rssKB, handles := parseNativeStats(line)
		maxHandles := nativeMaxHandles()
		maxRSSKB := nativeMaxRSSKB()
		if (maxHandles > 0 && handles >= maxHandles) || (maxRSSKB > 0 && rssKB >= maxRSSKB) {
			procMu.Lock()
			cur := procRef
			procMu.Unlock()
			if cur != nil {
				recycleOnce.Do(func() {
					log.Printf("native-lite %s exceeded budget (rss_kb=%d handles=%d); recycling", run.accountID[:8], rssKB, handles)
					cur.markBudgetRecycle()
					go cur.kill()
				})
			}
		}
	})
	if err != nil {
		return nil, "", "", fmt.Errorf("start native-lite-server: %w", err)
	}
	procMu.Lock()
	procRef = p
	procMu.Unlock()

	baseURL := fmt.Sprintf("http://127.0.0.1:%d", port)
	waitCtx, cancel := context.WithTimeout(ctx, h.readyTimeout)
	defer cancel()
	ticker := time.NewTicker(nativePollEvery)
	defer ticker.Stop()

	for {
		if region, ok := h.probeNativeStatus(waitCtx, baseURL); ok {
			return p, baseURL, region, nil
		}
		select {
		case <-p.done:
			p.kill()
			return nil, "", "", fmt.Errorf("native-lite-server exited (code %d) before becoming ready", p.exitCode())
		case <-run.stop:
			p.kill()
			return nil, "", "", errors.New("stopped")
		case <-waitCtx.Done():
			p.kill()
			return nil, "", "", fmt.Errorf("timed out waiting for native-lite-server: %w", waitCtx.Err())
		case <-ticker.C:
		}
	}
}

func (h *Host) superviseLocalNative(run *nativeRun, first *nativeProcess) {
	defer close(run.done)
	p := first
	backoff := nativeRestartMin
	for {
		if p == nil {
			var baseURL, region string
			var err error
			p, baseURL, region, err = h.spawnNativeServerOnce(context.Background(), run)
			if err != nil {
				if isClosedCh(run.stop) {
					return
				}
				wait := backoff
				if backoff == nativeRestartMin {
					wait = 500 * time.Millisecond
				}
				log.Printf("native-lite %s failed to restart: %v; retrying in %s", run.accountID[:8], err, wait)
				if !waitOrStopCh(run.stop, wait) {
					return
				}
				backoff = min(2*backoff, nativeRestartMax)
				continue
			}
			h.mu.Lock()
			stillMine := h.localNative == run && !h.closed
			if stillMine {
				h.localURL = baseURL
				h.localKey = ""
				h.localRegion = region
			}
			h.mu.Unlock()
			if !stillMine {
				p.kill()
				return
			}
			if region != "" {
				h.upsertLocalRegistry(run.accountID, run.accountName, region)
			}
			if err := h.syncAmhelper(baseURL, ""); err != nil {
				log.Printf("sync amhelper after native-lite restart: %v", err)
			}
			backoff = nativeRestartMin
		}

		up := time.Now()
		select {
		case <-p.done:
			p.kill()
			h.mu.Lock()
			if h.localNative == run {
				h.localURL = ""
				h.localKey = ""
				h.localRegion = ""
			}
			h.mu.Unlock()
			if isClosedCh(run.stop) {
				return
			}
			if time.Since(up) > time.Minute {
				backoff = nativeRestartMin
			}
			wait := backoff
			nextBackoff := min(2*backoff, nativeRestartMax)
			if p.exitCode() == 124 || p.budgetRecycled() {
				wait = 250 * time.Millisecond
				nextBackoff = nativeRestartMin
			}
			log.Printf("native-lite %s exited (code %d); restarting in %s", run.accountID[:8], p.exitCode(), wait)
			p = nil
			if !waitOrStopCh(run.stop, wait) {
				return
			}
			backoff = nextBackoff
		case <-run.stop:
			if run.graceful {
				p.terminate(2 * time.Second)
			} else {
				p.kill()
			}
			return
		}
	}
}

func (h *Host) resolveLocalNativeAccount(selector string) (Account, error) {
	accts := h.listLocalAccounts()
	selector = strings.TrimSpace(selector)
	if selector == "" {
		h.mu.Lock()
		selector = strings.TrimSpace(h.cfg.LocalAccount)
		if selector == "" && h.localNative != nil {
			selector = h.localNative.accountID
		}
		h.mu.Unlock()
	}
	return SelectAccount(accts, selector)
}

func (h *Host) ensureLocalNativeEndpoint(ctx context.Context, selector string) (Endpoint, error) {
	target, err := h.resolveLocalNativeAccount(selector)
	if err != nil {
		return Endpoint{}, err
	}
	for {
		h.mu.Lock()
		if h.closed {
			h.mu.Unlock()
			return Endpoint{}, errors.New("wrapper host closed")
		}
		if h.resolvedModeLocked() != "local" {
			h.mu.Unlock()
			return Endpoint{}, &Error{Code: "setup", Message: "local wrapper is not active"}
		}
		if h.localNative != nil && h.localNative.accountID == target.ID && h.localURL != "" {
			ep := Endpoint{URL: h.localURL, Key: "", Mode: "local"}
			h.resetIdleTimerLocked()
			h.mu.Unlock()
			return ep, nil
		}
		starting := h.localStarting
		if starting == nil {
			starting = &startCall{done: make(chan struct{})}
			h.localStarting = starting
			h.mu.Unlock()
			err := h.startLocalNativeAccount(ctx, target)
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
	}
}

func (h *Host) startLocalNativeAccount(ctx context.Context, target Account) error {
	h.mu.Lock()
	if h.closed {
		h.mu.Unlock()
		return errors.New("wrapper host closed")
	}
	if h.localNative != nil && h.localNative.accountID == target.ID && h.localURL != "" {
		h.resetIdleTimerLocked()
		h.mu.Unlock()
		return nil
	}
	needStop := h.localNative != nil || h.localCmd != nil
	h.mu.Unlock()

	if needStop {
		h.stopLocalServerOnly(false)
	}

	h.mu.Lock()
	if h.closed {
		h.mu.Unlock()
		return errors.New("wrapper host closed")
	}
	epoch := h.localEpoch
	kind, serverBin, runtimeDir, _ := h.localBackendLocked()
	if kind != "native" {
		h.mu.Unlock()
		return &Error{Code: "unsupported", Message: "local wrapper runtime artifacts not found"}
	}
	instancesDir := filepath.Join(h.localAccountsDirLocked(), "instances")
	h.mu.Unlock()

	run := &nativeRun{
		accountID:   target.ID,
		accountName: target.Name,
		accountDir:  filepath.Join(instancesDir, target.ID),
		serverBin:   serverBin,
		runtimeDir:  runtimeDir,
		stop:        make(chan struct{}),
		done:        make(chan struct{}),
	}

	p, baseURL, region, err := h.spawnNativeServerOnce(ctx, run)
	if err != nil && localGOOS == "darwin" && ctx.Err() == nil {
		// macOS native startup can occasionally hit a transient session_lease crash; retry once quickly.
		time.Sleep(250 * time.Millisecond)
		p, baseURL, region, err = h.spawnNativeServerOnce(ctx, run)
	}
	if err != nil {
		return err
	}

	h.mu.Lock()
	if h.closed || h.localEpoch != epoch || h.resolvedModeLocked() != "local" {
		h.mu.Unlock()
		p.kill()
		return errors.New("local wrapper start was superseded")
	}
	h.localNative = run
	h.localBackend = "native"
	h.localURL = baseURL
	h.localKey = ""
	h.localRegion = region
	h.resetIdleTimerLocked()
	h.mu.Unlock()

	if region != "" {
		h.upsertLocalRegistry(target.ID, target.Name, region)
	}
	go h.superviseLocalNative(run, p)

	if err := h.syncAmhelper(baseURL, ""); err != nil {
		log.Printf("sync amhelper with local native wrapper: %v", err)
	}
	return nil
}

// localNativeLogin represents one direct native-lite-server auth flow.
type localNativeLogin struct {
	id         string
	username   string
	stagingDir string
	finalDir   string
	proc       *nativeProcess

	prompted   chan struct{}
	promptOnce sync.Once
	answered   bool

	aborted   chan struct{}
	abortOnce sync.Once

	settled chan struct{}
	done    chan struct{}

	mu      sync.Mutex
	lastErr string
	result  loginReply
	ep      Endpoint
}

func newLocalNativeLogin(id, username, stagingDir, finalDir string) *localNativeLogin {
	return &localNativeLogin{
		id:         id,
		username:   username,
		stagingDir: stagingDir,
		finalDir:   finalDir,
		prompted:   make(chan struct{}),
		aborted:    make(chan struct{}),
		settled:    make(chan struct{}),
		done:       make(chan struct{}),
	}
}

func (l *localNativeLogin) abort() { l.abortOnce.Do(func() { close(l.aborted) }) }

func (l *localNativeLogin) waitChild(d time.Duration) {
	select {
	case <-l.settled:
	case <-time.After(d):
	}
}

func (l *localNativeLogin) recordErr(msg string) {
	msg = strings.TrimSpace(msg)
	if msg == "" {
		return
	}
	l.mu.Lock()
	l.lastErr = msg
	l.mu.Unlock()
}

func (l *localNativeLogin) getLastErr() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.lastErr
}

func (h *Host) abortAllLocalNativeLogins() {
	h.mu.Lock()
	logins := make([]*localNativeLogin, 0, len(h.localLogins))
	for _, l := range h.localLogins {
		logins = append(logins, l)
	}
	h.mu.Unlock()
	for _, l := range logins {
		l.abort()
		l.waitChild(nativeCancelWait)
	}
}

func (h *Host) localNativeLoginStep(ctx context.Context, username, password, code string) (loginReply, Endpoint, error) {
	if msg := checkNativeCredentials(username, password); msg != "" {
		return loginReply{Code: 1, Msg: msg}, Endpoint{}, nil
	}
	id := instanceID(username)
	if strings.TrimSpace(code) != "" {
		return h.submitLocalNativeCode(ctx, id, code)
	}
	return h.startLocalNativeLogin(ctx, id, username, password)
}

func (h *Host) startLocalNativeLogin(ctx context.Context, id, username, password string) (loginReply, Endpoint, error) {
	for {
		h.mu.Lock()
		if h.closed {
			h.mu.Unlock()
			return loginReply{Code: 1, Msg: "wrapper host closed"}, Endpoint{}, nil
		}
		kind, serverBin, runtimeDir, _ := h.localBackendLocked()
		if kind != "native" {
			h.mu.Unlock()
			return loginReply{}, Endpoint{}, &Error{Code: "unsupported", Message: "local wrapper runtime artifacts not found"}
		}
		if old := h.localLogins[id]; old != nil {
			h.mu.Unlock()
			old.abort()
			select {
			case <-old.done:
			case <-time.After(nativeCancelWait):
				return loginReply{Code: 1, Msg: "earlier sign-in did not finish; try again"}, Endpoint{}, nil
			case <-ctx.Done():
				return loginReply{Code: 1, Msg: "login canceled"}, Endpoint{}, nil
			}
			continue
		}
		instancesDir := filepath.Join(h.localAccountsDirLocked(), "instances")
		stagingDir := filepath.Join(instancesDir, id+".login")
		finalDir := filepath.Join(instancesDir, id)
		l := newLocalNativeLogin(id, username, stagingDir, finalDir)
		if h.localLogins == nil {
			h.localLogins = map[string]*localNativeLogin{}
		}
		h.localLogins[id] = l
		h.mu.Unlock()

		// Stop any running local native-lite-server before signing in so there is
		// no concurrent Apple session contention or Windows file lock on instances/<id>.
		h.stopLocalServerOnly(false)

		if err := os.RemoveAll(stagingDir); err != nil {
			h.finishLocalNativeLogin(l, loginReply{Code: 1, Msg: fmt.Sprintf("prepare login dir: %v", err)}, Endpoint{})
			close(l.settled)
			return l.result, Endpoint{}, nil
		}
		if err := os.MkdirAll(stagingDir, 0o700); err != nil {
			h.finishLocalNativeLogin(l, loginReply{Code: 1, Msg: fmt.Sprintf("create login dir: %v", err)}, Endpoint{})
			close(l.settled)
			return l.result, Endpoint{}, nil
		}

		args, env, jsonStdin := nativeLoginCommand(runtimeDir, stagingDir, username, password)
		p, err := startNativeProcess(serverBin, runtimeDir, args, nativeProcessOptions{env: env, wantStdin: jsonStdin}, func(line string) {
			if _, ok := parseDarwinAuthTwoFactor(line); ok {
				l.promptOnce.Do(func() { close(l.prompted) })
				return
			}
			if msg := parseDarwinAuthError(line); msg != "" {
				l.recordErr(msg)
				return
			}
			lower := strings.ToLower(line)
			if strings.Contains(lower, "enter your 2fa code") {
				l.promptOnce.Do(func() { close(l.prompted) })
				return
			}
			if strings.Contains(lower, "invalid") || strings.Contains(lower, "wrong") || strings.Contains(lower, "failed") || strings.Contains(lower, "[error]") {
				// Avoid capturing any line that might echo a credential.
				if !strings.Contains(line, password) {
					l.recordErr(line)
				}
			}
		})
		if err != nil {
			_ = os.RemoveAll(stagingDir)
			close(l.settled)
			h.finishLocalNativeLogin(l, loginReply{Code: 1, Msg: fmt.Sprintf("login failed: %v", err)}, Endpoint{})
			return l.result, Endpoint{}, nil
		}
		if jsonStdin {
			payload, encErr := formatDarwinAuthCredentials(username, password)
			if encErr != nil {
				p.kill()
				_ = os.RemoveAll(stagingDir)
				close(l.settled)
				h.finishLocalNativeLogin(l, loginReply{Code: 1, Msg: encErr.Error()}, Endpoint{})
				return l.result, Endpoint{}, nil
			}
			if _, werr := p.stdin.Write(payload); werr != nil {
				p.kill()
				_ = os.RemoveAll(stagingDir)
				close(l.settled)
				h.finishLocalNativeLogin(l, loginReply{Code: 1, Msg: fmt.Sprintf("sending login credentials: %v", werr)}, Endpoint{})
				return l.result, Endpoint{}, nil
			}
		}
		l.proc = p
		go h.runLocalNativeLogin(l)
		return h.waitLocalNativeLogin(ctx, l, true)
	}
}

func (h *Host) runLocalNativeLogin(l *localNativeLogin) {
	select {
	case <-l.proc.done:
	case <-l.aborted:
	}
	l.proc.kill()
	code := l.proc.exitCode()
	if hasLocalSessionFiles(l.stagingDir) {
		h.finalizeLocalNativeLogin(l)
		return
	}
	_ = os.RemoveAll(l.stagingDir)
	close(l.settled)
	var msg string
	switch {
	case isClosedCh(l.aborted):
		msg = "login canceled"
	case l.getLastErr() != "":
		msg = l.getLastErr()
	case code != 0:
		msg = fmt.Sprintf("login failed (exit code %d)", code)
	default:
		msg = "login failed: login process exited without caching tokens"
	}
	h.finishLocalNativeLogin(l, loginReply{Code: 1, Msg: msg}, Endpoint{})
}

func (h *Host) finalizeLocalNativeLogin(l *localNativeLogin) {
	syncDisks()
	// Ensure no running server holds files in finalDir before swapping.
	h.stopLocalServerOnly(false)
	_ = os.Remove(filepath.Join(l.stagingDir, "2fa.txt"))
	_ = os.WriteFile(filepath.Join(l.stagingDir, "APPLE_ID"), []byte(l.username+"\n"), 0o600)
	_ = os.RemoveAll(l.finalDir)
	if err := os.Rename(l.stagingDir, l.finalDir); err != nil {
		_ = os.RemoveAll(l.stagingDir)
		close(l.settled)
		h.finishLocalNativeLogin(l, loginReply{Code: 1, Msg: fmt.Sprintf("saving signed-in session failed: %v", err)}, Endpoint{})
		return
	}
	region := strings.ToLower(readTrimmedFile(filepath.Join(l.finalDir, "STOREFRONT_ID")))
	h.upsertLocalRegistry(l.id, l.username, region)
	close(l.settled)

	startCtx, cancel := context.WithTimeout(context.Background(), h.readyTimeout)
	ep, err := h.ensureLocalNativeEndpoint(startCtx, l.id)
	cancel()
	if err != nil {
		h.finishLocalNativeLogin(l, loginReply{Code: 1, Msg: fmt.Sprintf("logged in, but the wrapper did not come up: %v", err)}, Endpoint{})
		return
	}
	var rep loginReply
	rep.Code = 0
	rep.Data.LoginID = l.id
	h.finishLocalNativeLogin(l, rep, ep)
}

func (h *Host) finishLocalNativeLogin(l *localNativeLogin, rep loginReply, ep Endpoint) {
	h.mu.Lock()
	l.result = rep
	l.ep = ep
	if h.localLogins[l.id] == l {
		delete(h.localLogins, l.id)
	}
	h.mu.Unlock()
	close(l.done)
}

func (h *Host) waitLocalNativeLogin(ctx context.Context, l *localNativeLogin, mayPrompt bool) (loginReply, Endpoint, error) {
	timer := time.NewTimer(nativeLoginTimeout)
	defer timer.Stop()
	var prompted <-chan struct{}
	if mayPrompt {
		prompted = l.prompted
	}
	for {
		select {
		case <-l.done:
			return l.result, l.ep, nil
		case <-prompted:
			prompted = nil
			if isClosedCh(l.done) {
				return l.result, l.ep, nil
			}
			h.mu.Lock()
			first := !l.answered
			l.answered = true
			h.mu.Unlock()
			if first {
				var rep loginReply
				rep.Code = 2
				rep.Msg = "2fa code require"
				rep.Data.LoginID = l.id
				return rep, Endpoint{}, nil
			}
		case <-ctx.Done():
			l.abort()
			l.waitChild(nativeCancelWait)
			return loginReply{Code: 1, Msg: "login canceled"}, Endpoint{}, nil
		case <-timer.C:
			l.abort()
			return loginReply{Code: 1, Msg: "login timeout"}, Endpoint{}, nil
		}
	}
}

func (h *Host) submitLocalNativeCode(ctx context.Context, id, code string) (loginReply, Endpoint, error) {
	h.mu.Lock()
	l := h.localLogins[id]
	h.mu.Unlock()
	if l == nil || !isClosedCh(l.prompted) || isClosedCh(l.aborted) || isClosedCh(l.settled) {
		return loginReply{Code: 1, Msg: "no pending login for this account, restart login without code"}, Endpoint{}, nil
	}
	if err := writeFileDurably(filepath.Join(l.stagingDir, "2fa.txt"), []byte(strings.TrimSpace(code)+"\n"), 0o600); err != nil {
		return loginReply{Code: 1, Msg: fmt.Sprintf("writing the code failed: %v", err)}, Endpoint{}, nil
	}
	return h.waitLocalNativeLogin(ctx, l, false)
}

// LogoutAccount removes one locally stored built-in account: aborts any pending
// sign-in for it, stops its running native-lite-server if active, deletes its
// session directory, and removes it from instances.json.
func (h *Host) LogoutAccount(ctx context.Context, selector string) error {
	selector = strings.TrimSpace(selector)
	if selector == "" {
		return nil
	}
	h.mu.Lock()
	kind, _, _, _ := h.localBackendLocked()
	h.mu.Unlock()
	if kind != "native" {
		return nil
	}

	targetID := ""
	for _, a := range h.listLocalAccounts() {
		if a.ID == selector || (a.Name != "" && strings.EqualFold(a.Name, selector)) {
			targetID = a.ID
			break
		}
	}
	if targetID == "" {
		if canonicalUUID.MatchString(strings.ToLower(selector)) {
			targetID = strings.ToLower(selector)
		} else {
			targetID = instanceID(selector)
		}
	}

	h.mu.Lock()
	pending := h.localLogins[targetID]
	runningThis := h.localNative != nil && h.localNative.accountID == targetID
	h.mu.Unlock()

	if pending != nil {
		pending.abort()
		pending.waitChild(nativeCancelWait)
	}
	if runningThis {
		h.stopLocalServerOnly(false)
		if h.Mode() == "local" {
			_ = h.syncAmhelper("", "")
		}
	}

	_, instancesDir, _ := h.localPathsForAccounts()
	_ = os.RemoveAll(filepath.Join(instancesDir, targetID))
	_ = os.RemoveAll(filepath.Join(instancesDir, targetID+".login"))
	h.removeLocalRegistry(targetID)
	return nil
}
