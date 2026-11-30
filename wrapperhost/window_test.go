package wrapperhost

import (
	"context"
	"errors"
	"net/url"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"
)

type fakeSignInProcess struct {
	done   chan error
	killed chan struct{}
	once   sync.Once
}

func newFakeSignInProcess() *fakeSignInProcess {
	return &fakeSignInProcess{
		done:   make(chan error, 1),
		killed: make(chan struct{}),
	}
}

func (f *fakeSignInProcess) Done() <-chan error { return f.done }

func (f *fakeSignInProcess) Kill() error {
	f.once.Do(func() {
		close(f.killed)
		f.done <- errors.New("killed")
	})
	return nil
}

func makeSignInApp(t *testing.T, root string) string {
	t.Helper()
	app := filepath.Join(root, "bin", signInWindowAppName)
	if err := os.MkdirAll(filepath.Join(app, "Contents", "MacOS"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(signInWindowExecutable(app), []byte("#!/bin/sh\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	return app
}

func finishSessionFromURL(t *testing.T, h *Host, rawURL string, out LoginOutcome) {
	t.Helper()
	u, err := url.Parse(rawURL)
	if err != nil {
		t.Fatal(err)
	}
	sid := u.Query().Get("session")
	if sid == "" {
		t.Fatalf("sign-in URL has no session: %s", u.RawQuery)
	}
	sess := h.lb.activeSession(sid)
	if sess == nil {
		t.Fatal("login session not active")
	}
	sess.finish(out)
}

// The sign-in window is found beside amdl-vz in the artifact roots an app
// already injects into the host.
func TestSignInAppPathLookup(t *testing.T) {
	root := t.TempDir()
	app := makeSignInApp(t, root)
	h, _ := newTestHost(t, Options{})
	if err := h.Configure(Config{ArtifactRoots: []string{root}}); err != nil {
		t.Fatal(err)
	}
	if got := h.signInAppPath(); got != app {
		t.Fatalf("sign-in app path = %q, want %q", got, app)
	}
}

// ShowSignIn passes the language to the window and the page, and the finished
// login session becomes the API's outcome.
func TestShowSignInWindowOutcome(t *testing.T) {
	root := t.TempDir()
	app := makeSignInApp(t, root)
	h, _ := newTestHost(t, Options{})
	if err := h.Configure(Config{ArtifactRoots: []string{root}}); err != nil {
		t.Fatal(err)
	}

	proc := newFakeSignInProcess()
	type launch struct {
		app  string
		url  string
		lang string
	}
	launched := make(chan launch, 1)
	oldStart := startSignInWindow
	startSignInWindow = func(ctx context.Context, appPath, loginURL, lang string) (signInWindowProcess, error) {
		launched <- launch{app: appPath, url: loginURL, lang: lang}
		return proc, nil
	}
	t.Cleanup(func() { startSignInWindow = oldStart })

	type result struct {
		out LoginOutcome
		err error
	}
	resultCh := make(chan result, 1)
	go func() {
		out, err := h.ShowSignIn(context.Background(), "zh-Hans")
		resultCh <- result{out: out, err: err}
	}()

	var got launch
	select {
	case got = <-launched:
	case <-time.After(2 * time.Second):
		t.Fatal("sign-in window was not launched")
	}
	if got.app != app || got.lang != "zh-CN" {
		t.Fatalf("launch = %+v, want app %q lang zh-CN", got, app)
	}
	u, err := url.Parse(got.url)
	if err != nil || u.Query().Get("lang") != "zh-CN" {
		t.Fatalf("login URL lang = %q, err %v", u.Query().Get("lang"), err)
	}
	finishSessionFromURL(t, h, got.url, LoginOutcome{SignedIn: true, Token: "test-token", Region: "jp"})

	select {
	case result := <-resultCh:
		if result.err != nil || !result.out.SignedIn || result.out.Token != "test-token" || result.out.Region != "jp" {
			t.Fatalf("outcome = %+v, err %v", result.out, result.err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("ShowSignIn did not return the login outcome")
	}
	select {
	case <-proc.killed:
	case <-time.After(500 * time.Millisecond):
		t.Fatal("lingering sign-in window was not killed")
	}
}

// Without the window app, ShowSignIn keeps the browser flow and still answers
// the session's outcome.
func TestShowSignInFallsBackToBrowser(t *testing.T) {
	h, _ := newTestHost(t, Options{})
	opened := make(chan string, 1)
	oldOpen := openSignInURL
	openSignInURL = func(ctx context.Context, address string) error {
		opened <- address
		return nil
	}
	t.Cleanup(func() { openSignInURL = oldOpen })

	type result struct {
		out LoginOutcome
		err error
	}
	resultCh := make(chan result, 1)
	go func() {
		out, err := h.ShowSignIn(context.Background(), "en")
		resultCh <- result{out: out, err: err}
	}()

	var address string
	select {
	case address = <-opened:
	case <-time.After(2 * time.Second):
		t.Fatal("browser sign-in page was not opened")
	}
	finishSessionFromURL(t, h, address, LoginOutcome{SignedIn: true, Token: "test-token"})
	select {
	case result := <-resultCh:
		if result.err != nil || !result.out.SignedIn {
			t.Fatalf("outcome = %+v, err %v", result.out, result.err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("browser fallback did not return the login outcome")
	}
}

// Closing the sign-in window before the page finishes ends the wait without a
// sign-in instead of leaving the session held open.
func TestShowSignInWindowCloseEndsWait(t *testing.T) {
	root := t.TempDir()
	makeSignInApp(t, root)
	h, _ := newTestHost(t, Options{})
	if err := h.Configure(Config{ArtifactRoots: []string{root}}); err != nil {
		t.Fatal(err)
	}

	proc := newFakeSignInProcess()
	launched := make(chan string, 1)
	oldStart := startSignInWindow
	startSignInWindow = func(ctx context.Context, appPath, loginURL, lang string) (signInWindowProcess, error) {
		launched <- loginURL
		return proc, nil
	}
	t.Cleanup(func() { startSignInWindow = oldStart })

	type result struct {
		out LoginOutcome
		err error
	}
	resultCh := make(chan result, 1)
	go func() {
		out, err := h.ShowSignIn(context.Background(), "en")
		resultCh <- result{out: out, err: err}
	}()
	var loginURL string
	select {
	case loginURL = <-launched:
	case <-time.After(2 * time.Second):
		t.Fatal("sign-in window was not launched")
	}
	proc.done <- errors.New("exit status 1")

	select {
	case result := <-resultCh:
		if result.err != nil || result.out.SignedIn {
			t.Fatalf("outcome = %+v, err %v", result.out, result.err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("ShowSignIn kept waiting after the window closed")
	}

	u, err := url.Parse(loginURL)
	if err != nil {
		t.Fatal(err)
	}
	if sess := h.lb.activeSession(u.Query().Get("session")); sess != nil {
		t.Fatal("closed sign-in session is still active")
	}
}

// Canceling ShowSignIn kills a window that is still open.
func TestShowSignInCancelKillsWindow(t *testing.T) {
	root := t.TempDir()
	makeSignInApp(t, root)
	h, _ := newTestHost(t, Options{})
	if err := h.Configure(Config{ArtifactRoots: []string{root}}); err != nil {
		t.Fatal(err)
	}

	proc := newFakeSignInProcess()
	launched := make(chan struct{})
	oldStart := startSignInWindow
	startSignInWindow = func(ctx context.Context, appPath, loginURL, lang string) (signInWindowProcess, error) {
		close(launched)
		return proc, nil
	}
	t.Cleanup(func() { startSignInWindow = oldStart })

	ctx, cancel := context.WithCancel(context.Background())
	errCh := make(chan error, 1)
	go func() {
		_, err := h.ShowSignIn(ctx, "en")
		errCh <- err
	}()
	select {
	case <-launched:
	case <-time.After(2 * time.Second):
		t.Fatal("sign-in window was not launched")
	}
	cancel()
	select {
	case err := <-errCh:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("ShowSignIn error = %v, want context.Canceled", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("ShowSignIn did not stop after cancellation")
	}
	select {
	case <-proc.killed:
	case <-time.After(500 * time.Millisecond):
		t.Fatal("sign-in window was not killed")
	}
}
