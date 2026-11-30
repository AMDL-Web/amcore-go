package wrapperhost

import (
	"context"
	"fmt"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"time"
)

const (
	signInWindowAppName  = "Apple Music Sign-In.app"
	signInWindowExecName = "wrapper-signin"
)

type signInWindowProcess interface {
	Done() <-chan error
	Kill() error
}

type signInWindowLauncher func(ctx context.Context, appPath, loginURL, lang string) (signInWindowProcess, error)

type signInCommandLauncher func(ctx context.Context, command []string, loginURL, lang string) (signInWindowProcess, error)

var (
	startSignInWindow  signInWindowLauncher  = launchSignInWindow
	startSignInCommand signInCommandLauncher = launchSignInCommand
	openSignInURL                            = openSignInURLInBrowser
)

type execSignInWindow struct {
	cmd  *exec.Cmd
	done chan error
}

func (p *execSignInWindow) Done() <-chan error { return p.done }

func (p *execSignInWindow) Kill() error {
	if p.cmd == nil || p.cmd.Process == nil {
		return nil
	}
	_ = p.cmd.Process.Kill()
	return nil
}

func launchSignInCommand(ctx context.Context, command []string, loginURL, lang string) (signInWindowProcess, error) {
	if len(command) == 0 || strings.TrimSpace(command[0]) == "" {
		return nil, fmt.Errorf("empty sign-in window command")
	}
	args := make([]string, 0, len(command)+4)
	args = append(args, command[1:]...)
	args = append(args, loginURL, "--lang", lang)
	switch strings.ToLower(strings.TrimSpace(os.Getenv("WRAPPERHOST_SIGNIN_APPEARANCE"))) {
	case "light", "dark":
		args = append(args, "--appearance", strings.ToLower(strings.TrimSpace(os.Getenv("WRAPPERHOST_SIGNIN_APPEARANCE"))))
	}
	cmd := exec.CommandContext(ctx, command[0], args...)
	suppressConsoleForGUI(cmd)
	if err := cmd.Start(); err != nil {
		return nil, err
	}
	p := &execSignInWindow{cmd: cmd, done: make(chan error, 1)}
	go func() {
		p.done <- cmd.Wait()
	}()
	return p, nil
}

func launchSignInWindow(ctx context.Context, appPath, loginURL, lang string) (signInWindowProcess, error) {
	exe := filepath.Join(appPath, "Contents", "MacOS", signInWindowExecName)
	args := []string{loginURL, "--lang", lang}
	switch strings.ToLower(strings.TrimSpace(os.Getenv("WRAPPERHOST_SIGNIN_APPEARANCE"))) {
	case "light", "dark":
		args = append(args, "--appearance", strings.ToLower(strings.TrimSpace(os.Getenv("WRAPPERHOST_SIGNIN_APPEARANCE"))))
	}
	cmd := exec.CommandContext(ctx, exe, args...)
	if err := cmd.Start(); err != nil {
		return nil, err
	}
	p := &execSignInWindow{cmd: cmd, done: make(chan error, 1)}
	go func() {
		p.done <- cmd.Wait()
	}()
	return p, nil
}

func openSignInURLInBrowser(ctx context.Context, address string) error {
	var cmd *exec.Cmd
	switch runtime.GOOS {
	case "darwin":
		cmd = exec.CommandContext(ctx, "open", address)
	case "windows":
		cmd = exec.CommandContext(ctx, "rundll32", "url.dll,FileProtocolHandler", address)
		hideConsoleWindow(cmd)
	default:
		cmd = exec.CommandContext(ctx, "xdg-open", address)
	}
	if err := cmd.Start(); err != nil {
		return err
	}
	go func() {
		_ = cmd.Wait()
	}()
	return nil
}

func (h *loopbackHTTP) finishLoginSession(sessionID string, out LoginOutcome) {
	h.mu.Lock()
	sess := h.sessions[sessionID]
	if sess != nil {
		delete(h.sessions, sessionID)
	}
	h.mu.Unlock()
	if sess != nil {
		sess.finish(out)
	}
}

func signInWindowExecutable(appPath string) string {
	return filepath.Join(appPath, "Contents", "MacOS", signInWindowExecName)
}

func validSignInWindowApp(path string) bool {
	st, err := os.Stat(path)
	return err == nil && st.IsDir() && isExecutableFile(signInWindowExecutable(path))
}

