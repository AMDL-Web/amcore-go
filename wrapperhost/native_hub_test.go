package wrapperhost

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func hubJSON(t *testing.T, method, url, apiKey string, body any) (int, map[string]any) {
	t.Helper()
	var rd io.Reader
	if body != nil {
		raw, err := json.Marshal(body)
		if err != nil {
			t.Fatal(err)
		}
		rd = bytes.NewReader(raw)
	}
	req, err := http.NewRequest(method, url, rd)
	if err != nil {
		t.Fatal(err)
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	if apiKey != "" {
		req.Header.Set("Authorization", "Bearer "+apiKey)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatal(err)
	}
	var out map[string]any
	if err := json.Unmarshal(raw, &out); err != nil {
		t.Fatalf("%s %s HTTP %d invalid JSON %q: %v", method, url, resp.StatusCode, string(raw), err)
	}
	return resp.StatusCode, out
}

func jsonCode(t *testing.T, m map[string]any) int {
	t.Helper()
	v, ok := m["code"].(float64)
	if !ok {
		t.Fatalf("missing numeric code in %v", m)
	}
	return int(v)
}

func TestInstanceIDCompatibility(t *testing.T) {
	// Matches wrapper-manager / AMDL canonical UUIDv5 over nil namespace.
	got := InstanceID("user@example.com")
	if !canonicalUUID.MatchString(got) {
		t.Fatalf("InstanceID = %q, not canonical UUID", got)
	}
	if got != "4c37d34f-d96f-5502-ade5-e0106ac38f54" {
		t.Fatalf("InstanceID(user@example.com) = %q, want 4c37d34f-d96f-5502-ade5-e0106ac38f54", got)
	}
	if got != InstanceID("user@example.com") {
		t.Fatal("InstanceID is not deterministic")
	}
}

func TestNativeHubAuth2FAErrorsAndPersistence(t *testing.T) {
	rtDir := filepath.Join(t.TempDir(), "native-runtime")
	installFakeNativeV2(t, rtDir)
	dataDir := t.TempDir()

	var logBuf bytes.Buffer
	var logMu sync.Mutex
	safeLog := &lockedWriter{mu: &logMu, w: &logBuf}

	hub, err := StartNativeHub(NativeHubConfig{
		RuntimeDir:   rtDir,
		DataDir:      dataDir,
		Log:          safeLog,
		ReadyTimeout: 10 * time.Second,
		LoginTimeout: 10 * time.Second,
	})
	if err != nil {
		t.Fatalf("StartNativeHub: %v", err)
	}
	defer hub.Close()

	// Empty hub reports ready=true, clientCount=0.
	status, st := hubJSON(t, http.MethodGet, hub.URL()+"/status", "", nil)
	if status != http.StatusOK || jsonCode(t, st) != 0 {
		t.Fatalf("GET /status = %d %v", status, st)
	}
	data := st["data"].(map[string]any)
	if data["ready"] != true || int(data["clientCount"].(float64)) != 0 {
		t.Fatalf("empty /status data = %v", data)
	}

	// Failure exit codes: 1 (auth fail), 2 (invalid input), 124 (timeout).
	for _, tc := range []struct {
		pw       string
		wantCode int
		wantSub  string
	}{
		{"badpass", http.StatusUnauthorized, "login failed: wrong password"},
		{"badinput", http.StatusBadRequest, "invalid input format"},
		{"timeout", http.StatusGatewayTimeout, "login timeout"},
	} {
		_, rep := hubJSON(t, http.MethodPost, hub.URL()+"/accounts/login", "", map[string]string{
			"username": "fail@example.com",
			"password": tc.pw,
		})
		if got := jsonCode(t, rep); got != tc.wantCode {
			t.Fatalf("login(%s) code = %d, want %d (rep=%v)", tc.pw, got, tc.wantCode, rep)
		}
		if msg, _ := rep["msg"].(string); !strings.Contains(msg, tc.wantSub) {
			t.Fatalf("login(%s) msg = %q, want substring %q", tc.pw, msg, tc.wantSub)
		}
		if tc.pw == "timeout" {
			if data, _ := rep["data"].(map[string]any); data == nil || data["reason"] != "authentication timed out" {
				t.Fatalf("login(timeout) data = %v, want reason=authentication timed out", rep["data"])
			}
		}
	}

	// Verify stderr secrets were redacted in hub diagnostic log.
	logMu.Lock()
	logged := logBuf.String()
	logMu.Unlock()
	if strings.Contains(logged, "should_redact") {
		t.Fatalf("expected secret in stderr log to be redacted, got: %s", logged)
	}

	// 2FA login via POST /accounts/login + POST /accounts/2fa (no password resent).
	_, step1 := hubJSON(t, http.MethodPost, hub.URL()+"/accounts/login", "", map[string]string{
		"username": "alice-2fa@example.com",
		"password": "secret",
	})
	if jsonCode(t, step1) != 2 {
		t.Fatalf("step1 = %v, want code=2", step1)
	}
	step1Data := step1["data"].(map[string]any)
	aliceID := step1Data["loginId"].(string)
	if aliceID != InstanceID("alice-2fa@example.com") {
		t.Fatalf("loginId = %q, want %q", aliceID, InstanceID("alice-2fa@example.com"))
	}
	if step1Data["challenge"] != "1" || int(step1Data["timeoutSeconds"].(float64)) != 180 {
		t.Fatalf("unexpected 2fa metadata: %v", step1Data)
	}

	// Badly formatted 2FA code is rejected with 400 and leaves pending login intact.
	_, badFmt := hubJSON(t, http.MethodPost, hub.URL()+"/accounts/2fa", "", map[string]string{
		"loginId": aliceID,
		"code":    "12ab",
	})
	if jsonCode(t, badFmt) != http.StatusBadRequest {
		t.Fatalf("bad 2fa format = %v, want 400", badFmt)
	}

	// Valid 2FA code completes sign-in.
	_, step2 := hubJSON(t, http.MethodPost, hub.URL()+"/accounts/2fa", "", map[string]string{
		"loginId": aliceID,
		"code":    "123456",
	})
	if jsonCode(t, step2) != 0 {
		t.Fatalf("POST /accounts/2fa = %v, want code=0", step2)
	}

	// Verify 2FA timeout (exit code 124) cleanly rejects and clears pending session.
	_, t1 := hubJSON(t, http.MethodPost, hub.URL()+"/login", "", map[string]string{
		"username": "bob-2fa-timeout@example.com",
		"password": "secret",
	})
	if jsonCode(t, t1) != 2 {
		t.Fatalf("2fa-timeout step1 = %v, want code=2", t1)
	}
	time.Sleep(450 * time.Millisecond)
	_, t2 := hubJSON(t, http.MethodPost, hub.URL()+"/accounts/2fa", "", map[string]string{
		"username": "bob-2fa-timeout@example.com",
		"code":     "123456",
	})
	if jsonCode(t, t2) != http.StatusNotFound {
		t.Fatalf("expected timed-out 2fa login to be cleared (404), got %v", t2)
	}

	// Verify instances.json matches AMDL's persisted format.
	entries, err := readNativeRegistry(filepath.Join(dataDir, "instances.json"))
	if err != nil {
		t.Fatalf("readNativeRegistry: %v", err)
	}
	if len(entries) != 1 || entries[0].ID != aliceID || entries[0].Name != "alice-2fa@example.com" || entries[0].Region != "cn" {
		t.Fatalf("instances.json = %+v", entries)
	}

	// Verify GET /accounts lists Alice.
	_, acctsRep := hubJSON(t, http.MethodGet, hub.URL()+"/accounts", "", nil)
	if jsonCode(t, acctsRep) != 0 {
		t.Fatalf("GET /accounts = %v", acctsRep)
	}
	acctList := acctsRep["data"].(map[string]any)["accounts"].([]any)
	if len(acctList) != 1 {
		t.Fatalf("GET /accounts count = %d, want 1", len(acctList))
	}

	// Graceful shutdown & restart restore from instances.json.
	if err := hub.Close(); err != nil {
		t.Fatalf("hub.Close: %v", err)
	}
	if !hub.Exited() {
		t.Fatal("expected hub.Exited() == true after Close()")
	}

	hub2, err := StartNativeHub(NativeHubConfig{
		RuntimeDir:   rtDir,
		DataDir:      dataDir,
		ReadyTimeout: 10 * time.Second,
	})
	if err != nil {
		t.Fatalf("StartNativeHub restore: %v", err)
	}
	defer hub2.Close()

	waitHubReady(t, hub2.URL(), "", 1)

	_, tokRep := hubJSON(t, http.MethodGet, hub2.URL()+"/token?account=alice-2fa@example.com", "", nil)
	if jsonCode(t, tokRep) != 0 {
		t.Fatalf("restored /token = %v", tokRep)
	}
	tokData := tokRep["data"].(map[string]any)
	if tokData["music_token"] != "tok-alice-2fa@example.com" || tokData["instance"] != aliceID || tokData["account"] != "alice-2fa@example.com" {
		t.Fatalf("restored /token data = %v", tokData)
	}
}

func TestNativeHubMultiAccountRoutingAPIKeyAndLogout(t *testing.T) {
	rtDir := filepath.Join(t.TempDir(), "native-runtime")
	installFakeNativeV2(t, rtDir)
	dataDir := t.TempDir()

	// Mock Apple catalog: track 9999 exists only in jp, track 8888 exists only in cn.
	catClient := &http.Client{
		Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
			switch {
			case r.URL.Host == "music.apple.com" && r.URL.Path == "":
				return &http.Response{
					StatusCode: http.StatusOK,
					Body:       io.NopCloser(strings.NewReader(`<script src="/assets/index~test.js"></script>`)),
					Header:     make(http.Header),
				}, nil
			case r.URL.Host == "music.apple.com" && r.URL.Path == "/assets/index~test.js":
				return &http.Response{
					StatusCode: http.StatusOK,
					Body:       io.NopCloser(strings.NewReader(`const t="eyJhbGciOiJFUzI1NiJ9.eyJzdWIiOiJ0ZXN0In0.sig";`)),
					Header:     make(http.Header),
				}, nil
			case r.URL.Path == "/v1/catalog/jp/songs/9999", r.URL.Path == "/v1/catalog/cn/songs/8888":
				return &http.Response{
					StatusCode: http.StatusOK,
					Body:       io.NopCloser(strings.NewReader(`{"data":[{"id":"ok"}]}`)),
					Header:     make(http.Header),
				}, nil
			default:
				return &http.Response{
					StatusCode: http.StatusNotFound,
					Body:       io.NopCloser(strings.NewReader(`{}`)),
					Header:     make(http.Header),
				}, nil
			}
		}),
	}

	const apiKey = "super-secret-hub-key"
	hub, err := StartNativeHub(NativeHubConfig{
		RuntimeDir:    rtDir,
		DataDir:       dataDir,
		APIKey:        apiKey,
		MaxAccounts:   2,
		CatalogClient: catClient,
		ReadyTimeout:  10 * time.Second,
	})
	if err != nil {
		t.Fatalf("StartNativeHub: %v", err)
	}
	defer hub.Close()

	// Auth middleware: missing/wrong key -> 401; Bearer and X-API-Key -> 200.
	code, _ := hubJSON(t, http.MethodGet, hub.URL()+"/status", "", nil)
	if code != http.StatusUnauthorized {
		t.Fatalf("no key status = %d, want 401", code)
	}
	code, _ = hubJSON(t, http.MethodGet, hub.URL()+"/status", "wrong-key", nil)
	if code != http.StatusUnauthorized {
		t.Fatalf("wrong key status = %d, want 401", code)
	}
	req, _ := http.NewRequest(http.MethodGet, hub.URL()+"/status", nil)
	req.Header.Set("X-API-Key", apiKey)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("X-API-Key status = %d, want 200", resp.StatusCode)
	}

	// Sign in CN and JP accounts (fills MaxAccounts=2).
	_, repCN := hubJSON(t, http.MethodPost, hub.URL()+"/login", apiKey, map[string]string{
		"username": "cn-user@example.com",
		"password": "pw",
	})
	if jsonCode(t, repCN) != 0 {
		t.Fatalf("login cn = %v", repCN)
	}
	cnID := repCN["data"].(map[string]any)["loginId"].(string)

	_, repJP := hubJSON(t, http.MethodPost, hub.URL()+"/login", apiKey, map[string]string{
		"username": "jp-user@example.com",
		"password": "pw",
	})
	if jsonCode(t, repJP) != 0 {
		t.Fatalf("login jp = %v", repJP)
	}
	jpID := repJP["data"].(map[string]any)["loginId"].(string)

	// Third distinct account hits MaxAccounts=2.
	_, repThird := hubJSON(t, http.MethodPost, hub.URL()+"/login", apiKey, map[string]string{
		"username": "us-user@example.com",
		"password": "pw",
	})
	if jsonCode(t, repThird) != http.StatusConflict || !strings.HasPrefix(repThird["msg"].(string), "account limit reached") {
		t.Fatalf("third account = %v, want 409 account limit reached", repThird)
	}

	// Re-authenticating an existing account at MaxAccounts succeeds.
	_, repReauth := hubJSON(t, http.MethodPost, hub.URL()+"/login", apiKey, map[string]string{
		"username": "cn-user@example.com",
		"password": "pw",
	})
	if jsonCode(t, repReauth) != 0 {
		t.Fatalf("re-auth existing account at MaxAccounts = %v, want code=0", repReauth)
	}

	// Explicit account routing strips hub route params before forwarding to child.
	_, m3u8ByAcct := hubJSON(t, http.MethodGet, hub.URL()+"/m3u8?adamId=12345&account=jp-user@example.com", apiKey, nil)
	if jsonCode(t, m3u8ByAcct) != 0 {
		t.Fatalf("/m3u8?account=jp = %v", m3u8ByAcct)
	}
	m3u8Data := m3u8ByAcct["data"].(map[string]any)
	if m3u8Data["region"] != "jp" || strings.Contains(m3u8Data["query"].(string), "account=") {
		t.Fatalf("/m3u8?account=jp data = %v", m3u8Data)
	}

	// Explicit region routing on /key, /lyrics, /webplayback, /license.
	_, keyCN := hubJSON(t, http.MethodGet, hub.URL()+"/key?adamId=12345&uri=skd://test&region=cn", apiKey, nil)
	if jsonCode(t, keyCN) != 0 || keyCN["data"].(map[string]any)["region"] != "cn" {
		t.Fatalf("/key?region=cn = %v", keyCN)
	}
	_, lyrJP := hubJSON(t, http.MethodGet, hub.URL()+"/lyrics?adamId=12345&region=jp", apiKey, nil)
	if jsonCode(t, lyrJP) != 0 || lyrJP["data"].(map[string]any)["region"] != "jp" {
		t.Fatalf("/lyrics?region=jp = %v", lyrJP)
	}
	_, wpCN := hubJSON(t, http.MethodGet, hub.URL()+"/webplayback?adamId=12345&region=cn", apiKey, nil)
	if jsonCode(t, wpCN) != 0 || wpCN["data"].(map[string]any)["region"] != "cn" {
		t.Fatalf("/webplayback?region=cn = %v", wpCN)
	}
	_, licJP := hubJSON(t, http.MethodPost, hub.URL()+"/license?region=jp", apiKey, map[string]string{
		"adamId":    "12345",
		"challenge": "abc",
		"uri":       "skd://test",
	})
	if jsonCode(t, licJP) != 0 || licJP["data"].(map[string]any)["region"] != "jp" {
		t.Fatalf("/license?region=jp = %v", licJP)
	}

	// Default multi-storefront routing uses CatalogClient to pick the serving region.
	_, m3u8AutoJP := hubJSON(t, http.MethodGet, hub.URL()+"/m3u8?adamId=9999", apiKey, nil)
	if jsonCode(t, m3u8AutoJP) != 0 || m3u8AutoJP["data"].(map[string]any)["region"] != "jp" {
		t.Fatalf("catalog-routed /m3u8?adamId=9999 = %v, want jp", m3u8AutoJP)
	}
	_, m3u8AutoCN := hubJSON(t, http.MethodGet, hub.URL()+"/m3u8?adamId=8888", apiKey, nil)
	if jsonCode(t, m3u8AutoCN) != 0 || m3u8AutoCN["data"].(map[string]any)["region"] != "cn" {
		t.Fatalf("catalog-routed /m3u8?adamId=8888 = %v, want cn", m3u8AutoCN)
	}

	// /key prefetch guard rejects non-zero adamId.
	_, badPrefetch := hubJSON(t, http.MethodGet, hub.URL()+"/key?adamId=123&uri="+hubPrefetchKeyURI, apiKey, nil)
	if jsonCode(t, badPrefetch) != http.StatusBadRequest {
		t.Fatalf("prefetch guard = %v, want 400", badPrefetch)
	}

	// POST /check verifies child health.
	_, chk := hubJSON(t, http.MethodPost, hub.URL()+"/check", apiKey, map[string]string{"id": cnID})
	if jsonCode(t, chk) != 0 {
		t.Fatalf("POST /check = %v", chk)
	}

	// DELETE /accounts/{id} removes CN and leaves JP running.
	_, delCN := hubJSON(t, http.MethodDelete, hub.URL()+"/accounts/"+cnID, apiKey, nil)
	if jsonCode(t, delCN) != 0 {
		t.Fatalf("DELETE /accounts/%s = %v", cnID, delCN)
	}
	if _, err := os.Stat(filepath.Join(dataDir, "instances", cnID)); !os.IsNotExist(err) {
		t.Fatalf("expected CN directory removed, err=%v", err)
	}

	// POST /logout removes JP.
	_, outJP := hubJSON(t, http.MethodPost, hub.URL()+"/logout", apiKey, map[string]string{"id": jpID})
	if jsonCode(t, outJP) != 0 {
		t.Fatalf("POST /logout jp = %v", outJP)
	}
	_, stFinal := hubJSON(t, http.MethodGet, hub.URL()+"/status", apiKey, nil)
	if int(stFinal["data"].(map[string]any)["clientCount"].(float64)) != 0 {
		t.Fatalf("expected 0 accounts after logouts, got %v", stFinal)
	}
}

