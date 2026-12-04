package wrapperhost

import (
	"context"
	"errors"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"
)

const (
	nativeRestartMin = 2 * time.Second
	nativeRestartMax = 15 * time.Second
)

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

func (h *Host) listLocalAccounts() []Account {
	h.localRegMu.Lock()
	defer h.localRegMu.Unlock()
	_, instancesDir, registryPath := h.localPathsForAccounts()
	return listStoredAccounts(instancesDir, registryPath)
}

func (h *Host) upsertLocalRegistry(id, name, region string) {
	h.localRegMu.Lock()
	defer h.localRegMu.Unlock()
	_, _, registryPath := h.localPathsForAccounts()
	_ = upsertRegistryEntry(registryPath, id, name, region)
}

func (h *Host) removeLocalRegistry(id string) {
	h.localRegMu.Lock()
	defer h.localRegMu.Unlock()
	_, _, registryPath := h.localPathsForAccounts()
	_ = removeRegistryEntry(registryPath, id)
}

func (h *Host) probeNativeStatus(ctx context.Context, baseURL string) (region string, ok bool) {
	info, ok := probeNativeStatus(ctx, h.client, baseURL)
	return info.region, ok
}

// nativeRun supervises the single active local native-lite-server process for Host.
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

func (h *Host) spawnNativeServerOnce(ctx context.Context, run *nativeRun) (*nativeProcess, string, string, error) {
	runtimeDir := run.runtimeDir
	if abs, err := filepath.Abs(runtimeDir); err == nil {
		runtimeDir = abs
	}
	accountDir := run.accountDir
	if abs, err := filepath.Abs(accountDir); err == nil {
		accountDir = abs
	}
	serverBin := run.serverBin
	if abs, err := filepath.Abs(serverBin); err == nil {
		serverBin = abs
	}
	if err := prepareAccountDir(accountDir); err != nil {
		return nil, "", "", fmt.Errorf("prepare native account dir: %w", err)
	}
	port, err := pickFreePort()
	if err != nil {
		return nil, "", "", err
	}
	args := nativeServeArgs(runtimeDir, accountDir, port, "")
	prefix := "[native-lite " + run.accountID[:8] + "] "

	var (
		procMu      sync.Mutex
		procRef     *nativeProcess
		recycleOnce sync.Once
	)
	maxHandles := nativeMaxHandles(localGOOS, 0)
	maxRSSKB := nativeMaxRSSKB(localGOOS, 0)
	handleLine := func(line string) {
		log.Print(prefix + redactNativeLogLine(line))
		checkBudgetRecycle(line, maxRSSKB, maxHandles, &procMu, &procRef, &recycleOnce, func(rssKB, handles uint64) {
			log.Printf("native-lite %s exceeded budget (rss_kb=%d handles=%d); recycling", run.accountID[:8], rssKB, handles)
		})
	}

	p, err := startNativeProcess(serverBin, runtimeDir, args, nativeProcessOptions{
		onStdout: handleLine,
		onStderr: handleLine,
	})
	if err != nil {
		return nil, "", "", fmt.Errorf("start native-lite-server: %w", err)
	}
	procMu.Lock()
	procRef = p
	procMu.Unlock()

	baseURL := fmt.Sprintf("http://127.0.0.1:%d", port)
	info, err := waitNativeReady(ctx, h.client, p, run.stop, baseURL, h.readyTimeout)
	if err != nil {
		p.kill()
		return nil, "", "", err
	}
	return p, baseURL, info.region, nil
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

// localNativeLogin wraps one CLI v2 nativeAuthSession for Host.
type localNativeLogin struct {
	id         string
	username   string
	stagingDir string
	finalDir   string

	mu        sync.Mutex
	auth      *nativeAuthSession
	aborted   chan struct{}
	abortOnce sync.Once
	answered  bool
	settled   chan struct{}
	done      chan struct{}

	result loginReply
	ep     Endpoint
}

func (l *localNativeLogin) abort() {
	l.abortOnce.Do(func() {
		close(l.aborted)
		l.mu.Lock()
		auth := l.auth
		l.mu.Unlock()
		if auth != nil {
			auth.Abort()
		}
	})
}

func (l *localNativeLogin) attachAuth(auth *nativeAuthSession) bool {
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

func (l *localNativeLogin) getAuth() *nativeAuthSession {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.auth
}

func (l *localNativeLogin) waitChild(d time.Duration) {
	select {
	case <-l.settled:
	case <-time.After(d):
	}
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
	id := InstanceID(username)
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
		if abs, err := filepath.Abs(instancesDir); err == nil {
			instancesDir = abs
		}
		if abs, err := filepath.Abs(runtimeDir); err == nil {
			runtimeDir = abs
		}
		if abs, err := filepath.Abs(serverBin); err == nil {
			serverBin = abs
		}
		stagingDir := filepath.Join(instancesDir, id+".login")
		finalDir := filepath.Join(instancesDir, id)
		l := &localNativeLogin{
			id:         id,
			username:   username,
			stagingDir: stagingDir,
			finalDir:   finalDir,
			aborted:    make(chan struct{}),
			settled:    make(chan struct{}),
			done:       make(chan struct{}),
		}
		if h.localLogins == nil {
			h.localLogins = map[string]*localNativeLogin{}
		}
		h.localLogins[id] = l
		h.mu.Unlock()

		// Stop any running local native-lite-server before signing in so there is
		// no concurrent Apple session contention or Windows file lock on instances/<id>.
		h.stopLocalServerOnly(false)

		if isClosedCh(l.aborted) {
			close(l.settled)
			h.finishLocalNativeLogin(l, loginReply{Code: 1, Msg: "login canceled"}, Endpoint{})
			return l.result, Endpoint{}, nil
		}

		if err := os.RemoveAll(stagingDir); err != nil {
			close(l.settled)
			h.finishLocalNativeLogin(l, loginReply{Code: 1, Msg: fmt.Sprintf("prepare login dir: %v", err)}, Endpoint{})
			return l.result, Endpoint{}, nil
		}
		if err := os.MkdirAll(stagingDir, 0o700); err != nil {
			close(l.settled)
			h.finishLocalNativeLogin(l, loginReply{Code: 1, Msg: fmt.Sprintf("create login dir: %v", err)}, Endpoint{})
			return l.result, Endpoint{}, nil
		}

		prefix := "[native-lite login " + id[:8] + "] "
		auth, err := startNativeAuth(serverBin, runtimeDir, stagingDir, "", username, password, func(line string) {
			log.Print(prefix + line)
		})
		if err != nil {
			_ = os.RemoveAll(stagingDir)
			close(l.settled)
			h.finishLocalNativeLogin(l, loginReply{Code: 1, Msg: fmt.Sprintf("login failed: %v", err)}, Endpoint{})
			return l.result, Endpoint{}, nil
		}
		l.attachAuth(auth)
		go h.runLocalNativeLogin(l, auth)
		return h.waitLocalNativeLogin(ctx, l, auth, true)
	}
}

func (h *Host) runLocalNativeLogin(l *localNativeLogin, auth *nativeAuthSession) {
	<-auth.Done()
	out := auth.Outcome()
	if out.OK {
		h.finalizeLocalNativeLogin(l, out)
		return
	}
	_ = os.RemoveAll(l.stagingDir)
	close(l.settled)
	h.finishLocalNativeLogin(l, loginReply{Code: 1, Msg: firstNonEmpty(out.Reason, "login failed")}, Endpoint{})
}

func (h *Host) finalizeLocalNativeLogin(l *localNativeLogin, out nativeAuthOutcome) {
	syncDisks()
	h.stopLocalServerOnly(false)
	_ = os.Remove(filepath.Join(l.stagingDir, "2fa.txt"))
	accountName := firstNonEmpty(out.Account, l.username)
	_ = writeFileDurably(filepath.Join(l.stagingDir, "APPLE_ID"), []byte(accountName+"\n"), 0o600)
	_ = prepareAccountDir(l.stagingDir)
	if err := swapAccountDir(l.stagingDir, l.finalDir); err != nil {
		_ = os.RemoveAll(l.stagingDir)
		close(l.settled)
		h.finishLocalNativeLogin(l, loginReply{Code: 1, Msg: fmt.Sprintf("saving signed-in session failed: %v", err)}, Endpoint{})
		return
	}
	region := firstNonEmpty(out.Region, strings.ToLower(readTrimmedFile(filepath.Join(l.finalDir, "STOREFRONT_ID"))))
	h.upsertLocalRegistry(l.id, accountName, region)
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

func (h *Host) waitLocalNativeLogin(ctx context.Context, l *localNativeLogin, auth *nativeAuthSession, mayPrompt bool) (loginReply, Endpoint, error) {
	timer := time.NewTimer(nativeLoginTimeout)
	defer timer.Stop()
	var prompted <-chan struct{}
	if mayPrompt {
		prompted = auth.Prompted()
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
	if l == nil {
		return loginReply{Code: 1, Msg: "no pending login for this account, restart login without code"}, Endpoint{}, nil
	}
	auth := l.getAuth()
	if auth == nil || !isClosedCh(auth.Prompted()) || isClosedCh(l.aborted) || auth.Aborted() || isClosedCh(l.settled) {
		return loginReply{Code: 1, Msg: "no pending login for this account, restart login without code"}, Endpoint{}, nil
	}
	if err := auth.SubmitCode(code); err != nil {
		return loginReply{Code: 1, Msg: fmt.Sprintf("writing the code failed: %v", err)}, Endpoint{}, nil
	}
	return h.waitLocalNativeLogin(ctx, l, auth, false)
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
			targetID = InstanceID(selector)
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
	if dir, ok := safeJoinUnder(instancesDir, targetID); ok {
		_ = os.RemoveAll(dir)
	}
	if loginDir, ok := safeJoinUnder(instancesDir, targetID+".login"); ok {
		_ = os.RemoveAll(loginDir)
	}
	h.removeLocalRegistry(targetID)
	return nil
}
