package wrapper

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func writeEnvelope(w http.ResponseWriter, status, code int, msg string, data any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	raw, _ := json.Marshal(data)
	_ = json.NewEncoder(w).Encode(envelope{Code: code, Msg: msg, Data: raw})
}

func loadFairPlayGolden(t testing.TB) (tmplJSON, ct, pt []byte) {
	t.Helper()
	read := func(ext string) []byte {
		b, err := os.ReadFile(filepath.Join("..", "fairplay", "testdata", "track_1720704575_s1."+ext))
		if err != nil {
			t.Fatal(err)
		}
		return b
	}
	return read("json"), read("ct"), read("pt")
}

func TestStatusAndCheck(t *testing.T) {
	t.Run("wrapper-lite", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			writeEnvelope(w, http.StatusOK, 0, "SUCCESS", map[string]any{
				"regions": []string{"us"},
				"name":    "alice@example.com",
			})
		}))
		defer srv.Close()

		c, err := NewClient(Config{Address: srv.URL})
		if err != nil {
			t.Fatal(err)
		}
		defer c.Close()

		st, err := c.Status(context.Background())
		if err != nil {
			t.Fatal(err)
		}
		if !st.Ready || !st.LoggedIn || st.LoginSupported || st.Listed || st.Name != "alice@example.com" || len(st.Regions) != 1 || st.Regions[0] != "us" {
			t.Fatalf("unexpected lite status: %+v", st)
		}
	})

	t.Run("wrapper-manager and check", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch r.URL.Path {
			case "/status":
				writeEnvelope(w, http.StatusOK, 0, "SUCCESS", map[string]any{
					"regions":     []string{"us", "jp"},
					"clientCount": 2,
					"ready":       true,
					"instances": []map[string]any{
						{"id": "uuid-1", "region": "us", "name": "a@example.com", "ready": true},
						{"id": "uuid-2", "region": "jp", "name": "b@example.com", "ready": false},
					},
				})
			case "/check":
				var body struct {
					ID string `json:"id"`
				}
				_ = json.NewDecoder(r.Body).Decode(&body)
				if body.ID == "missing" {
					writeEnvelope(w, http.StatusOK, -1, msgNoSuchAccount, nil)
					return
				}
				writeEnvelope(w, http.StatusOK, 0, "SUCCESS", map[string]any{"id": body.ID, "ms": 42})
			}
		}))
		defer srv.Close()

		c, err := NewClient(Config{Address: srv.URL})
		if err != nil {
			t.Fatal(err)
		}
		defer c.Close()

		st, err := c.Status(context.Background())
		if err != nil {
			t.Fatal(err)
		}
		if !st.Ready || !st.LoggedIn || !st.LoginSupported || !st.Listed || len(st.Instances) != 2 {
			t.Fatalf("unexpected manager status: %+v", st)
		}

		res, err := c.Check(context.Background(), "uuid-1")
		if err != nil || res.ID != "uuid-1" || res.LatencyMS != 42 {
			t.Fatalf("Check(uuid-1) = %+v, %v", res, err)
		}
		if _, err := c.Check(context.Background(), "missing"); !errors.Is(err, ErrAccountNotFound) {
			t.Fatalf("Check(missing) err = %v, want ErrAccountNotFound", err)
		}
	})
}

func TestTokenAndAccountsProbe(t *testing.T) {
	var tokenHits atomic.Int32
	var tokenStatus atomic.Int32
	tokenStatus.Store(http.StatusOK)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/status":
			writeEnvelope(w, http.StatusOK, 0, "SUCCESS", map[string]any{
				"regions":     []string{"us"},
				"clientCount": 2,
				"ready":       true,
				"instances": []map[string]any{
					{"id": "acc-1", "region": "us", "name": "a@example.com", "ready": true},
					{"id": "acc-2", "region": "jp", "name": "b@example.com", "ready": false},
				},
			})
		case "/token":
			tokenHits.Add(1)
			st := int(tokenStatus.Load())
			switch st {
			case http.StatusNotFound:
				w.WriteHeader(http.StatusNotFound)
			case http.StatusServiceUnavailable:
				writeEnvelope(w, http.StatusServiceUnavailable, 503, "no logged-in account", nil)
			default:
				writeEnvelope(w, http.StatusOK, 0, "SUCCESS", map[string]any{
					"region":          r.URL.Query().Get("region"),
					"music_token":     "SECRET-TOKEN-" + r.URL.Query().Get("instance"),
					"refreshed_at":    1700000000,
					"next_refresh_at": 1700003600,
				})
			}
		}
	}))
	defer srv.Close()

	c, err := NewClient(Config{Address: srv.URL})
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()

	// Accounts probes /token once and caches capability.
	accts, err := c.Accounts(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if !accts.TokenSupported || len(accts.Accounts) != 1 || accts.Accounts[0].ID != "acc-1" {
		t.Fatalf("Accounts = %+v", accts)
	}
	if _, err := c.Accounts(context.Background()); err != nil {
		t.Fatal(err)
	}
	if tokenHits.Load() != 1 {
		t.Fatalf("expected 1 probe hit to /token, got %d", tokenHits.Load())
	}

	// Explicit instance + region query.
	tok, err := c.Token(context.Background(), TokenQuery{Instance: "acc-1", Region: "us"})
	if err != nil || tok.MusicToken != "SECRET-TOKEN-acc-1" || tok.Region != "us" {
		t.Fatalf("Token = %+v, %v", tok, err)
	}

	// 503 -> ErrNoToken
	tokenStatus.Store(http.StatusServiceUnavailable)
	if _, err := c.MusicToken(context.Background(), "acc-1"); !errors.Is(err, ErrNoToken) {
		t.Fatalf("expected ErrNoToken, got %v", err)
	}

	// 404 -> ErrTokenUnsupported (and updates cached probe)
	tokenStatus.Store(http.StatusNotFound)
	if _, err := c.MusicToken(context.Background(), "acc-1"); !errors.Is(err, ErrTokenUnsupported) {
		t.Fatalf("expected ErrTokenUnsupported, got %v", err)
	}
	accts, err = c.Accounts(context.Background())
	if err != nil || accts.TokenSupported {
		t.Fatalf("expected TokenSupported=false after 404, got %+v, %v", accts, err)
	}
}