func (h *Host) signInAppPath() string {
	if override := strings.TrimSpace(os.Getenv("WRAPPERHOST_SIGNIN_APP")); override != "" && validSignInWindowApp(override) {
		return override
	}
	h.mu.Lock()
	roots := append([]string(nil), h.cfg.SignInAppRoots...)
	roots = append(roots, h.artifactRootsLocked()...)
	h.mu.Unlock()

	seen := map[string]bool{}
	for _, root := range roots {
		root = strings.TrimSpace(root)
		if root == "" || seen[root] {
			continue
		}
		seen[root] = true
		candidates := []string{filepath.Join(root, "bin", signInWindowAppName), filepath.Join(root, signInWindowAppName)}
		if strings.HasSuffix(root, ".app") {
			candidates = append([]string{root}, candidates...)
		}
		for _, candidate := range candidates {
			if validSignInWindowApp(candidate) {
				return candidate
			}
		}
	}
	return ""
}

func normalizeSignInLanguage(lang string) string {
	if strings.HasPrefix(strings.ToLower(strings.TrimSpace(lang)), "zh") {
		return "zh-CN"
	}
	return "en"
}

func signInURLWithLang(loginURL, lang string) string {
	u, err := url.Parse(loginURL)
	if err != nil {
		return loginURL
	}
	q := u.Query()
	q.Set("lang", lang)
	u.RawQuery = q.Encode()
	return u.String()
}

// ShowSignIn starts a one-time loopback sign-in, shows it in the bundled
// sign-in window when that app is present, and waits for the credentials the
// page sends to the wrapper. Without the window app it opens the same page in
// the default browser. Closing the window before signing in ends the wait as
// an unsigned outcome; canceling ctx closes the window.
func (h *Host) ShowSignIn(ctx context.Context, lang string) (LoginOutcome, error) {
	loginURL, sessionID, err := h.StartLogin()
	if err != nil {
		return LoginOutcome{}, err
	}
	defer h.lb.finishLoginSession(sessionID, LoginOutcome{SignedIn: false})
	lang = normalizeSignInLanguage(lang)
	loginURL = signInURLWithLang(loginURL, lang)

	h.mu.Lock()
	winCmd := append([]string(nil), h.cfg.SignInWindowCommand...)
	h.mu.Unlock()

	var proc signInWindowProcess
	switch {
	case len(winCmd) > 0 && strings.TrimSpace(winCmd[0]) != "":
		proc, err = startSignInCommand(ctx, winCmd, loginURL, lang)
		if err != nil {
			return LoginOutcome{}, fmt.Errorf("start sign-in window: %w", err)
		}
	default:
		appPath := h.signInAppPath()
		if appPath == "" {
			if err := openSignInURL(ctx, loginURL); err != nil {
				return LoginOutcome{}, fmt.Errorf("open browser sign-in page: %w", err)
			}
			return h.WaitLogin(ctx, sessionID, loginSessionTTL)
		}
		proc, err = startSignInWindow(ctx, appPath, loginURL, lang)
		if err != nil {
			return LoginOutcome{}, fmt.Errorf("start sign-in window: %w", err)
		}
	}

	type waitResult struct {
		out LoginOutcome
		err error
	}
	waitCtx, cancelWait := context.WithCancel(ctx)
	defer cancelWait()
	resultCh := make(chan waitResult, 1)
	go func() {
		out, err := h.WaitLogin(waitCtx, sessionID, loginSessionTTL)
		resultCh <- waitResult{out: out, err: err}
	}()

	stopWindow := func(grace time.Duration) {
		if grace > 0 {
			select {
			case <-proc.Done():
				return
			case <-time.After(grace):
			}
		}
		_ = proc.Kill()
		select {
		case <-proc.Done():
		case <-time.After(2 * time.Second):
		}
	}

	select {
	case result := <-resultCh:
		if result.err == nil && result.out.SignedIn {
			stopWindow(900 * time.Millisecond)
		} else {
			stopWindow(0)
		}
		return result.out, result.err
	case <-proc.Done():
		timer := time.NewTimer(150 * time.Millisecond)
		select {
		case result := <-resultCh:
			timer.Stop()
			stopWindow(0)
			return result.out, result.err
		case <-timer.C:
		}
		cancelWait()
		if err := ctx.Err(); err != nil {
			return LoginOutcome{}, err
		}
		return LoginOutcome{SignedIn: false}, nil
	case <-ctx.Done():
		cancelWait()
		_ = proc.Kill()
		select {
		case <-proc.Done():
		case <-time.After(2 * time.Second):
		}
		return LoginOutcome{}, ctx.Err()
	}
}
