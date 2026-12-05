package wrapperhost

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

// installFakeNativeV2 copies the current test binary into rtDir as
// native-lite-server (or native-lite-server.exe on Windows) and activates
// WRAPPERHOST_FAKE_NATIVE=1 for the duration of the test.
func installFakeNativeV2(t *testing.T, rtDir string) string {
	t.Helper()
	t.Setenv("WRAPPERHOST_FAKE_NATIVE", "1")
	if err := os.MkdirAll(rtDir, 0o755); err != nil {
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
	dst := filepath.Join(rtDir, nativeServerBinary(runtime.GOOS))
	if err := os.WriteFile(dst, data, 0o755); err != nil {
		t.Fatal(err)
	}
	return dst
}

// runFakeNativeV2 implements a strict native-lite CLI protocol v2 test double.
// It rejects any legacy v1 flags (--serve, --login, --code-from-file,
// --log-level) and any injected NATIVE_RUNTIME_DIR/NATIVE_LITE_RUNTIME_DIR env.
func runFakeNativeV2() {
	if os.Getenv("NATIVE_RUNTIME_DIR") != "" || os.Getenv("NATIVE_LITE_RUNTIME_DIR") != "" {
		fmt.Fprintln(os.Stderr, "unexpected legacy runtime env var")
		os.Exit(2)
	}

	var runtimeDir, baseDir, host, port, proxy string
	authenticate := false
	args := os.Args[1:]
	for i := 0; i < len(args); i++ {
		switch args[i] {
		case "--runtime-dir":
			if i+1 >= len(args) {
				fmt.Fprintln(os.Stderr, "missing --runtime-dir value")
				os.Exit(2)
			}
			i++
			runtimeDir = args[i]
		case "--base-dir":
			if i+1 >= len(args) {
				fmt.Fprintln(os.Stderr, "missing --base-dir value")
				os.Exit(2)
			}
			i++
			baseDir = args[i]
		case "--host":
			if i+1 >= len(args) {
				fmt.Fprintln(os.Stderr, "missing --host value")
				os.Exit(2)
			}
			i++
			host = args[i]
		case "--port":
			if i+1 >= len(args) {
				fmt.Fprintln(os.Stderr, "missing --port value")
				os.Exit(2)
			}
			i++
			port = args[i]
		case "--proxy":
			if i+1 >= len(args) {
				fmt.Fprintln(os.Stderr, "missing --proxy value")
				os.Exit(2)
			}
			i++
			proxy = args[i]
		case "--authenticate":
			authenticate = true
		default:
			fmt.Fprintf(os.Stderr, "unknown or legacy CLI v1 flag: %s\n", args[i])
			os.Exit(2)
		}
	}
	if runtimeDir == "" || baseDir == "" {
		fmt.Fprintln(os.Stderr, "missing --runtime-dir or --base-dir")
		os.Exit(2)
	}

	if authenticate {
		runFakeNativeAuthV2(baseDir)
		return
	}
	if host == "" {
		host = "127.0.0.1"
	}
	if port == "" {
		fmt.Fprintln(os.Stderr, "missing --port")
		os.Exit(2)
	}
	runFakeNativeServeV2(baseDir, host, port, proxy)
}

func emitFakeJSON(v any) {
	raw, _ := json.Marshal(v)
	_, _ = os.Stdout.Write(append(raw, '\n'))
}

func runFakeNativeAuthV2(baseDir string) {
	// Emit noisy stderr lines to verify stderr is never mixed into stdout JSON parsing.
	fmt.Fprintln(os.Stderr, `{"event":"twoFactorRequired","challenge":"from-stderr","timeoutSeconds":999}`)
	fmt.Fprintln(os.Stderr, "[diag] starting CLI v2 auth music_token=should_redact")

	// Read stdin all the way to EOF to verify the host closed stdin after writing one line.
	raw, err := io.ReadAll(io.LimitReader(os.Stdin, 16<<10))
	if err != nil {
		emitFakeJSON(map[string]any{"event": "authResult", "ok": false, "reason": "read stdin failed"})
		os.Exit(2)
	}
	sc := bufio.NewScanner(strings.NewReader(string(raw)))
	if !sc.Scan() {
		emitFakeJSON(map[string]any{"event": "authResult", "ok": false, "reason": "missing credentials JSON"})
		os.Exit(2)
	}
	var creds struct {
		Username string `json:"username"`
		Password string `json:"password"`
	}
	if err := json.Unmarshal([]byte(sc.Text()), &creds); err != nil || creds.Username == "" || creds.Password == "" {
		emitFakeJSON(map[string]any{"event": "authResult", "ok": false, "reason": "invalid credentials JSON"})
		os.Exit(2)
	}

	switch creds.Password {
	case "badpass":
		emitFakeJSON(map[string]any{"event": "authResult", "ok": false, "reason": "wrong password"})
		os.Exit(1)
	case "badinput":
		emitFakeJSON(map[string]any{"event": "authResult", "ok": false, "reason": "invalid input format"})
		os.Exit(2)
	case "timeout":
		emitFakeJSON(map[string]any{"event": "authResult", "ok": false, "reason": "authentication timed out"})
		os.Exit(124)
	}

	if strings.Contains(creds.Username, "2fa") {
		codePath := filepath.Join(baseDir, "2fa.txt")
		_ = os.Remove(codePath)
		emitFakeJSON(map[string]any{
			"event":          "twoFactorRequired",
			"challenge":      "1",
			"timeoutSeconds": 180,
		})
		deadline := time.Now().Add(15 * time.Second)
		if strings.Contains(creds.Username, "2fa-timeout") {
			deadline = time.Now().Add(250 * time.Millisecond)
		}
		var code string
		for time.Now().Before(deadline) {
			if st, err := os.Stat(codePath); err == nil && st.Mode().IsRegular() {
				if runtime.GOOS != "windows" && st.Mode().Perm()&0o077 != 0 {
					emitFakeJSON(map[string]any{"event": "authResult", "ok": false, "reason": fmt.Sprintf("2fa.txt permissions too broad: %o", st.Mode().Perm())})
					os.Exit(1)
				}
				if b, rerr := os.ReadFile(codePath); rerr == nil {
					trimmed := strings.TrimSpace(string(b))
					if trimmed != "" {
						_ = os.Remove(codePath)
						code = trimmed
						break
					}
				}
			}
			time.Sleep(20 * time.Millisecond)
		}
		if code == "" {
			emitFakeJSON(map[string]any{"event": "authResult", "ok": false, "reason": "2fa wait timed out"})
			os.Exit(124)
		}
		if code != "123456" {
			emitFakeJSON(map[string]any{"event": "authResult", "ok": false, "reason": "bad 2fa code"})
			os.Exit(1)
		}
	}

	region := "cn"
	switch {
	case strings.HasPrefix(creds.Username, "jp"):
		region = "jp"
	case strings.HasPrefix(creds.Username, "us"):
		region = "us"
	}
	_ = os.WriteFile(filepath.Join(baseDir, "STOREFRONT_ID"), []byte(region+"\n"), 0o600)
	_ = os.WriteFile(filepath.Join(baseDir, "MUSIC_TOKEN"), []byte("tok-"+creds.Username+"\n"), 0o600)
	_ = os.WriteFile(filepath.Join(baseDir, "APPLE_ID"), []byte(creds.Username+"\n"), 0o600)
	emitFakeJSON(map[string]any{
		"event":   "authResult",
		"ok":      true,
		"account": creds.Username,
		"region":  region,
	})
	os.Exit(0)
}

func runFakeNativeServeV2(baseDir, host, port, proxy string) {
	region := readTrimmedFile(filepath.Join(baseDir, "STOREFRONT_ID"))
	if region == "" {
		region = "cn"
	}
	token := readTrimmedFile(filepath.Join(baseDir, "MUSIC_TOKEN"))
	appleID := readTrimmedFile(filepath.Join(baseDir, "APPLE_ID"))

	ln, err := net.Listen("tcp", net.JoinHostPort(host, port))
	if err != nil {
		fmt.Fprintf(os.Stderr, "listen failed: %v\n", err)
		os.Exit(1)
	}

	var epoch atomic.Uint64
	epoch.Store(1)

	mux := http.NewServeMux()
	mux.HandleFunc("/status", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"code": 0,
			"msg":  "SUCCESS",
			"data": map[string]any{
				"regions": []string{region},
				"name":    appleID,
				"capabilities": map[string]any{
					"key":        true,
					"keyFormats": []string{"aes128cbc", "x86"},
				},
				"keyEpoch": epoch.Load(),
			},
		})
	})
	mux.HandleFunc("/token", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"code": 0,
			"msg":  "SUCCESS",
			"data": map[string]any{
				"region":          region,
				"music_token":     token,
				"next_refresh_at": 0,
			},
		})
	})
	mux.HandleFunc("/m3u8", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if r.URL.Query().Get("adamId") == "crash" {
			os.Exit(1)
		}
		if r.URL.Query().Get("adamId") == "watchdog" {
			os.Exit(124)
		}
		if r.URL.Query().Get("adamId") == "bumpepoch" {
			epoch.Add(1)
		}
		if r.URL.Query().Get("adamId") == "emitoverbudget" {
			fmt.Fprintln(os.Stderr, "[stats] rss_kb=600000 threads=16 key_ctx=1 kd_epoch=1")
		}
		_ = json.NewEncoder(w).Encode(map[string]any{
			"code": 0,
			"msg":  "SUCCESS",
			"data": map[string]any{
				"m3u8":   "#EXTM3U\n# region=" + region,
				"region": region,
				"query":  r.URL.RawQuery,
				"proxy":  proxy,
			},
		})
	})
	mux.HandleFunc("/key", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if r.URL.Query().Get("adamId") == "failkey" {
			_ = json.NewEncoder(w).Encode(map[string]any{"code": 500, "msg": "key retrieval failed"})
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{
			"code": 0,
			"msg":  "SUCCESS",
			"data": map[string]any{"region": region, "uri": r.URL.Query().Get("uri"), "query": r.URL.RawQuery},
		})
	})
	mux.HandleFunc("/lyrics", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"code": 0,
			"msg":  "SUCCESS",
			"data": map[string]any{"region": region, "ttml": "<tt/>", "query": r.URL.RawQuery},
		})
	})
	mux.HandleFunc("/webplayback", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"code": 0,
			"msg":  "SUCCESS",
			"data": map[string]any{"region": region, "query": r.URL.RawQuery},
		})
	})
	mux.HandleFunc("/license", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"code": 0,
			"msg":  "SUCCESS",
			"data": map[string]any{"license": "lic-" + region, "region": region, "query": r.URL.RawQuery},
		})
	})

	_ = http.Serve(ln, mux)
	os.Exit(0)
}