func TestAuthBearerAndUnauthorized(t *testing.T) {
	var seenAuth string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		seenAuth = r.Header.Get("Authorization")
		switch seenAuth {
		case "Bearer good-key":
			writeEnvelope(w, http.StatusOK, 0, "SUCCESS", map[string]any{"regions": []string{"us"}})
		case "Bearer wrapper-401":
			writeEnvelope(w, http.StatusUnauthorized, 401, "account token rejected", nil)
		default:
			w.Header().Set("WWW-Authenticate", `Bearer realm="wrapper"`)
			w.WriteHeader(http.StatusUnauthorized)
			_, _ = w.Write([]byte(`{"error":"unauthorized"}`))
		}
	}))
	defer srv.Close()

	key := "bad-key"
	c, err := NewClient(Config{Address: srv.URL}, WithToken(func() string { return key }))
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()

	if _, err := c.Status(context.Background()); !errors.Is(err, ErrUnauthorized) {
		t.Fatalf("expected ErrUnauthorized, got %v", err)
	}
	if nr, ok := ErrUnauthorized.(interface{ NonRetryable() bool }); !ok || !nr.NonRetryable() {
		t.Fatal("ErrUnauthorized must report NonRetryable() == true")
	}

	// Wrapper's own JSON 401 envelope becomes *ReplyError, not ErrUnauthorized.
	key = "wrapper-401"
	_, err = c.Status(context.Background())
	var reply *ReplyError
	if !errors.As(err, &reply) || errors.Is(err, ErrUnauthorized) || reply.Code != 401 {
		t.Fatalf("expected *ReplyError(401), got %v", err)
	}

	key = "good-key"
	if _, err := c.Status(context.Background()); err != nil || seenAuth != "Bearer good-key" {
		t.Fatalf("expected success with good-key, got err=%v auth=%q", err, seenAuth)
	}

	gen, err := GenerateKey()
	if err != nil || len(gen) < 40 {
		t.Fatalf("GenerateKey = %q, %v", gen, err)
	}
	if got := NormalizeAddress(" 127.0.0.1:8080/ "); got != "http://127.0.0.1:8080" {
		t.Fatalf("NormalizeAddress = %q", got)
	}
}

func TestMediaEndpoints(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/m3u8":
			writeEnvelope(w, http.StatusOK, 0, "SUCCESS", map[string]any{"m3u8": "https://cdn.example/master-" + r.URL.Query().Get("adamId") + ".m3u8"})
		case "/lyrics":
			q := r.URL.Query()
			writeEnvelope(w, http.StatusOK, 0, "SUCCESS", map[string]any{
				"lyrics": q.Get("adamId") + "|" + q.Get("syllable") + "|" + q.Get("language") + "|" + q.Get("script"),
			})
		case "/webplayback":
			writeEnvelope(w, http.StatusOK, 0, "SUCCESS", map[string]any{"m3u8": "https://cdn.example/aac-" + r.URL.Query().Get("adamId") + ".m3u8"})
		case "/license":
			var body map[string]string
			_ = json.NewDecoder(r.Body).Decode(&body)
			writeEnvelope(w, http.StatusOK, 0, "SUCCESS", map[string]any{"license": body["adamId"] + ":" + body["drm-type"]})
		}
	}))
	defer srv.Close()

	c, err := NewClient(Config{Address: srv.URL})
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()

	if u, err := c.M3U8(context.Background(), "123"); err != nil || u != "https://cdn.example/master-123.m3u8" {
		t.Fatalf("M3U8 = %q, %v", u, err)
	}
	if lyr, err := c.Lyrics(context.Background(), "123", LyricsRequestOptions{Language: "zh-Hans", Syllable: true, Script: "en-Latn"}); err != nil || lyr != "123|1|zh-Hans|en-Latn" {
		t.Fatalf("Lyrics = %q, %v", lyr, err)
	}
	if wp, err := c.WebPlayback(context.Background(), "123"); err != nil || wp != "https://cdn.example/aac-123.m3u8" {
		t.Fatalf("WebPlayback = %q, %v", wp, err)
	}
	if lic, err := c.LicenseWithDRM(context.Background(), "123", "chal", "skd://k", "wv"); err != nil || lic != "123:wv" {
		t.Fatalf("LicenseWithDRM = %q, %v", lic, err)
	}
}

