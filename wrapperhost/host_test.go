package wrapperhost

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/AMDL-Web/amcore-go/amhelper"
)

type fakeAmhelper struct {
	base    string
	wrapper string
	key     string
	sets    int
	closed  bool
}

func (f *fakeAmhelper) Base() string { return f.base }
func (f *fakeAmhelper) Close() error {
	f.closed = true
	return nil
}
func (f *fakeAmhelper) SetWrapper(wrapperURL, wrapperKey string) error {
	f.wrapper, f.key = wrapperURL, wrapperKey
	f.sets++
	return nil
}

func newTestHost(t *testing.T, opts Options) (*Host, *fakeAmhelper) {
	t.Helper()
	fake := &fakeAmhelper{base: "http://127.0.0.1:1/amhelper"}
	opts.StartAmhelper = func(cfg amhelper.Config) (AmhelperServer, error) {
		fake.wrapper, fake.key = cfg.Wrapper, cfg.Token
		return fake, nil
	}
	h, err := New(opts)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(h.Close)
	return h, fake
}

// The loopback sign-in page drives wrapper-manager's two-step login without
// exposing the one-time session to another origin.
func TestRemoteLogin2FA(t *testing.T) {
	var (
		mu       sync.Mutex
		loggedIn bool
	)
	fakeWrapper := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer test-wrapper-key" {
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/status":
			mu.Lock()
			ok := loggedIn
			mu.Unlock()
			accts := []map[string]any{}
			regions := []string{}
			if ok {
				accts = append(accts, map[string]any{"id": "11111111-1111-1111-1111-111111111111", "name": "user@example.com", "region": "jp", "ready": true})
				regions = append(regions, "jp")
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"code": 0,
				"msg":  "SUCCESS",
				"data": map[string]any{"ready": ok, "regions": regions, "instances": accts},
			})
		case "/login":
			var body struct {
				Username string `json:"username"`
				Password string `json:"password"`
				Code     string `json:"code"`
			}
			_ = json.NewDecoder(r.Body).Decode(&body)
			if body.Code == "" {
				_ = json.NewEncoder(w).Encode(map[string]any{
					"code": 2,
					"msg":  "2fa code require",
					"data": map[string]any{"loginId": "11111111-1111-1111-1111-111111111111"},
				})
				return
			}
			if body.Code != "123456" {
				_ = json.NewEncoder(w).Encode(map[string]any{"code": -1, "msg": "wrong 2fa code"})
				return
			}
			mu.Lock()
			loggedIn = true
			mu.Unlock()
			_ = json.NewEncoder(w).Encode(map[string]any{
				"code": 0,
				"msg":  "SUCCESS",
				"data": map[string]any{"loginId": "11111111-1111-1111-1111-111111111111"},
			})
		case "/token":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"code": 0,
				"msg":  "SUCCESS",
				"data": map[string]any{
					"token":           "fake-media-user-token",
					"region":          "jp",
					"account":         "11111111-1111-1111-1111-111111111111",
					"next_refresh_at": 123456,
				},
			})
		default:
			http.NotFound(w, r)
		}
	}))
	defer fakeWrapper.Close()

	h, fake := newTestHost(t, Options{})
	if err := h.Configure(Config{DataDir: t.TempDir(), Mode: "remote", RemoteURL: fakeWrapper.URL, RemoteKey: "test-wrapper-key"}); err != nil {
		t.Fatal(err)
	}
	if _, err := h.AmhelperBase(); err != nil {
		t.Fatal(err)
	}
	if fake.wrapper != fakeWrapper.URL || fake.key != "test-wrapper-key" {
		t.Fatalf("amhelper wrapper = %q", fake.wrapper)
	}

	st, err := h.Status(context.Background())
	if err != nil || st.Mode != "remote" {
		t.Fatalf("status = %+v %v", st, err)
	}
	if err := h.Wake(context.Background()); err != nil {
		t.Fatal(err)
	}

	loginURL, sid, err := h.StartLogin()
	if err != nil {
		t.Fatal(err)
	}
	waitCh := make(chan LoginOutcome, 1)
	errCh := make(chan error, 1)
	go func() {
		out, err := h.WaitLogin(context.Background(), sid, 10*time.Second)
		waitCh <- out
		errCh <- err
	}()

	pageResp, err := http.Get(loginURL)
	if err != nil {
		t.Fatal(err)
	}
	pageBytes, _ := io.ReadAll(pageResp.Body)
	_ = pageResp.Body.Close()
	if pageResp.StatusCode != http.StatusOK {
		t.Fatalf("login page status = %d", pageResp.StatusCode)
	}
	if pageResp.Header.Get("X-Frame-Options") != "DENY" || pageResp.Header.Get("X-Content-Type-Options") != "nosniff" {
		t.Fatalf("security headers missing: %v", pageResp.Header)
	}
	csrfMatch := regexp.MustCompile(`const csrf = "([0-9a-f]+)"`).FindSubmatch(pageBytes)
	submitMatch := regexp.MustCompile(`const submitUrl = "([^"]+)"`).FindSubmatch(pageBytes)
	if csrfMatch == nil || submitMatch == nil {
		t.Fatal("failed to parse csrf/submitUrl from login page")
	}
	csrf := string(csrfMatch[1])
	submitURL := strings.Split(loginURL, "/")[0] + "//" + strings.Split(loginURL, "/")[2] + string(submitMatch[1])

	badBody, _ := json.Marshal(map[string]string{"sessionId": sid, "csrf": "wrong", "username": "u@example.com", "password": "pw"})
	badResp, err := http.Post(submitURL, "application/json", bytes.NewReader(badBody))
	if err != nil {
		t.Fatal(err)
	}
	_ = badResp.Body.Close()
	if badResp.StatusCode != http.StatusForbidden {
		t.Fatalf("bad CSRF status = %d, want 403", badResp.StatusCode)
	}

	step1, _ := json.Marshal(map[string]string{"sessionId": sid, "csrf": csrf, "username": "u@example.com", "password": "pw"})
	r1, err := http.Post(submitURL, "application/json", bytes.NewReader(step1))
	if err != nil {
		t.Fatal(err)
	}
	var m1 map[string]any
	_ = json.NewDecoder(r1.Body).Decode(&m1)
	_ = r1.Body.Close()
	if m1["status"] != "2fa" {
		t.Fatalf("step1 status = %v, want 2fa", m1)
	}

	step2, _ := json.Marshal(map[string]string{"sessionId": sid, "csrf": csrf, "username": "u@example.com", "password": "pw", "code": "123456"})
	r2, err := http.Post(submitURL, "application/json", bytes.NewReader(step2))
	if err != nil {
		t.Fatal(err)
	}
	var m2 map[string]any
	_ = json.NewDecoder(r2.Body).Decode(&m2)
	_ = r2.Body.Close()
	if m2["status"] != "ok" {
		t.Fatalf("step2 status = %v, want ok", m2)
	}

	out := <-waitCh
	if err := <-errCh; err != nil {
		t.Fatal(err)
	}
	if !out.SignedIn || out.Token != "fake-media-user-token" || out.Region != "jp" || out.Instance != "11111111-1111-1111-1111-111111111111" || out.Next != 123456 {
		t.Fatalf("unexpected login outcome: %+v", out)
	}

	accts, mode, err := h.Accounts(context.Background())
	if err != nil || mode != "remote" || len(accts) != 1 {
		t.Fatalf("accounts = %+v %s %v", accts, mode, err)
	}
	tok, err := h.Token(context.Background(), accts[0].ID)
	if err != nil || tok.Token != "fake-media-user-token" || tok.Source != "remote" || tok.Instance != accts[0].ID || tok.Next != 123456 {
		t.Fatalf("token = %+v %v", tok, err)
	}
	// An Apple ID selector resolves to the canonical instance ID before refresh.
	tok, err = h.Token(context.Background(), "user@example.com")
	if err != nil || tok.Instance != accts[0].ID {
		t.Fatalf("token by Apple ID = %+v %v", tok, err)
	}
}