func TestNativeCLIv2ArgsUniformAcrossPlatforms(t *testing.T) {
	serve := nativeServeArgs("/opt/native-runtime", "/data/instances/abc", 12345, "")
	wantServe := []string{
		"--runtime-dir", "/opt/native-runtime",
		"--base-dir", "/data/instances/abc",
		"--host", "127.0.0.1",
		"--port", "12345",
	}
	if !reflect.DeepEqual(serve, wantServe) {
		t.Fatalf("nativeServeArgs = %v, want %v", serve, wantServe)
	}

	serveProxy := nativeServeArgs("/opt/native-runtime", "/data/instances/abc", 12345, "http://127.0.0.1:7890")
	wantServeProxy := append(append([]string(nil), wantServe...), "--proxy", "http://127.0.0.1:7890")
	if !reflect.DeepEqual(serveProxy, wantServeProxy) {
		t.Fatalf("nativeServeArgs(proxy) = %v, want %v", serveProxy, wantServeProxy)
	}

	auth := nativeAuthArgs("/opt/native-runtime", "/data/instances/abc.login", "")
	wantAuth := []string{
		"--runtime-dir", "/opt/native-runtime",
		"--base-dir", "/data/instances/abc.login",
		"--authenticate",
	}
	if !reflect.DeepEqual(auth, wantAuth) {
		t.Fatalf("nativeAuthArgs = %v, want %v", auth, wantAuth)
	}
}