func TestKeyDecryptRetrySingleFlightLRUPinAndDirStore(t *testing.T) {
	tmplJSON, ct, pt := loadFairPlayGolden(t)
	var keyCalls atomic.Int32
	var seenPrefetchAdamID atomic.Value
	var failFirst atomic.Bool
	failFirst.Store(true)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/key" {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		uri := r.URL.Query().Get("uri")
		adamID := r.URL.Query().Get("adamId")
		if uri == PrefetchKeyURI {
			seenPrefetchAdamID.Store(adamID)
		}
		if uri == "skd://400" {
			writeEnvelope(w, http.StatusOK, 400, "bad key", nil)
			return
		}
		if uri == "skd://retry" && failFirst.CompareAndSwap(true, false) {
			writeEnvelope(w, http.StatusInternalServerError, 500, "Invalid CKC error", nil)
			return
		}
		keyCalls.Add(1)
		time.Sleep(15 * time.Millisecond) // allow concurrent single-flight callers to coalesce
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"code":0,"msg":"SUCCESS","data":` + string(tmplJSON) + `}`))
	}))
	defer srv.Close()

	dir := t.TempDir()
	store := NewDirStore(dir, 2)
	c, err := NewClient(
		Config{Address: srv.URL},
		WithTemplateStore(store),
		WithTemplateCacheSize(1),
		WithRetryDelays([]time.Duration{time.Millisecond, time.Millisecond}),
	)
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()

	// 1. Single-flight deduplication + real FairPlay decryption.
	var wg sync.WaitGroup
	errs := make([]error, 8)
	for i := range errs {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			sess, err := c.NewDecryptSession(context.Background(), "999")
			if err != nil {
				errs[idx] = err
				return
			}
			defer sess.Close()
			buf := bytes.Clone(ct)
			out, err := sess.DecryptFragment("skd://retry", [][]byte{buf})
			if err != nil {
				errs[idx] = err
				return
			}
			if !bytes.Equal(out[0], pt) {
				errs[idx] = errors.New("plaintext mismatch")
			}
		}(i)
	}
	wg.Wait()
	for i, e := range errs {
		if e != nil {
			t.Fatalf("worker %d failed: %v", i, e)
		}
	}
	if keyCalls.Load() != 1 {
		t.Fatalf("expected 1 successful /key call via single-flight, got %d", keyCalls.Load())
	}

	// 2. 4xx client fault does not retry.
	before := keyCalls.Load()
	if _, err := c.Key(context.Background(), "999", "skd://400"); err == nil {
		t.Fatal("expected error for 400 key")
	}
	if keyCalls.Load() != before {
		t.Fatal("unexpected success call on 400")
	}

	// 3. Prefetch key uses adamId=0 and stays pinned across LRU eviction.
	if _, err := c.Key(context.Background(), "12345", PrefetchKeyURI); err != nil {
		t.Fatal(err)
	}
	if got, _ := seenPrefetchAdamID.Load().(string); got != PrefetchAdamID {
		t.Fatalf("prefetch adamId = %q, want %q", got, PrefetchAdamID)
	}
	if _, err := c.Key(context.Background(), "999", "skd://other1"); err != nil {
		t.Fatal(err)
	}
	if _, err := c.Key(context.Background(), "999", "skd://other2"); err != nil {
		t.Fatal(err)
	}
	callsAfterOthers := keyCalls.Load()
	// Prefetch key must still be cached in RAM (pinned).
	if _, err := c.Key(context.Background(), "999", PrefetchKeyURI); err != nil {
		t.Fatal(err)
	}
	if keyCalls.Load() != callsAfterOthers {
		t.Fatal("pinned prefetch key was evicted")
	}

	// 4. DirStore warm-start on a brand-new Client requires zero HTTP /key calls.
	c2, err := NewClient(Config{Address: srv.URL}, WithTemplateStore(store))
	if err != nil {
		t.Fatal(err)
	}
	defer c2.Close()
	if _, err := c2.Key(context.Background(), "999", "skd://other2"); err != nil {
		t.Fatal(err)
	}
	if keyCalls.Load() != callsAfterOthers {
		t.Fatalf("expected warm-start DirStore hit, got extra HTTP calls (%d -> %d)", callsAfterOthers, keyCalls.Load())
	}

	// 5. DirStore pruned down to maxEntries=2.
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	jsonCount := 0
	for _, e := range entries {
		if strings.HasSuffix(e.Name(), ".json") {
			jsonCount++
		}
	}
	if jsonCount > 2 {
		t.Fatalf("DirStore retained %d files, want <= 2", jsonCount)
	}

	// 6. InvalidateKey drops both RAM and DirStore copies, forcing a fresh fetch.
	c2.InvalidateKey("skd://other2")
	if _, err := c2.Key(context.Background(), "999", "skd://other2"); err != nil {
		t.Fatal(err)
	}
	if keyCalls.Load() != callsAfterOthers+1 {
		t.Fatal("InvalidateKey did not force fresh /key fetch")
	}
}

func TestLoginTwoStepAndLogout(t *testing.T) {
	t.Run("unsupported on bare wrapper-lite", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			writeEnvelope(w, http.StatusOK, 0, "SUCCESS", map[string]any{"regions": []string{"us"}})
		}))
		defer srv.Close()
		c, _ := NewClient(Config{Address: srv.URL})
		defer c.Close()
		if _, err := c.StartLogin(context.Background(), "u", "p"); !errors.Is(err, ErrLoginUnsupported) {
			t.Fatalf("expected ErrLoginUnsupported, got %v", err)
		}
	})

	t.Run("2FA flow and logout on wrapper-manager", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch r.URL.Path {
			case "/status":
				writeEnvelope(w, http.StatusOK, 0, "SUCCESS", map[string]any{"regions": []string{}, "clientCount": 0, "ready": true})
			case "/login":
				var body loginBody
				_ = json.NewDecoder(r.Body).Decode(&body)
				switch {
				case body.Username == "limit":
					writeEnvelope(w, http.StatusOK, -1, msgAccountLimit+" (10)", nil)
				case body.Username == "already":
					writeEnvelope(w, http.StatusOK, -1, msgAlreadyLoggedIn, nil)
				case body.Code == "":
					writeEnvelope(w, http.StatusOK, replyNeedsTwoStep, "2fa required", nil)
				case body.Code == "123456":
					writeEnvelope(w, http.StatusOK, 0, "SUCCESS", nil)
				default:
					writeEnvelope(w, http.StatusOK, -1, msgLoginFailed+": wrong code", nil)
				}
			case "/logout":
				var body map[string]string
				_ = json.NewDecoder(r.Body).Decode(&body)
				if body["id"] == "gone" {
					writeEnvelope(w, http.StatusOK, -1, msgNoSuchAccount, nil)
					return
				}
				writeEnvelope(w, http.StatusOK, 0, "SUCCESS", nil)
			}
		}))
		defer srv.Close()

		c, _ := NewClient(Config{Address: srv.URL})
		defer c.Close()

		res, err := c.StartLogin(context.Background(), "alice@example.com", "secret")
		if err != nil || res.Status != LoginStatusNeedsTwoStep || res.LoginID == "" {
			t.Fatalf("StartLogin = %+v, %v", res, err)
		}
		done, err := c.SubmitTwoStepCode(context.Background(), res.LoginID, "123456")
		if err != nil || done.Status != LoginStatusLoggedIn {
			t.Fatalf("SubmitTwoStepCode = %+v, %v", done, err)
		}
		if _, err := c.SubmitTwoStepCode(context.Background(), res.LoginID, "123456"); !errors.Is(err, ErrLoginSessionNotFound) {
			t.Fatalf("reused loginID err = %v, want ErrLoginSessionNotFound", err)
		}
		if _, err := c.StartLogin(context.Background(), "limit", "p"); !errors.Is(err, ErrAccountLimit) {
			t.Fatalf("expected ErrAccountLimit, got %v", err)
		}
		if _, err := c.StartLogin(context.Background(), "already", "p"); !errors.Is(err, ErrAlreadyLoggedIn) {
			t.Fatalf("expected ErrAlreadyLoggedIn, got %v", err)
		}
		if err := c.LogoutAccount(context.Background(), "acc-1"); err != nil {
			t.Fatalf("LogoutAccount = %v", err)
		}
		if err := c.LogoutAccount(context.Background(), "gone"); !errors.Is(err, ErrAccountNotFound) {
			t.Fatalf("LogoutAccount(gone) = %v, want ErrAccountNotFound", err)
		}
	})
}

func TestPermitConcurrencyAndPriority(t *testing.T) {
	// Verify priority semaphore ordering: untagged > low priority > high priority.
	sem := newSemaphore(1)
	rel, err := sem.acquire(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	order := make(chan string, 3)
	spawn := func(ctx context.Context, label string) {
		go func() {
			r, err := sem.acquire(ctx)
			if err == nil {
				order <- label
				r()
			}
		}()
	}
	spawn(WithPriority(context.Background(), 20), "low")
	time.Sleep(10 * time.Millisecond)
	spawn(WithPriority(context.Background(), 10), "mid")
	time.Sleep(10 * time.Millisecond)
	spawn(context.Background(), "interactive")
	time.Sleep(10 * time.Millisecond)
	rel()

	got := []string{<-order, <-order, <-order}
	want := []string{"interactive", "mid", "low"}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("priority order = %v, want %v", got, want)
		}
	}

	// Verify /m3u8 holds manifestLimit (1) and never blocks a needed /key
	// from using the second playback permit.
	m3u8Entered := make(chan struct{})
	releaseM3U8 := make(chan struct{})
	tmplJSON, _, _ := loadFairPlayGolden(t)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/m3u8":
			close(m3u8Entered)
			<-releaseM3U8
			writeEnvelope(w, http.StatusOK, 0, "SUCCESS", map[string]any{"m3u8": "https://cdn/m.m3u8"})
		case "/key":
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"code":0,"msg":"SUCCESS","data":` + string(tmplJSON) + `}`))
		}
	}))
	defer srv.Close()

	c, err := NewClient(Config{Address: srv.URL})
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()

	// Verify transport connection cap matches wrapper-lite limits.
	tt := c.http.Transport.(tokenTransport)
	tr := tt.next.(*http.Transport)
	if tr.MaxConnsPerHost != DefaultConnectionLimit || tr.IdleConnTimeout != DefaultIdleConnTimeout {
		t.Fatalf("transport limits = (%d, %v), want (%d, %v)", tr.MaxConnsPerHost, tr.IdleConnTimeout, DefaultConnectionLimit, DefaultIdleConnTimeout)
	}

	m3u8Done := make(chan error, 1)
	go func() {
		_, err := c.M3U8(context.Background(), "1")
		m3u8Done <- err
	}()
	<-m3u8Entered

	// Needed /key must succeed immediately while /m3u8 holds one playback slot.
	keyCtx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	if _, err := c.Key(keyCtx, "1", "skd://needed-during-m3u8"); err != nil {
		t.Fatalf("needed /key was blocked by /m3u8: %v", err)
	}
	close(releaseM3U8)
	if err := <-m3u8Done; err != nil {
		t.Fatalf("M3U8 failed: %v", err)
	}
}