func TestNativeHubCrashRecoveryAndEpochChange(t *testing.T) {
	rtDir := filepath.Join(t.TempDir(), "native-runtime")
	installFakeNativeV2(t, rtDir)
	dataDir := t.TempDir()

	var epochEvents atomic.Int32
	hub, err := StartNativeHub(NativeHubConfig{
		RuntimeDir:         rtDir,
		DataDir:            dataDir,
		ReadyTimeout:       10 * time.Second,
		HealthPollInterval: 100 * time.Millisecond,
		RestartMin:         100 * time.Millisecond,
		RestartMax:         500 * time.Millisecond,
		OnEpochChange: func() {
			epochEvents.Add(1)
		},
	})
	if err != nil {
		t.Fatalf("StartNativeHub: %v", err)
	}
	defer hub.Close()

	_, rep := hubJSON(t, http.MethodPost, hub.URL()+"/login", "", map[string]string{
		"username": "recover@example.com",
		"password": "pw",
	})
	if jsonCode(t, rep) != 0 {
		t.Fatalf("login = %v", rep)
	}

	initialEpoch := statusFirstEpoch(t, hub.URL())
	initialHubEpoch := statusHubEpoch(t, hub.URL())
	if initialEpoch != 1 || initialHubEpoch != 1 {
		t.Fatalf("initial epochs = (inst:%d, hub:%d), want (1, 1)", initialEpoch, initialHubEpoch)
	}

	// Trigger child crash (exit code 1) and verify hub automatically restarts it and bumps keyEpoch.
	_, _ = hubJSON(t, http.MethodGet, hub.URL()+"/m3u8?adamId=crash", "", nil)

	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if ep := statusFirstEpoch(t, hub.URL()); ep > initialEpoch && statusHubEpoch(t, hub.URL()) > initialHubEpoch && epochEvents.Load() > 0 {
			// Verify requests succeed again after recovery.
			_, okRep := hubJSON(t, http.MethodGet, hub.URL()+"/m3u8?adamId=100", "", nil)
			if jsonCode(t, okRep) == 0 {
				return
			}
		}
		time.Sleep(50 * time.Millisecond)
	}
	t.Fatalf("child did not recover with incremented epoch (inst=%d, hub=%d, events=%d)", statusFirstEpoch(t, hub.URL()), statusHubEpoch(t, hub.URL()), epochEvents.Load())
}