func TestLocalNativeDetectionCrossPlatform(t *testing.T) {
	origGOOS, origGOARCH := localGOOS, localGOARCH
	t.Cleanup(func() {
		localGOOS, localGOARCH = origGOOS, origGOARCH
	})

	for _, tc := range []struct {
		name      string
		goos      string
		goarch    string
		serverRel string
	}{
		{"darwin-arm64", "darwin", "arm64", "native-runtime/native-lite-server"},
		{"linux-amd64", "linux", "amd64", "native-runtime/native-lite-server"},
		{"windows-amd64", "windows", "amd64", "native-runtime/native-lite-server.exe"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			localGOOS, localGOARCH = tc.goos, tc.goarch
			root := t.TempDir()
			p := filepath.Join(root, tc.serverRel)
			if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(p, []byte("stub"), 0o755); err != nil {
				t.Fatal(err)
			}
			h, _ := newTestHost(t, Options{})
			if err := h.Configure(Config{DataDir: t.TempDir(), ArtifactRoots: []string{root}, Mode: "local"}); err != nil {
				t.Fatal(err)
			}
			if !h.LocalSupported() {
				t.Fatalf("expected LocalSupported=true on %s/%s without wrapper-manager", tc.goos, tc.goarch)
			}
			if got := h.LocalBackend(); got != "native" {
				t.Fatalf("LocalBackend() = %q, want native", got)
			}
			if got := h.Mode(); got != "local" {
				t.Fatalf("Mode() = %q, want local", got)
			}
		})
	}
}