func TestPreparePrefetchParallelDecryptAndOptions(t *testing.T) {
	tmplJSON, ct, pt := loadFairPlayGolden(t)
	var keyHits atomic.Int32
	var gotAuth atomic.Value
	var sawLogout, sawLicense atomic.Bool

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotAuth.Store(r.Header.Get("Authorization"))
		switch r.URL.Path {
		case "/status":
			writeEnvelope(w, http.StatusOK, 0, "SUCCESS", map[string]any{
				"clientCount": 1, "ready": true, "regions": []string{"us"},
			})
		case "/key":
			keyHits.Add(1)
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"code":0,"msg":"SUCCESS","data":` + string(tmplJSON) + `}`))
		case "/license":
			var body map[string]any
			_ = json.NewDecoder(r.Body).Decode(&body)
			if _, hasDRM := body["drm-type"]; hasDRM {
				t.Errorf("legacy License unexpectedly sent drm-type: %v", body)
			}
			sawLicense.Store(true)
			writeEnvelope(w, http.StatusOK, 0, "SUCCESS", map[string]any{"license": "lic-legacy"})
		case "/logout":
			sawLogout.Store(true)
			writeEnvelope(w, http.StatusOK, 0, "SUCCESS", map[string]any{"ok": true})
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	// Exercise WithStaticToken, WithSubpriority, WithHTTPClient, DirStore perms & deterministic LRU pruning.
	storeDir := filepath.Join(t.TempDir(), "templates")
	store := NewDirStore(storeDir, 2)
	c, err := NewClient(
		Config{Address: srv.URL},
		WithTemplateStore(store),
		WithHTTPClient(srv.Client()),
		WithStaticToken("static-secret"),
	)
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()

	ctx := WithSubpriority(context.Background(), 3)
	if sub, ok := SubpriorityFromContext(ctx); !ok || sub != 3 {
		t.Fatalf("SubpriorityFromContext = (%d, %v), want (3, true)", sub, ok)
	}
	if !strings.Contains(ErrUnauthorized.Error(), "HTTP 401") {
		t.Fatalf("unexpected ErrUnauthorized text: %q", ErrUnauthorized.Error())
	}

	// PrepareKeys deduplicates URIs and warms both memory cache and DirStore.
	if err := c.PrepareKeys(ctx, "1720704575", []string{PrefetchKeyURI, "skd://u1", "skd://u1", ""}); err != nil {
		t.Fatalf("PrepareKeys = %v", err)
	}
	if keyHits.Load() != 2 {
		t.Fatalf("PrepareKeys keyHits = %d, want 2", keyHits.Load())
	}
	if gotAuth.Load() != "Bearer static-secret" {
		t.Fatalf("Authorization = %v, want Bearer static-secret", gotAuth.Load())
	}

	// PrefetchKeys ignores duplicates and hits cache without extra RPCs.
	c.PrefetchKeys(ctx, "1720704575", []string{"skd://u1", "skd://u2"})
	if keyHits.Load() != 3 {
		t.Fatalf("after PrefetchKeys keyHits = %d, want 3", keyHits.Load())
	}

	// DirStore pruned down to maxEntries=2 and enforced 0700 dir / 0600 files.
	info, err := os.Stat(storeDir)
	if err != nil {
		t.Fatalf("stat storeDir: %v", err)
	}
	if runtime.GOOS != "windows" && info.Mode().Perm() != 0o700 {
		t.Fatalf("storeDir mode = %o, want 0700", info.Mode().Perm())
	}
	entries, err := os.ReadDir(storeDir)
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 2 {
		t.Fatalf("DirStore entries = %d, want 2 after pruning", len(entries))
	}
	for _, e := range entries {
		fi, err := e.Info()
		if err != nil {
			t.Fatal(err)
		}
		if runtime.GOOS != "windows" && fi.Mode().Perm() != 0o600 {
			t.Fatalf("store file %s mode = %o, want 0600", e.Name(), fi.Mode().Perm())
		}
		if fi.Size() > 128 {
			t.Fatalf("store file %s size = %d bytes, want compact <= 128 bytes", e.Name(), fi.Size())
		}
	}

	// Warm-start a fresh Client from the compacted DirStore with zero HTTP calls.
	hitsBeforeWarm := keyHits.Load()
	warmClient, err := NewClient(Config{Address: srv.URL}, WithTemplateStore(store))
	if err != nil {
		t.Fatal(err)
	}
	defer warmClient.Close()
	warmDec, err := warmClient.Key(ctx, "1720704575", "skd://u2")
	if err != nil {
		t.Fatalf("warm-start Key = %v", err)
	}
	if keyHits.Load() != hitsBeforeWarm {
		t.Fatalf("warm-start hit HTTP /key (%d -> %d)", hitsBeforeWarm, keyHits.Load())
	}
	warmBuf := append([]byte(nil), ct...)
	warmDec.DecryptSample(warmBuf)
	if !bytes.Equal(warmBuf, pt) {
		t.Fatal("warm-start compact DirStore decrypt mismatch")
	}

	// Exercise parallel samplePool path in DecryptFragment (>= 32 samples).
	const nSamples = 40
	samples := make([][]byte, nSamples)
	for i := 0; i < nSamples; i++ {
		samples[i] = append([]byte(nil), ct...)
	}
	sess, err := c.NewDecryptSession(ctx, "1720704575")
	if err != nil {
		t.Fatalf("NewDecryptSession = %v", err)
	}
	defer sess.Close()
	out, err := sess.DecryptFragment("skd://u1", samples)
	if err != nil {
		t.Fatalf("parallel DecryptFragment = %v", err)
	}
	if len(out) != nSamples {
		t.Fatalf("len(out) = %d, want %d", len(out), nSamples)
	}
	for i, s := range out {
		if !bytes.Equal(s, pt) {
			t.Fatalf("parallel DecryptFragment sample %d mismatch", i)
		}
	}

	// Legacy License and Logout endpoints.
	lic, err := c.License(ctx, "1720704575", "chg", "skd://u1")
	if err != nil || lic != "lic-legacy" || !sawLicense.Load() {
		t.Fatalf("License = (%q, %v), saw=%v", lic, err, sawLicense.Load())
	}
	if err := c.Logout(ctx, "us"); err != nil || !sawLogout.Load() {
		t.Fatalf("Logout = %v, saw=%v", err, sawLogout.Load())
	}

	// Exercise WithTemplateParser custom parser injection.
	var customCalls atomic.Int32
	c2, err := NewClient(
		Config{Address: srv.URL},
		WithTemplateParser(func(raw []byte) (SampleDecrypter, error) {
			customCalls.Add(1)
			return parseFairPlayTemplate(raw)
		}),
	)
	if err != nil {
		t.Fatal(err)
	}
	defer c2.Close()
	if _, err := c2.Key(ctx, "1720704575", "skd://custom-parser"); err != nil {
		t.Fatalf("custom parser Key = %v", err)
	}
	if customCalls.Load() != 1 {
		t.Fatalf("custom parser calls = %d, want 1", customCalls.Load())
	}
}

func TestCompactKeyFormatNegotiation(t *testing.T) {
	tmplRaw, ct, pt := loadFairPlayGolden(t)
	parsed, err := parseFairPlayTemplate(tmplRaw)
	if err != nil {
		t.Fatal(err)
	}
	compactRaw, ok := parsed.(interface{ CompactJSON() ([]byte, bool) }).CompactJSON()
	if !ok {
		t.Fatal("expected golden template to produce CompactJSON")
	}

	var lastFormat atomic.Value
	lastFormat.Store("")
	var advertiseFormats atomic.Value
	advertiseFormats.Store([]string{"aes128cbc", "x86"})

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/status":
			caps := map[string]any{"key": true}
			if fmts := advertiseFormats.Load().([]string); len(fmts) > 0 {
				caps["keyFormats"] = fmts
			}
			writeEnvelope(w, http.StatusOK, 0, "SUCCESS", map[string]any{
				"regions":      []string{"jp"},
				"capabilities": caps,
			})
		case "/key":
			f := r.URL.Query().Get("format")
			lastFormat.Store(f)
			if f == "aes128cbc" {
				_, _ = w.Write([]byte(`{"code":0,"msg":"SUCCESS","data":` + string(compactRaw) + `}`))
				return
			}
			_, _ = w.Write([]byte(`{"code":0,"msg":"SUCCESS","data":` + string(tmplRaw) + `}`))
		default:
			t.Errorf("unexpected path %s", r.URL.Path)
		}
	}))
	defer srv.Close()

	ctx := context.Background()

	// 1. Default client negotiates format=aes128cbc once /status advertises it.
	c, err := NewClient(Config{Address: srv.URL})
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()

	st, err := c.Status(ctx)
	if err != nil {
		t.Fatalf("Status = %v", err)
	}
	if !c.SupportsCompactKey() {
		t.Fatalf("SupportsCompactKey() = false after status %+v, want true", st.Capabilities)
	}
	dec, err := c.Key(ctx, "1720704575", "skd://compact-1")
	if err != nil {
		t.Fatalf("Key(compact) = %v", err)
	}
	if got := lastFormat.Load().(string); got != "aes128cbc" {
		t.Fatalf("/key format param = %q, want aes128cbc", got)
	}
	buf := append([]byte(nil), ct...)
	dec.DecryptSample(buf)
	if !bytes.Equal(buf, pt) {
		t.Fatal("compact-negotiated key decrypted mismatch")
	}

	// 2. Custom template parser never opts into format=aes128cbc.
	customClient, err := NewClient(Config{Address: srv.URL}, WithTemplateParser(parseFairPlayTemplate))
	if err != nil {
		t.Fatal(err)
	}
	defer customClient.Close()
	if _, err := customClient.Status(ctx); err != nil {
		t.Fatalf("customClient.Status = %v", err)
	}
	if customClient.SupportsCompactKey() {
		t.Fatal("custom parser client should not report SupportsCompactKey()=true")
	}
	lastFormat.Store("sentinel")
	if _, err := customClient.Key(ctx, "1720704575", "skd://compact-custom"); err != nil {
		t.Fatalf("customClient.Key = %v", err)
	}
	if got := lastFormat.Load().(string); got != "" {
		t.Fatalf("custom parser sent format=%q, want empty", got)
	}

	// 3. Backend advertising only ["arm64"] does not trigger format=aes128cbc.
	advertiseFormats.Store([]string{"arm64"})
	if _, err := c.Status(ctx); err != nil {
		t.Fatalf("Status(arm64) = %v", err)
	}
	if c.SupportsCompactKey() {
		t.Fatal("SupportsCompactKey() = true for keyFormats=[arm64], want false")
	}
	lastFormat.Store("sentinel")
	if _, err := c.Key(ctx, "1720704575", "skd://arm64-only"); err != nil {
		t.Fatalf("Key(arm64-only) = %v", err)
	}
	if got := lastFormat.Load().(string); got != "" {
		t.Fatalf("arm64-only backend received format=%q, want empty", got)
	}
}

func BenchmarkDecryptFragment(b *testing.B) {
	tmpl, ct, _ := loadFairPlayGolden(b)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/status" {
			_, _ = w.Write([]byte(`{"code":0,"msg":"SUCCESS","data":{"regions":["jp"],"capabilities":{"key":true}}}`))
			return
		}
		_, _ = w.Write([]byte(`{"code":0,"msg":"SUCCESS","data":` + string(tmpl) + `}`))
	}))
	defer srv.Close()

	c, err := NewClient(Config{Address: srv.URL})
	if err != nil {
		b.Fatal(err)
	}
	defer c.Close()

	ctx := context.Background()
	sess, err := c.NewDecryptSession(ctx, "1720704575")
	if err != nil {
		b.Fatal(err)
	}
	defer sess.Close()

	// Warm the key cache and status once before timing fragment decryption.
	if _, err := sess.DecryptFragment("skd://bench", [][]byte{append([]byte(nil), ct...)}); err != nil {
		b.Fatal(err)
	}

	const nSamples = 50
	samples := make([][]byte, nSamples)
	totalBytes := int64(0)
	for i := range samples {
		samples[i] = make([]byte, len(ct))
		totalBytes += int64(len(ct))
	}

	b.SetBytes(totalBytes)
	b.ReportAllocs()
	for b.Loop() {
		for i := range samples {
			copy(samples[i], ct)
		}
		if _, err := sess.DecryptFragment("skd://bench", samples); err != nil {
			b.Fatal(err)
		}
	}
}

type xorTestDecrypter byte

func (x xorTestDecrypter) DecryptSample(sample []byte) {
	n := len(sample) &^ 15
	for i := 0; i < n; i++ {
		sample[i] ^= byte(x)
	}
}

func parseXORTestTemplate(data []byte) (SampleDecrypter, error) {
	var body struct {
		XOR byte `json:"xor"`
	}
	if err := json.Unmarshal(data, &body); err != nil {
		return nil, err
	}
	return xorTestDecrypter(body.XOR), nil
}

func xorEncryptTest(plain []byte, key byte) []byte {
	out := append([]byte(nil), plain...)
	xorTestDecrypter(key).DecryptSample(out)
	return out
}

func TestStatusKeyEpochClearsTemplates(t *testing.T) {
	const key = "skd://itunes.apple.com/p1/c6"
	var (
		mu       sync.Mutex
		keyEpoch uint64 = 1
		xorVal          = byte(0x5a)
		keyCalls        = map[string]int{}
	)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		switch r.URL.Path {
		case "/status":
			writeEnvelope(w, http.StatusOK, 0, "SUCCESS", map[string]any{
				"regions":  []string{"cn"},
				"keyEpoch": keyEpoch,
			})
		case "/key":
			uri := r.URL.Query().Get("uri")
			keyCalls[uri]++
			writeEnvelope(w, http.StatusOK, 0, "SUCCESS", map[string]any{"xor": xorVal})
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	c, err := NewClient(Config{Address: srv.URL}, WithTemplateParser(parseXORTestTemplate))
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()

	ctx := context.Background()
	if _, err := c.Status(ctx); err != nil {
		t.Fatalf("initial Status: %v", err)
	}
	if err := c.PrepareKeys(ctx, "101", []string{PrefetchKeyURI, key}); err != nil {
		t.Fatalf("PrepareKeys: %v", err)
	}
	// Same keyEpoch leaves both normal and pinned prefetch templates cached.
	if _, err := c.Status(ctx); err != nil {
		t.Fatalf("repeat Status: %v", err)
	}
	if err := c.PrepareKeys(ctx, "101", []string{PrefetchKeyURI, key}); err != nil {
		t.Fatalf("PrepareKeys after same epoch: %v", err)
	}
	mu.Lock()
	if keyCalls[key] != 1 || keyCalls[PrefetchKeyURI] != 1 {
		mu.Unlock()
		t.Fatalf("unexpected refetch on unchanged epoch: %v", keyCalls)
	}
	// Rotate keyEpoch and key value; Status must clear the template cache.
	keyEpoch = 2
	xorVal = 0x33
	mu.Unlock()

	if _, err := c.Status(ctx); err != nil {
		t.Fatalf("rotated Status: %v", err)
	}
	session, _ := c.NewDecryptSession(ctx, "101")
	plain := []byte("0123456789abcdef")
	for _, k := range []string{PrefetchKeyURI, key} {
		got, err := session.DecryptFragment(k, [][]byte{xorEncryptTest(plain, 0x33)})
		if err != nil {
			t.Fatalf("DecryptFragment(%s) after rotation: %v", k, err)
		}
		if string(got[0]) != string(plain) {
			t.Fatalf("DecryptFragment(%s) = %q, want %q", k, got[0], plain)
		}
	}
	mu.Lock()
	defer mu.Unlock()
	if keyCalls[key] != 2 || keyCalls[PrefetchKeyURI] != 2 {
		t.Fatalf("keyCalls after rotation = %v, want 2 for each key", keyCalls)
	}
}

func TestStatusInstanceKeyEpochClearsTemplates(t *testing.T) {
	const key = "skd://itunes.apple.com/p2/c6"
	var (
		mu        sync.Mutex
		instances = []map[string]any{
			{"id": "acct-a", "region": "cn", "ready": true, "keyEpoch": 1},
			{"id": "acct-b", "region": "us", "ready": true, "keyEpoch": 1},
		}
		keyCalls int
	)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		switch r.URL.Path {
		case "/status":
			writeEnvelope(w, http.StatusOK, 0, "SUCCESS", map[string]any{
				"regions":     []string{"cn", "us"},
				"clientCount": len(instances),
				"ready":       true,
				"instances":   instances,
			})
		case "/key":
			keyCalls++
			writeEnvelope(w, http.StatusOK, 0, "SUCCESS", map[string]any{"xor": 0x11})
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	c, err := NewClient(Config{Address: srv.URL}, WithTemplateParser(parseXORTestTemplate))
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()

	ctx := context.Background()
	st, err := c.Status(ctx)
	if err != nil {
		t.Fatalf("Status 1: %v", err)
	}
	if len(st.Instances) != 2 || st.Instances[0].KeyEpoch != 1 {
		t.Fatalf("Status 1 instances = %+v, want 2 instances with keyEpoch=1", st.Instances)
	}
	if err := c.PrepareKeys(ctx, "101", []string{key}); err != nil {
		t.Fatalf("PrepareKeys 1: %v", err)
	}
	// Bumping one instance's keyEpoch invalidates the cache.
	mu.Lock()
	instances = []map[string]any{
		{"id": "acct-a", "region": "cn", "ready": true, "keyEpoch": 2},
	}
	mu.Unlock()
	if _, err := c.Status(ctx); err != nil {
		t.Fatalf("Status 2: %v", err)
	}
	if err := c.PrepareKeys(ctx, "101", []string{key}); err != nil {
		t.Fatalf("PrepareKeys 2: %v", err)
	}
	mu.Lock()
	gotCalls := keyCalls
	mu.Unlock()
	if gotCalls != 2 {
		t.Fatalf("/key calls = %d, want 2 after instance keyEpoch bump", gotCalls)
	}
	c.epochMu.Lock()
	_, staleKept := c.instanceEpochs["acct-b"]
	c.epochMu.Unlock()
	if staleKept {
		t.Fatal("removed instance acct-b was not pruned from instanceEpochs")
	}
}

func TestClearTemplatesWhileFetchInFlight(t *testing.T) {
	const key = "skd://itunes.apple.com/p3/c6"
	var calls atomic.Int32
	started := make(chan struct{})
	release := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/status":
			writeEnvelope(w, http.StatusOK, 0, "SUCCESS", map[string]any{"regions": []string{"us"}})
		case "/key":
			n := calls.Add(1)
			if n == 1 {
				close(started)
				<-release
			}
			writeEnvelope(w, http.StatusOK, 0, "SUCCESS", map[string]any{"xor": int(n)})
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	c, err := NewClient(Config{Address: srv.URL}, WithTemplateParser(parseXORTestTemplate))
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()

	plain := []byte("0123456789abcdef")
	done := make(chan error, 1)
	go func() {
		session, _ := c.NewDecryptSession(context.Background(), "101")
		out, err := session.DecryptFragment(key, [][]byte{xorEncryptTest(plain, 1)})
		if err != nil {
			done <- err
			return
		}
		if string(out[0]) != string(plain) {
			done <- fmt.Errorf("first plaintext = %q, want %q", out[0], plain)
			return
		}
		done <- nil
	}()
	<-started
	c.ClearTemplates()
	close(release)
	if err := <-done; err != nil {
		t.Fatalf("in-flight caller failed: %v", err)
	}
	// The stale in-flight result must not have been inserted into the cleared cache.
	session, _ := c.NewDecryptSession(context.Background(), "101")
	out, err := session.DecryptFragment(key, [][]byte{xorEncryptTest(plain, 2)})
	if err != nil {
		t.Fatalf("second DecryptFragment: %v", err)
	}
	if string(out[0]) != string(plain) {
		t.Fatalf("second plaintext = %q, want %q", out[0], plain)
	}
	if got := calls.Load(); got != 2 {
		t.Fatalf("/key calls = %d, want 2", got)
	}
}

func TestConfigDataLimitOverride(t *testing.T) {
	var inFlight, maxInFlight atomic.Int32
	release := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		cur := inFlight.Add(1)
		for {
			prev := maxInFlight.Load()
			if cur <= prev || maxInFlight.CompareAndSwap(prev, cur) {
				break
			}
		}
		<-release
		inFlight.Add(-1)
		writeEnvelope(w, http.StatusOK, 0, "SUCCESS", map[string]any{"ttml": "<tt/>"})
	}))
	defer srv.Close()

	c, err := NewClient(Config{Address: srv.URL, DataLimit: 2})
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()

	var wg sync.WaitGroup
	for i := 0; i < 4; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, _ = c.Lyrics(context.Background(), "101", LyricsRequestOptions{})
		}()
	}
	deadline := time.Now().Add(2 * time.Second)
	for inFlight.Load() < 2 && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}
	time.Sleep(30 * time.Millisecond)
	close(release)
	wg.Wait()
	if got := maxInFlight.Load(); got != 2 {
		t.Fatalf("max concurrent /lyrics with DataLimit=2 = %d, want 2", got)
	}
}