func TestNativeHubOrphanDiscoveryProxyAndWatchdogRecovery(t *testing.T) {
	rtDir := filepath.Join(t.TempDir(), "native-runtime")
	installFakeNativeV2(t, rtDir)
	dataDir := t.TempDir()

	// Seed an account directory on disk without instances.json.
	id := InstanceID("orphan@example.com")
	acctDir := filepath.Join(dataDir, "instances", id)
	if err := os.MkdirAll(acctDir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(acctDir, "MUSIC_TOKEN"), []byte("tok-orphan\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(acctDir, "STOREFRONT_ID"), []byte("cn\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(acctDir, "APPLE_ID"), []byte("orphan@example.com\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	const testProxy = "http://127.0.0.1:18080"
	hub, err := StartNativeHub(NativeHubConfig{
		RuntimeDir:   rtDir,
		DataDir:      dataDir,
		Proxy:        testProxy,
		ReadyTimeout: 10 * time.Second,
	})
	if err != nil {
		t.Fatalf("StartNativeHub: %v", err)
	}
	defer hub.Close()

	waitHubReady(t, hub.URL(), "", 1)

	_, m3u8Rep := hubJSON(t, http.MethodGet, hub.URL()+"/m3u8?adamId=42", "", nil)
	if jsonCode(t, m3u8Rep) != 0 || m3u8Rep["data"].(map[string]any)["proxy"] != testProxy {
		t.Fatalf("expected --proxy %q forwarded to child, got %v", testProxy, m3u8Rep)
	}

	ep1 := statusFirstEpoch(t, hub.URL())
	// Trigger exit code 124 (watchdog timeout) and verify fast recovery.
	_, _ = hubJSON(t, http.MethodGet, hub.URL()+"/m3u8?adamId=watchdog", "", nil)
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if ep2 := statusFirstEpoch(t, hub.URL()); ep2 > ep1 {
			return
		}
		time.Sleep(50 * time.Millisecond)
	}
	t.Fatalf("watchdog exit 124 did not recover (ep1=%d, current=%d)", ep1, statusFirstEpoch(t, hub.URL()))
}

func TestNativeHubRelativePathsAndNonLoopbackGuard(t *testing.T) {
	base := t.TempDir()
	rtAbs := filepath.Join(base, "rt")
	installFakeNativeV2(t, rtAbs)

	// Refuses non-loopback bind without APIKey.
	if _, err := StartNativeHub(NativeHubConfig{
		RuntimeDir: rtAbs,
		DataDir:    filepath.Join(base, "data-bad"),
		Host:       "0.0.0.0",
	}); err == nil {
		t.Fatal("expected StartNativeHub to reject non-loopback host without APIKey")
	}

	// Works with relative RuntimeDir and DataDir.
	origWD, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Chdir(base); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chdir(origWD) })

	hub, err := StartNativeHub(NativeHubConfig{
		RuntimeDir:   "rt",
		DataDir:      "rel-data",
		ReadyTimeout: 10 * time.Second,
	})
	if err != nil {
		t.Fatalf("StartNativeHub with relative paths: %v", err)
	}
	defer hub.Close()

	_, rep := hubJSON(t, http.MethodPost, hub.URL()+"/login", "", map[string]string{
		"username": "rel@example.com",
		"password": "pw",
	})
	if jsonCode(t, rep) != 0 {
		t.Fatalf("login with relative paths = %v", rep)
	}
	_, tok := hubJSON(t, http.MethodGet, hub.URL()+"/token", "", nil)
	if jsonCode(t, tok) != 0 {
		t.Fatalf("/token with relative paths = %v", tok)
	}
}

