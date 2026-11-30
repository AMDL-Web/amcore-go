package wrapperhost

import (
	"context"
	"encoding/json"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"
)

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

func writeFakeNativeServer(t *testing.T, rtDir, activeFile string) {
	t.Helper()
	if err := os.MkdirAll(rtDir, 0o755); err != nil {
		t.Fatal(err)
	}
	script := `#!/usr/bin/env python3
import http.server, json, os, signal, sys, time

args = sys.argv[1:]
def argval(flag, default=""):
    if flag in args:
        i = args.index(flag)
        if i + 1 < len(args):
            return args[i+1]
    return default

base_dir = argval("--base-dir")
if "--authenticate" in args or "--login" in args:
    if "--authenticate" in args:
        line = sys.stdin.readline().strip()
        creds = json.loads(line)
        user, pw = creds["username"], creds["password"]
        code_file = argval("--code-from-file", os.path.join(base_dir, "2fa.txt"))
        if pw == "badpass":
            print(json.dumps({"event": "error", "message": "wrong password"}), flush=True)
            sys.exit(1)
        if "2fa" in user:
            print(json.dumps({"event": "twoFactorRequired", "challenge": 1}), flush=True)
            deadline = time.time() + 10
            while time.time() < deadline and not os.path.exists(code_file):
                time.sleep(0.05)
            if not os.path.exists(code_file) or open(code_file).read().strip() != "123456":
                print(json.dumps({"event": "error", "message": "bad 2fa code"}), flush=True)
                sys.exit(1)
    else:
        cred = argval("--login")
        user, pw = cred.split(":", 1)
        code_file = os.path.join(base_dir, "2fa.txt")
        if pw == "badpass":
            print("[ERROR] wrong password", flush=True)
            sys.exit(1)
        if "2fa" in user:
            print("Enter your 2FA code:", flush=True)
            deadline = time.time() + 10
            while time.time() < deadline and not os.path.exists(code_file):
                time.sleep(0.05)
            if not os.path.exists(code_file) or open(code_file).read().strip() != "123456":
                print("[ERROR] bad 2fa code", flush=True)
                sys.exit(1)
    region = "jp" if "jp" in user else "cn"
    with open(os.path.join(base_dir, "STOREFRONT_ID"), "w") as f:
        f.write(region + "\n")
    with open(os.path.join(base_dir, "MUSIC_TOKEN"), "w") as f:
        f.write("tok-" + user + "\n")
    sys.exit(0)

port = int(argval("--port"))
region = open(os.path.join(base_dir, "STOREFRONT_ID")).read().strip()
token = open(os.path.join(base_dir, "MUSIC_TOKEN")).read().strip()
active_file = ` + jsonQuote(activeFile) + `
pid = os.getpid()
marker = f"{pid}:{os.path.basename(base_dir)}"
with open(active_file, "a") as f:
    f.write("START " + marker + "\n")

def cleanup(*_):
    with open(active_file, "a") as f:
        f.write("STOP " + marker + "\n")
    sys.exit(0)
signal.signal(signal.SIGTERM, cleanup)

class H(http.server.BaseHTTPRequestHandler):
    def log_message(self, *a): pass
    def do_GET(self):
        if self.path.startswith("/status"):
            body = json.dumps({"code": 0, "data": {"regions": [region], "capabilities": {"key": True, "decryptSample": True}, "keyEpoch": 1}}).encode()
            self.send_response(200); self.send_header("Content-Type", "application/json"); self.end_headers(); self.wfile.write(body)
        elif self.path.startswith("/token"):
            body = json.dumps({"code": 0, "data": {"region": region, "music_token": token, "next_refresh_at": 0}}).encode()
            self.send_response(200); self.send_header("Content-Type", "application/json"); self.end_headers(); self.wfile.write(body)
        else:
            self.send_response(404); self.end_headers()

http.server.HTTPServer(("127.0.0.1", port), H).serve_forever()
`
	if err := os.WriteFile(filepath.Join(rtDir, "native-lite-server"), []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
}

func jsonQuote(s string) string {
	b, _ := json.Marshal(s)
	return string(b)
}

func TestLocalNativeDirectLoginMultiAccountSwitchAndLogout(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("python3 POSIX stub")
	}
	root := t.TempDir()
	activeFile := filepath.Join(t.TempDir(), "active.log")
	writeFakeNativeServer(t, filepath.Join(root, "native-runtime"), activeFile)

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
	if cnID == "" {
		t.Fatalf("expected canonical instance ID for cn account")
	}
	cnURL := fake.wrapper
	if !strings.HasPrefix(cnURL, "http://127.0.0.1:") {
		t.Fatalf("amhelper wrapper = %q, want loopback URL", cnURL)
	}

	// Re-login the exact same account succeeds cleanly (never fails with "already login").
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
