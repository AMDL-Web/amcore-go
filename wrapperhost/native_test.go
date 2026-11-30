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
		name       string
		goos       string
		goarch     string
		managerRel string
		serverRel  string
	}{
		{"darwin-arm64", "darwin", "arm64", "bin/wrapper-manager", "native-runtime/native-lite-server"},
		{"linux-amd64", "linux", "amd64", "bin/wrapper-manager", "native-runtime/native-lite-server"},
		{"windows-amd64", "windows", "amd64", "bin/wrapper-manager.exe", "native-runtime/native-lite-server.exe"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			localGOOS, localGOARCH = tc.goos, tc.goarch
			root := t.TempDir()
			for _, rel := range []string{tc.managerRel, tc.serverRel} {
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
			if !h.LocalSupported() {
				t.Fatalf("expected LocalSupported=true on %s/%s", tc.goos, tc.goarch)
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
	// Populate both native and vz artifacts.
	for _, rel := range []string{
		"bin/wrapper-manager",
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

func TestLocalNativeStartAndShutdown(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX shell stub")
	}
	root := t.TempDir()
	binDir := filepath.Join(root, "bin")
	rtDir := filepath.Join(root, "native-runtime")
	if err := os.MkdirAll(binDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(rtDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(rtDir, "native-lite-server"), []byte("#!/bin/sh\nexit 0\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	argsLog := filepath.Join(t.TempDir(), "args.txt")
	stubScript := `#!/bin/sh
echo "$@" > ` + argsLog + `
PORT=""
while [ $# -gt 0 ]; do
  if [ "$1" = "-port" ]; then PORT="$2"; shift 2; continue; fi
  shift
done
exec python3 - "$PORT" "$API_KEY" <<'PY'
import http.server, json, sys, threading
port = int(sys.argv[1])
key = sys.argv[2]
class H(http.server.BaseHTTPRequestHandler):
    def log_message(self, *args): pass
    def do_GET(self):
        if self.headers.get("Authorization") != "Bearer " + key:
            self.send_response(401); self.end_headers(); return
        body = json.dumps({"code":0,"data":{"ready":True,"regions":["us"],"instances":[{"id":"11111111-1111-1111-1111-111111111111","name":"a@b.c","region":"us","ready":True}]}}).encode()
        self.send_response(200); self.send_header("Content-Type","application/json"); self.end_headers(); self.wfile.write(body)
    def do_POST(self):
        if self.path == "/shutdown":
            self.send_response(200); self.end_headers(); self.wfile.write(b'{"code":0}')
            threading.Thread(target=self.server.shutdown, daemon=True).start()
            return
        self.send_response(404); self.end_headers()
http.server.HTTPServer(("127.0.0.1", port), H).serve_forever()
PY
`
	if err := os.WriteFile(filepath.Join(binDir, "wrapper-manager"), []byte(stubScript), 0o755); err != nil {
		t.Fatal(err)
	}

	dataDir := t.TempDir()
	h, fake := newTestHost(t, Options{ReadyTimeout: 10 * time.Second})
	if err := h.Configure(Config{DataDir: dataDir, ArtifactRoots: []string{root}, Mode: "local"}); err != nil {
		t.Fatal(err)
	}

	ep, err := h.Endpoint(context.Background())
	if err != nil {
		t.Fatalf("Endpoint failed: %v", err)
	}
	if ep.Mode != "local" || !strings.HasPrefix(ep.URL, "http://127.0.0.1:") || ep.Key == "" {
		t.Fatalf("unexpected endpoint: %+v", ep)
	}
	if fake.wrapper != "" && fake.wrapper != ep.URL {
		t.Fatalf("amhelper wrapper mismatch: %q vs %q", fake.wrapper, ep.URL)
	}

	rawArgs, err := os.ReadFile(argsLog)
	if err != nil {
		t.Fatal(err)
	}
	gotArgs := string(rawArgs)
	for _, want := range []string{"-launcher native", "-native-runtime " + rtDir, "-data-dir " + filepath.Join(dataDir, "wrapper-accounts")} {
		if !strings.Contains(gotArgs, want) {
			t.Fatalf("wrapper-manager args %q missing %q", gotArgs, want)
		}
	}

	req, _ := http.NewRequest(http.MethodGet, ep.URL+"/status", nil)
	req.Header.Set("Authorization", "Bearer "+ep.Key)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	var env struct {
		Code int `json:"code"`
	}
	_ = json.NewDecoder(resp.Body).Decode(&env)
	resp.Body.Close()
	if env.Code != 0 {
		t.Fatalf("status code = %d, want 0", env.Code)
	}

	h.StopLocal()
}