func TestSwapAccountDirRollbackOnFailure(t *testing.T) {
	base := t.TempDir()
	finalDir := filepath.Join(base, "acct")
	if err := os.MkdirAll(finalDir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(finalDir, "MUSIC_TOKEN"), []byte("old-token\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	// Missing stagingDir forces rename failure; old session must survive intact.
	if err := swapAccountDir(filepath.Join(base, "missing-staging"), finalDir); err == nil {
		t.Fatal("expected swapAccountDir to fail for missing staging dir")
	}
	if got := readTrimmedFile(filepath.Join(finalDir, "MUSIC_TOKEN")); got != "old-token" {
		t.Fatalf("old session lost after failed swap: MUSIC_TOKEN=%q", got)
	}

	// Valid stagingDir atomically replaces finalDir and cleans up backup.
	stagingDir := filepath.Join(base, "acct.login")
	if err := os.MkdirAll(stagingDir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(stagingDir, "MUSIC_TOKEN"), []byte("new-token\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := swapAccountDir(stagingDir, finalDir); err != nil {
		t.Fatalf("swapAccountDir valid: %v", err)
	}
	if got := readTrimmedFile(filepath.Join(finalDir, "MUSIC_TOKEN")); got != "new-token" {
		t.Fatalf("MUSIC_TOKEN = %q, want new-token", got)
	}
	if _, err := os.Stat(finalDir + ".bak"); !os.IsNotExist(err) {
		t.Fatalf("expected backup dir removed, err=%v", err)
	}
}

func TestHubReplyCodeStrictValidation(t *testing.T) {
	if _, ok := hubReplyCode([]byte("404 page not found")); ok {
		t.Fatal("expected plain text to fail hubReplyCode")
	}
	if _, ok := hubReplyCode([]byte(`{"msg":"no code field"}`)); ok {
		t.Fatal("expected JSON without code field to fail hubReplyCode")
	}
	if code, ok := hubReplyCode([]byte(`{"code":0,"msg":"SUCCESS"}`)); !ok || code != 0 {
		t.Fatalf("hubReplyCode(ok) = (%d, %v), want (0, true)", code, ok)
	}
	if code, ok := hubReplyCode([]byte(`{"code":500,"msg":"err"}`)); !ok || code != 500 {
		t.Fatalf("hubReplyCode(500) = (%d, %v), want (500, true)", code, ok)
	}
}

func TestNativeHubPropagatesKeyFormatsAndForwardsFormatParam(t *testing.T) {
	rtDir := filepath.Join(t.TempDir(), "native-runtime")
	installFakeNativeV2(t, rtDir)
	dataDir := t.TempDir()

	seedAccount := func(email, region string) {
		id := InstanceID(email)
		acctDir := filepath.Join(dataDir, "instances", id)
		if err := os.MkdirAll(acctDir, 0o700); err != nil {
			t.Fatal(err)
		}
		_ = os.WriteFile(filepath.Join(acctDir, "APPLE_ID"), []byte(email+"\n"), 0o600)
		_ = os.WriteFile(filepath.Join(acctDir, "STOREFRONT_ID"), []byte(region+"\n"), 0o600)
		_ = os.WriteFile(filepath.Join(acctDir, "MUSIC_TOKEN"), []byte("tok-"+region+"\n"), 0o600)
		if err := upsertRegistryEntry(filepath.Join(dataDir, "accounts.json"), id, email, region); err != nil {
			t.Fatal(err)
		}
	}
	seedAccount("compact@example.com", "jp")

	hub, err := StartNativeHub(NativeHubConfig{
		RuntimeDir:   rtDir,
		DataDir:      dataDir,
		ReadyTimeout: 10 * time.Second,
	})
	if err != nil {
		t.Fatalf("StartNativeHub: %v", err)
	}
	defer hub.Close()
	waitHubReady(t, hub.URL(), "", 1)

	_, st := hubJSON(t, http.MethodGet, hub.URL()+"/status", "", nil)
	data := st["data"].(map[string]any)
	caps, ok := data["capabilities"].(map[string]any)
	if !ok || caps["key"] != true {
		t.Fatalf("top-level capabilities = %v, want key=true", data["capabilities"])
	}
	fmts, _ := caps["keyFormats"].([]any)
	if len(fmts) < 1 || fmts[0] != "aes128cbc" {
		t.Fatalf("top-level capabilities.keyFormats = %v, want [aes128cbc ...]", fmts)
	}

	_, keyRep := hubJSON(t, http.MethodGet, hub.URL()+"/key?adamId=123&uri=skd://k1&format=aes128cbc", "", nil)
	if jsonCode(t, keyRep) != 0 {
		t.Fatalf("GET /key = %v", keyRep)
	}
	keyData := keyRep["data"].(map[string]any)
	if q, _ := keyData["query"].(string); !strings.Contains(q, "format=aes128cbc") {
		t.Fatalf("forwarded /key query = %q, want format=aes128cbc", q)
	}
}

func TestNativeMaxRSSKBDefaultsAndOverrides(t *testing.T) {
	t.Setenv("WRAPPERHOST_MAX_RSS_MB", "")
	t.Setenv("NATIVE_MAX_RSS_MB", "")

	if got := nativeMaxRSSKB("linux", 0); got != 512*1024 {
		t.Fatalf("nativeMaxRSSKB(linux, 0) = %d, want %d", got, 512*1024)
	}
	if got := nativeMaxRSSKB("windows", 0); got != 1536*1024 {
		t.Fatalf("nativeMaxRSSKB(windows, 0) = %d, want %d", got, 1536*1024)
	}
	if got := nativeMaxRSSKB("darwin", 0); got != 0 {
		t.Fatalf("nativeMaxRSSKB(darwin, 0) = %d, want 0", got)
	}
	if got := nativeMaxRSSKB("linux", 256<<20); got != 256*1024 {
		t.Fatalf("nativeMaxRSSKB(linux, 256MiB) = %d, want %d", got, 256*1024)
	}

	t.Setenv("WRAPPERHOST_MAX_RSS_MB", "0")
	if got := nativeMaxRSSKB("linux", 0); got != 0 {
		t.Fatalf("nativeMaxRSSKB(linux, env=0) = %d, want 0", got)
	}

	t.Setenv("WRAPPERHOST_MAX_RSS_MB", "768")
	if got := nativeMaxRSSKB("linux", 0); got != 768*1024 {
		t.Fatalf("nativeMaxRSSKB(linux, env=768) = %d, want %d", got, 768*1024)
	}
}

func TestNativeHubBudgetRecycleOnStatsLine(t *testing.T) {
	rtDir := filepath.Join(t.TempDir(), "native-runtime")
	installFakeNativeV2(t, rtDir)
	dataDir := t.TempDir()

	id := InstanceID("jp-recycle@example.com")
	instDir := filepath.Join(dataDir, "instances", id)
	if err := os.MkdirAll(instDir, 0o700); err != nil {
		t.Fatal(err)
	}
	_ = os.WriteFile(filepath.Join(instDir, "APPLE_ID"), []byte("jp-recycle@example.com\n"), 0o600)
	_ = os.WriteFile(filepath.Join(instDir, "STOREFRONT_ID"), []byte("jp\n"), 0o600)
	_ = os.WriteFile(filepath.Join(instDir, "MUSIC_TOKEN"), []byte("tok-jp-recycle\n"), 0o600)

	var epochChanges atomic.Int64
	var logBuf bytes.Buffer
	var logMu sync.Mutex
	safeLog := &lockedWriter{mu: &logMu, w: &logBuf}

	hub, err := StartNativeHub(NativeHubConfig{
		RuntimeDir:         rtDir,
		DataDir:            dataDir,
		Log:                safeLog,
		ReadyTimeout:       10 * time.Second,
		HealthPollInterval: 100 * time.Millisecond,
		RestartMin:         50 * time.Millisecond,
		MaxRSSBytes:        512 << 20,
		OnEpochChange: func() {
			epochChanges.Add(1)
		},
	})
	if err != nil {
		t.Fatalf("StartNativeHub: %v", err)
	}
	defer hub.Close()
	waitHubReady(t, hub.URL(), "", 1)

	epBefore := statusHubEpoch(t, hub.URL())
	cbBefore := epochChanges.Load()

	// Trigger fake child to emit rss_kb=600000 (> 512 MiB) to stderr.
	_, _ = hubJSON(t, http.MethodGet, hub.URL()+"/m3u8?adamId=emitoverbudget", "", nil)

	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		if statusHubEpoch(t, hub.URL()) > epBefore && epochChanges.Load() > cbBefore {
			waitHubReady(t, hub.URL(), "", 1)
			logMu.Lock()
			logs := logBuf.String()
			logMu.Unlock()
			if !strings.Contains(logs, "exceeded budget (rss_kb=600000") {
				t.Fatalf("expected budget recycle log entry, got:\n%s", logs)
			}
			return
		}
		time.Sleep(50 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for NativeHub budget recycle restart (epoch %d -> %d, callbacks %d -> %d)",
		epBefore, statusHubEpoch(t, hub.URL()), cbBefore, epochChanges.Load())
}

func statusHubEpoch(t *testing.T, baseURL string) uint64 {
	t.Helper()
	_, st := hubJSON(t, http.MethodGet, baseURL+"/status", "", nil)
	data, ok := st["data"].(map[string]any)
	if !ok {
		return 0
	}
	ep, _ := data["keyEpoch"].(float64)
	return uint64(ep)
}

func waitHubReady(t *testing.T, baseURL, apiKey string, wantAccounts int) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		_, st := hubJSON(t, http.MethodGet, baseURL+"/status", apiKey, nil)
		if data, ok := st["data"].(map[string]any); ok {
			if data["ready"] == true && int(data["clientCount"].(float64)) == wantAccounts {
				insts := data["instances"].([]any)
				allReady := len(insts) == wantAccounts
				for _, raw := range insts {
					if raw.(map[string]any)["ready"] != true {
						allReady = false
					}
				}
				if allReady {
					return
				}
			}
		}
		time.Sleep(50 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for hub at %s to have %d ready accounts", baseURL, wantAccounts)
}

func statusFirstEpoch(t *testing.T, baseURL string) uint64 {
	t.Helper()
	_, st := hubJSON(t, http.MethodGet, baseURL+"/status", "", nil)
	data, ok := st["data"].(map[string]any)
	if !ok {
		return 0
	}
	insts, ok := data["instances"].([]any)
	if !ok || len(insts) == 0 {
		return 0
	}
	inst := insts[0].(map[string]any)
	if inst["ready"] != true {
		return 0
	}
	ep, _ := inst["keyEpoch"].(float64)
	return uint64(ep)
}

type lockedWriter struct {
	mu *sync.Mutex
	w  io.Writer
}

func (l *lockedWriter) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.w.Write(p)
}