// Automatic mode prefers a remote address, then local artifacts, and explicit
// local mode is unavailable without them.
func TestModeSelectionAndArtifacts(t *testing.T) {
	oldOS, oldArch := localGOOS, localGOARCH
	localGOOS, localGOARCH = "darwin", "arm64"
	defer func() { localGOOS, localGOARCH = oldOS, oldArch }()

	root := t.TempDir()
	if err := os.MkdirAll(filepath.Join(root, "bin"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "bin", "amdl-vz"), []byte("#!/bin/sh\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	rt := filepath.Join(root, "vz-runtime")
	if err := os.MkdirAll(rt, 0o755); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"Image", "amdl-vz-initramfs.cpio.gz"} {
		if err := os.WriteFile(filepath.Join(rt, name), []byte("test"), 0o644); err != nil {
			t.Fatal(err)
		}
	}

	h, _ := newTestHost(t, Options{})
	if err := h.Configure(Config{ArtifactRoots: []string{root}, Mode: "auto"}); err != nil {
		t.Fatal(err)
	}
	if got := h.Mode(); got != "local" {
		t.Fatalf("auto with artifacts = %s, want local", got)
	}
	if err := h.Configure(Config{ArtifactRoots: []string{root}, Mode: "auto", RemoteURL: "http://wrapper.example/"}); err != nil {
		t.Fatal(err)
	}
	if got := h.Mode(); got != "remote" {
		t.Fatalf("auto with remote = %s, want remote", got)
	}
	if err := h.Configure(Config{Mode: "local"}); err != nil {
		t.Fatal(err)
	}
	if got := h.Mode(); got != "none" {
		t.Fatalf("local without artifacts = %s, want none", got)
	}
}

// A stand-in amdl-vz process proves boot, readiness, idle shutdown, and the
// login page's availability through the same lifecycle the real VM uses.
func TestLocalLifecycleAndIdleShutdown(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("amdl-vz is macOS-only; Windows CreateProcess requires .exe suffix")
	}
	oldOS, oldArch := localGOOS, localGOARCH
	localGOOS, localGOARCH = "darwin", "arm64"
	defer func() { localGOOS, localGOARCH = oldOS, oldArch }()
	t.Setenv("WRAPPERHOST_FAKE_VZ", "1")

	root := t.TempDir()
	binDir := filepath.Join(root, "bin")
	if err := os.MkdirAll(binDir, 0o755); err != nil {
		t.Fatal(err)
	}
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(exe)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(binDir, "amdl-vz"), data, 0o755); err != nil {
		t.Fatal(err)
	}
	rt := filepath.Join(root, "vz-runtime")
	if err := os.MkdirAll(rt, 0o755); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"Image", "amdl-vz-initramfs.cpio.gz"} {
		if err := os.WriteFile(filepath.Join(rt, name), []byte("test"), 0o644); err != nil {
			t.Fatal(err)
		}
	}

	h, _ := newTestHost(t, Options{ReadyTimeout: 3 * time.Second, IdleTimeout: 120 * time.Millisecond})
	if err := h.Configure(Config{DataDir: t.TempDir(), ArtifactRoots: []string{root}, Mode: "local"}); err != nil {
		t.Fatal(err)
	}
	ep, err := h.Endpoint(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if ep.Mode != "local" || ep.URL == "" || ep.Key == "" {
		t.Fatalf("endpoint = %+v", ep)
	}
	st, err := h.Status(context.Background())
	if err != nil || !st.Ready || st.Mode != "local" {
		t.Fatalf("local status = %+v %v", st, err)
	}
	loginURL, _, err := h.StartLogin()
	if err != nil {
		t.Fatal(err)
	}
	resp, err := http.Get(loginURL)
	if err != nil {
		t.Fatal(err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("login page status = %d", resp.StatusCode)
	}
	_, sid, _ := strings.Cut(loginURL, "session=")
	_, _ = h.WaitLogin(context.Background(), sid, time.Millisecond)

	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		h.mu.Lock()
		running := h.localCmd != nil
		h.mu.Unlock()
		if !running {
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatal("local wrapper did not shut down when idle")
}

// startLocal must wait until wrapper-manager reports data.ready=true so the
// first Accounts call after a cold boot doesn't race persisted account startup.
func TestLocalWrapperWaitsForAccountsReady(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("amdl-vz is macOS-only; Windows CreateProcess requires .exe suffix")
	}
	oldOS, oldArch := localGOOS, localGOARCH
	localGOOS, localGOARCH = "darwin", "arm64"
	defer func() { localGOOS, localGOARCH = oldOS, oldArch }()

	t.Setenv("WRAPPERHOST_FAKE_VZ", "1")
	t.Setenv("WRAPPERHOST_FAKE_VZ_WARMUP", "3")
	root := t.TempDir()
	binDir := filepath.Join(root, "bin")
	vzDir := filepath.Join(root, "vz-runtime")
	if err := os.MkdirAll(binDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(vzDir, 0o755); err != nil {
		t.Fatal(err)
	}
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(exe)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(binDir, "amdl-vz"), data, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(vzDir, "Image"), []byte("kernel"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(vzDir, "amdl-vz-initramfs.cpio.gz"), []byte("initrd"), 0o644); err != nil {
		t.Fatal(err)
	}

	h, _ := newTestHost(t, Options{ReadyTimeout: 5 * time.Second, IdleTimeout: time.Minute})
	if err := h.Configure(Config{DataDir: t.TempDir(), ArtifactRoots: []string{root}, Mode: "local"}); err != nil {
		t.Fatal(err)
	}
	accts, mode, err := h.Accounts(context.Background())
	if err != nil {
		t.Fatalf("Accounts after cold boot: %v", err)
	}
	if mode != "local" {
		t.Fatalf("mode = %q, want local", mode)
	}
	acct, err := SelectAccount(accts, "8b53e7b4-c296-5726-bbf5-fb02433aba86")
	if err != nil {
		t.Fatalf("SelectAccount immediately after cold boot failed: %v (accounts=%+v)", err, accts)
	}
	if !acct.Ready || acct.Region != "cn" {
		t.Fatalf("unexpected account: %+v", acct)
	}
}

// ProbeRemote inspects a remote wrapper without altering the host's configured
// mode or stopping an active local wrapper.
func TestProbeRemote(t *testing.T) {
	var (
		mu       sync.Mutex
		response func(w http.ResponseWriter, r *http.Request)
	)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		fn := response
		mu.Unlock()
		fn(w, r)
	}))
	defer srv.Close()

	h, _ := newTestHost(t, Options{})
	if err := h.Configure(Config{Mode: "none"}); err != nil {
		t.Fatal(err)
	}

	// 1. Multi-account wrapper-manager
	mu.Lock()
	response = func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer secret" {
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"code":0,"data":{"ready":true,"regions":["cn","jp"],"instances":[{"id":"id-1","name":"a@example.com","region":"cn","ready":true},{"id":"id-2","name":"b@example.com","region":"jp","ready":false}]}}`)
	}
	mu.Unlock()

	if _, err := h.ProbeRemote(context.Background(), srv.URL, "wrong"); err == nil {
		t.Fatal("expected 401 error for wrong key")
	}
	probe, err := h.ProbeRemote(context.Background(), srv.URL, "secret")
	if err != nil {
		t.Fatalf("ProbeRemote multi: %v", err)
	}
	if len(probe.Accounts) != 2 || !probe.Accounts[0].Ready || probe.Accounts[1].Ready {
		t.Fatalf("unexpected accounts: %+v", probe.Accounts)
	}
	if h.Mode() != "none" {
		t.Fatalf("ProbeRemote mutated host mode to %q", h.Mode())
	}

	// 2. Single-account wrapper-lite (regions + name, no instances)
	mu.Lock()
	response = func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"code":0,"data":{"regions":["us"],"name":"lite@example.com"}}`)
	}
	mu.Unlock()
	probe, err = h.ProbeRemote(context.Background(), srv.URL, "")
	if err != nil {
		t.Fatalf("ProbeRemote lite: %v", err)
	}
	if len(probe.Accounts) != 1 || probe.Accounts[0].Name != "lite@example.com" || probe.Accounts[0].Region != "us" || !probe.Accounts[0].Ready {
		t.Fatalf("unexpected lite probe: %+v", probe)
	}

	// 3. Decrypt-only wrapper (404 on /status)
	mu.Lock()
	response = func(w http.ResponseWriter, r *http.Request) {
		http.NotFound(w, r)
	}
	mu.Unlock()
	probe, err = h.ProbeRemote(context.Background(), srv.URL, "")
	if err != nil {
		t.Fatalf("ProbeRemote 404: %v", err)
	}
	if probe.StatusSupported || len(probe.Accounts) != 0 {
		t.Fatalf("unexpected 404 probe: %+v", probe)
	}

	// 4. Bare host:port without scheme auto-completes to http:// and connects.
	bareAddr := strings.TrimPrefix(srv.URL, "http://")
	probe, err = h.ProbeRemote(context.Background(), bareAddr, "")
	if err != nil {
		t.Fatalf("ProbeRemote bare host:port (%q): %v", bareAddr, err)
	}
	if probe.URL != srv.URL {
		t.Fatalf("ProbeRemote bare URL = %q, want %q", probe.URL, srv.URL)
	}
}