func TestLocalBackendPreferenceAndOverride(t *testing.T) {
	origGOOS, origGOARCH := localGOOS, localGOARCH
	localGOOS, localGOARCH = "darwin", "arm64"
	t.Cleanup(func() {
		localGOOS, localGOARCH = origGOOS, origGOARCH
	})

	root := t.TempDir()
	for _, rel := range []string{
		"native-runtime/native-lite-server",
		"bin/amdl-vz",
		"vz-runtime/Image",
		"vz-runtime/amdl-vz-initramfs.cpio.gz",
	} {
		p := filepath.Join(root, rel)
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte("stub"), 0o755); err != nil {
			t.Fatal(err)
		}
	}

	h, _ := newTestHost(t, Options{})
	if err := h.Configure(Config{DataDir: t.TempDir(), ArtifactRoots: []string{root}, Mode: "local"}); err != nil {
		t.Fatal(err)
	}
	if got := h.LocalBackend(); got != "native" {
		t.Fatalf("default preference = %q, want native", got)
	}
	t.Setenv("WRAPPERHOST_LOCAL_BACKEND", "vz")
	if got := h.LocalBackend(); got != "vz" {
		t.Fatalf("forced vz = %q, want vz", got)
	}
}

func TestLocalNativeDirectLoginMultiAccountSwitchAndLogout(t *testing.T) {
	root := t.TempDir()
	installFakeNativeV2(t, filepath.Join(root, "native-runtime"))

	dataDir := t.TempDir()
	h, fake := newTestHost(t, Options{ReadyTimeout: 10 * time.Second})
	if err := h.Configure(Config{DataDir: dataDir, ArtifactRoots: []string{root}, Mode: "local"}); err != nil {
		t.Fatal(err)
	}
	if _, err := h.AmhelperBase(); err != nil {
		t.Fatal(err)
	}

	// Empty store returns empty accounts and signIn error immediately without hanging.
	accts, mode, err := h.Accounts(context.Background())
	if err != nil || mode != "local" || len(accts) != 0 {
		t.Fatalf("empty Accounts() = (%v, %q, %v), want empty/local/nil", accts, mode, err)
	}
	if _, err := h.Token(context.Background(), ""); err == nil {
		t.Fatalf("expected error fetching token with no accounts")
	}

	// Failed login (exit 1), invalid input (exit 2), and timeout (exit 124).
	for _, tc := range []struct {
		pw      string
		wantMsg string
	}{
		{"badpass", "wrong password"},
		{"badinput", "invalid input format"},
		{"timeout", "authentication timed out"},
	} {
		res, err := h.Login(context.Background(), "err@example.com", tc.pw)
		if err != nil || res.SignedIn || res.NeedsCode || !strings.Contains(res.Message, tc.wantMsg) {
			t.Fatalf("Login(pw=%s) = (%+v, %v), want message containing %q", tc.pw, res, err, tc.wantMsg)
		}
	}

	// Sign in CN account with 2FA.
	res, err := h.Login(context.Background(), "cn-2fa@example.com", "secret")
	if err != nil || !res.NeedsCode {
		t.Fatalf("Login(2fa) = (%+v, %v), want NeedsCode=true", res, err)
	}
	res, err = h.SubmitCode(context.Background(), "cn-2fa@example.com", "secret", "123456")
	if err != nil || !res.SignedIn || res.Token != "tok-cn-2fa@example.com" || res.Region != "cn" {
		t.Fatalf("SubmitCode(cn) = (%+v, %v)", res, err)
	}
	cnID := res.Instance
	if cnID != InstanceID("cn-2fa@example.com") {
		t.Fatalf("cnID = %q, want %q", cnID, InstanceID("cn-2fa@example.com"))
	}
	cnURL := fake.wrapper
	if !strings.HasPrefix(cnURL, "http://127.0.0.1:") {
		t.Fatalf("amhelper wrapper = %q, want loopback URL", cnURL)
	}

	// Re-login the exact same account succeeds cleanly.
	res, err = h.Login(context.Background(), "cn-2fa@example.com", "secret")
	if err != nil || !res.NeedsCode {
		t.Fatalf("re-Login(cn) = (%+v, %v), want NeedsCode=true", res, err)
	}
	res, err = h.SubmitCode(context.Background(), "cn-2fa@example.com", "secret", "123456")
	if err != nil || !res.SignedIn {
		t.Fatalf("re-SubmitCode(cn) = (%+v, %v)", res, err)
	}

	// Add a second JP built-in account; host switches single native-lite-server to JP.
	res, err = h.Login(context.Background(), "jp@example.com", "secret")
	if err != nil || !res.SignedIn || res.Token != "tok-jp@example.com" || res.Region != "jp" {
		t.Fatalf("Login(jp) = (%+v, %v)", res, err)
	}
	jpID := res.Instance
	jpURL := fake.wrapper
	if jpURL == "" || jpURL == cnURL {
		t.Fatalf("expected new server URL after switching to jp: cn=%q jp=%q", cnURL, jpURL)
	}

	// Accounts lists BOTH CN and JP while only ONE native-lite-server is running.
	accts, _, err = h.Accounts(context.Background())
	if err != nil || len(accts) != 2 {
		t.Fatalf("Accounts() = (%+v, %v), want 2 accounts", accts, err)
	}

	// Switching back to CN stops JP's server and starts CN's server.
	tok, err := h.Token(context.Background(), cnID)
	if err != nil || tok.Token != "tok-cn-2fa@example.com" || tok.Instance != cnID {
		t.Fatalf("Token(cn) = (%+v, %v)", tok, err)
	}
	if fake.wrapper == jpURL || !strings.HasPrefix(fake.wrapper, "http://127.0.0.1:") {
		t.Fatalf("amhelper wrapper did not switch back to CN: %q", fake.wrapper)
	}

	// LogoutAccount removes CN completely and leaves JP intact.
	if err := h.LogoutAccount(context.Background(), cnID); err != nil {
		t.Fatalf("LogoutAccount(cn) = %v", err)
	}
	accts, _, err = h.Accounts(context.Background())
	if err != nil || len(accts) != 1 || accts[0].ID != jpID {
		t.Fatalf("Accounts after logout = (%+v, %v), want only jp", accts, err)
	}
	if _, err := os.Stat(filepath.Join(dataDir, "wrapper-accounts", "instances", cnID)); !os.IsNotExist(err) {
		t.Fatalf("expected CN instance dir removed, stat err = %v", err)
	}

	// Switching to remaining JP still works.
	tok, err = h.Token(context.Background(), jpID)
	if err != nil || tok.Token != "tok-jp@example.com" {
		t.Fatalf("Token(jp) after CN logout = (%+v, %v)", tok, err)
	}

	h.StopLocal()
}