func TestNormalizeRemoteURL(t *testing.T) {
	cases := []struct {
		in      string
		want    string
		wantErr bool
	}{
		{"https://wrapper.example.com/", "https://wrapper.example.com", false},
		{"http://token.lan/", "http://token.lan", false},
		{"wrapper.example.com", "https://wrapper.example.com", false},
		{"wrapper.example.com/api/", "https://wrapper.example.com/api", false},
		{"wrapper.example.com:443", "https://wrapper.example.com:443", false},
		{"wrapper.example.com:8080", "http://wrapper.example.com:8080", false},
		{"token.lan", "http://token.lan", false},
		{"myhost.local", "http://myhost.local", false},
		{"localhost", "http://localhost", false},
		{"localhost:12340", "http://localhost:12340", false},
		{"127.0.0.1:12340", "http://127.0.0.1:12340", false},
		{"192.168.1.50", "http://192.168.1.50", false},
		{"[::1]:12340", "http://[::1]:12340", false},
		{"nas", "http://nas", false},
		{"ftp://wrapper.example.com", "", true},
		{"", "", true},
	}
	for _, tc := range cases {
		got, err := NormalizeRemoteURL(tc.in)
		if tc.wantErr {
			if err == nil {
				t.Errorf("NormalizeRemoteURL(%q) = %q, want error", tc.in, got)
			}
			continue
		}
		if err != nil {
			t.Errorf("NormalizeRemoteURL(%q) err = %v", tc.in, err)
			continue
		}
		if got != tc.want {
			t.Errorf("NormalizeRemoteURL(%q) = %q, want %q", tc.in, got, tc.want)
		}
	}
}