func TestLocalNativeIdleShutdown(t *testing.T) {
	root := t.TempDir()
	installFakeNativeV2(t, filepath.Join(root, "native-runtime"))

	dataDir := t.TempDir()
	h, _ := newTestHost(t, Options{ReadyTimeout: 10 * time.Second, IdleTimeout: 150 * time.Millisecond})
	if err := h.Configure(Config{DataDir: dataDir, ArtifactRoots: []string{root}, Mode: "local"}); err != nil {
		t.Fatal(err)
	}

	res, err := h.Login(context.Background(), "idle@example.com", "secret")
	if err != nil || !res.SignedIn {
		t.Fatalf("Login(idle) = (%+v, %v)", res, err)
	}

	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		h.mu.Lock()
		running := h.localNative != nil
		h.mu.Unlock()
		if !running {
			return
		}
		time.Sleep(25 * time.Millisecond)
	}
	t.Fatal("local native-lite-server did not shut down when idle")
}

func TestLoopbackLoginInfoAndCustomSignInCommand(t *testing.T) {
	h, _ := newTestHost(t, Options{})
	loginURL, sid, err := h.StartLogin()
	if err != nil {
		t.Fatal(err)
	}
	infoURL := strings.Replace(loginURL, "/login?", "/login/info?", 1)
	resp, err := http.Get(infoURL)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("GET /login/info status = %d, want 200", resp.StatusCode)
	}
	var info struct {
		SessionID string `json:"sessionId"`
		CSRF      string `json:"csrf"`
		SubmitURL string `json:"submitUrl"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&info); err != nil {
		t.Fatal(err)
	}
	if info.SessionID != sid || info.CSRF == "" || !strings.HasSuffix(info.SubmitURL, "/login/submit") {
		t.Fatalf("unexpected /login/info payload: %+v", info)
	}
}