func TestMain(m *testing.M) {
	if os.Getenv("WRAPPERHOST_FAKE_VZ") == "1" {
		runFakeVZ()
		return
	}
	if os.Getenv("WRAPPERHOST_FAKE_NATIVE") == "1" {
		runFakeNativeV2()
		return
	}
	os.Exit(m.Run())
}

func runFakeVZ() {
	port := ""
	for i, arg := range os.Args {
		if arg == "-host-port" && i+1 < len(os.Args) {
			port = os.Args[i+1]
		}
	}
	if port == "" {
		os.Exit(2)
	}
	warmup := 0
	if raw := os.Getenv("WRAPPERHOST_FAKE_VZ_WARMUP"); raw != "" {
		for _, ch := range raw {
			if ch >= '0' && ch <= '9' {
				warmup = warmup*10 + int(ch-'0')
			}
		}
	}
	var (
		mu    sync.Mutex
		polls int
	)
	mux := http.NewServeMux()
	mux.HandleFunc("GET /status", func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer "+os.Getenv("AMDL_VZ_API_KEY") {
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		mu.Lock()
		polls++
		cur := polls
		mu.Unlock()
		if warmup > 0 && cur <= warmup {
			_, _ = io.WriteString(w, `{"code":0,"msg":"SUCCESS","data":{"ready":false,"regions":[],"instances":[{"id":"8b53e7b4-c296-5726-bbf5-fb02433aba86","name":"user@icloud.com","region":"cn","ready":false}]}}`)
			return
		}
		if warmup > 0 {
			_, _ = io.WriteString(w, `{"code":0,"msg":"SUCCESS","data":{"ready":true,"regions":["cn"],"instances":[{"id":"8b53e7b4-c296-5726-bbf5-fb02433aba86","name":"user@icloud.com","region":"cn","ready":true}]}}`)
			return
		}
		_, _ = io.WriteString(w, `{"code":0,"msg":"SUCCESS","data":{"ready":true,"regions":[],"instances":[]}}`)
	})
	mux.HandleFunc("POST /shutdown", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"code":0,"msg":"SUCCESS","data":{}}`)
	})
	srv := &http.Server{Addr: "127.0.0.1:" + port, Handler: mux}
	go func() {
		_ = srv.ListenAndServe()
	}()
	_, _ = io.Copy(io.Discard, os.Stdin)
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	_ = srv.Shutdown(ctx)
	os.Exit(0)
}
