package ampapi

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func makeTestJWT(kid string, exp time.Time) string {
	hdr, _ := json.Marshal(map[string]string{"typ": "JWT", "alg": "ES256", "kid": kid})
	pay, _ := json.Marshal(map[string]any{"iss": "AMPWebPlay", "exp": exp.Unix()})
	return base64.RawURLEncoding.EncodeToString(hdr) + "." +
		base64.RawURLEncoding.EncodeToString(pay) + "." +
		base64.RawURLEncoding.EncodeToString([]byte("sig-bytes-placeholder"))
}

func TestCheckRedirectBlocksDisallowedHostHTTPAndLimit(t *testing.T) {
	allowed := map[string]struct{}{
		"amp-api.music.apple.com": {},
		"play.music.apple.com":    {},
	}
	check := makeCheckRedirect(allowed, false)

	origAuthed, _ := http.NewRequest("GET", "https://amp-api.music.apple.com/v1/me/storefront", nil)
	origAuthed.Header.Set("Authorization", "Bearer tok")
	origAuthed.Header.Set("Media-User-Token", "secret-mut")

	// 1. Non-HTTPS redirect blocked and credentials stripped.
	httpReq, _ := http.NewRequest("GET", "http://amp-api.music.apple.com/v1/me/storefront", nil)
	httpReq.Header = origAuthed.Header.Clone()
	if err := check(httpReq, []*http.Request{origAuthed}); !errors.Is(err, ErrRedirectDisallowed) {
		t.Fatalf("non-HTTPS redirect err = %v, want ErrRedirectDisallowed", err)
	}
	if httpReq.Header.Get("Authorization") != "" || httpReq.Header.Get("Media-User-Token") != "" {
		t.Fatalf("credentials were not stripped on blocked HTTP redirect: %v", httpReq.Header)
	}

	// 2. Redirect off allowed Apple API hosts blocked and credentials stripped.
	evilReq, _ := http.NewRequest("GET", "https://evil.example/steal", nil)
	evilReq.Header = origAuthed.Header.Clone()
	if err := check(evilReq, []*http.Request{origAuthed}); !errors.Is(err, ErrRedirectDisallowed) {
		t.Fatalf("disallowed host redirect err = %v, want ErrRedirectDisallowed", err)
	}
	if evilReq.Header.Get("Authorization") != "" || evilReq.Header.Get("Media-User-Token") != "" {
		t.Fatalf("credentials leaked on disallowed host redirect: %v", evilReq.Header)
	}

	// 3. Redirect between two allowed Apple API hosts preserves auth.
	okReq, _ := http.NewRequest("GET", "https://play.music.apple.com/redirected", nil)
	if err := check(okReq, []*http.Request{origAuthed}); err != nil {
		t.Fatalf("allowed Apple API redirect failed: %v", err)
	}
	if okReq.Header.Get("Authorization") != "Bearer tok" || okReq.Header.Get("Media-User-Token") != "secret-mut" {
		t.Fatalf("auth headers missing after allowed redirect: %v", okReq.Header)
	}

	// 4. Exceeding 5 redirects fails with ErrRedirectLimit.
	via := []*http.Request{origAuthed, origAuthed, origAuthed, origAuthed, origAuthed}
	if err := check(okReq, via); !errors.Is(err, ErrRedirectLimit) {
		t.Fatalf("redirect limit err = %v, want ErrRedirectLimit", err)
	}

	// 5. End-to-end TLS server redirecting to an unallowed host blocks the request.
	evilSrv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		t.Errorf("evil server should never be contacted, got auth=%q", r.Header.Get("Authorization"))
		w.WriteHeader(http.StatusOK)
	}))
	defer evilSrv.Close()

	apiSrv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// Redirect to localhost while allowed host is 127.0.0.1.
		target := strings.Replace(evilSrv.URL, "127.0.0.1", "localhost", 1)
		http.Redirect(w, r, target, http.StatusFound)
	}))
	defer apiSrv.Close()

	c := NewClient(Config{
		HTTPClient: apiSrv.Client(),
		APIBase:    apiSrv.URL,
		DeveloperTokenProvider: func(context.Context, bool) (string, time.Time, error) {
			return makeTestJWT("WebPlayKid", time.Now().Add(6*time.Hour)), time.Time{}, nil
		},
	})
	if _, err := c.AccountStorefront(context.Background(), "mut-secret"); !errors.Is(err, ErrRedirectDisallowed) {
		t.Fatalf("end-to-end disallowed redirect err = %v, want ErrRedirectDisallowed", err)
	}
}

func TestRequestGate429CooldownAndRetry(t *testing.T) {
	var hits atomic.Int32
	var receivedBodies []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		receivedBodies = append(receivedBodies, string(b))
		if hits.Add(1) == 1 {
			w.Header().Set("Retry-After", "1")
			w.WriteHeader(http.StatusTooManyRequests)
			return
		}
		_, _ = w.Write([]byte(`{"songList":[{"hls-playlist-url":"https://cdn.example/aac.m3u8"}]}`))
	}))
	defer srv.Close()

	c := NewClient(Config{
		WebPlaybackURL:    srv.URL,
		AllowInsecureHTTP: true,
		RetryDelay:        func(http.Header) time.Duration { return 25 * time.Millisecond },
		DeveloperTokenProvider: func(context.Context, bool) (string, time.Time, error) {
			return makeTestJWT("WebPlayKid", time.Now().Add(6*time.Hour)), time.Time{}, nil
		},
	})

	start := time.Now()
	playlist, err := c.WebPlayback(context.Background(), "user-tok", "12345")
	elapsed := time.Since(start)
	if err != nil {
		t.Fatalf("WebPlayback after 429 retry failed: %v", err)
	}
	if playlist != "https://cdn.example/aac.m3u8" {
		t.Fatalf("playlist = %q", playlist)
	}
	if hits.Load() != 2 {
		t.Fatalf("hits = %d, want 2", hits.Load())
	}
	if elapsed < 20*time.Millisecond {
		t.Fatalf("429 cooldown was not honored (elapsed %v)", elapsed)
	}
	// Verify POST body was rewound via GetBody on the 429 retry.
	if len(receivedBodies) != 2 || receivedBodies[0] != receivedBodies[1] || !strings.Contains(receivedBodies[1], `"12345"`) {
		t.Fatalf("POST bodies across 429 retry = %q", receivedBodies)
	}

	// Verify Penalize clamps oversized Retry-After to MaxCooldown (60s).
	gate := NewRequestGate(2, 10, 10)
	gate.Penalize(10 * time.Minute)
	gate.cooldownMu.Lock()
	remaining := time.Until(gate.cooldownUntil)
	gate.cooldownMu.Unlock()
	if remaining > MaxCooldown+time.Second || remaining < MaxCooldown-2*time.Second {
		t.Fatalf("clamped cooldown = %v, want ~%v", remaining, MaxCooldown)
	}
}

func TestScrapeWebTokenIndexDashAndWebPlayKidAnd401Retry(t *testing.T) {
	decoyJWT := makeTestJWT("OtherKid", time.Now().Add(2*time.Hour))
	token1 := makeTestJWT("WebPlayKid", time.Now().Add(6*time.Hour))
	token2 := makeTestJWT("WebPlayKid", time.Now().Add(8*time.Hour))
	var scrapeCount atomic.Int32
	var apiCalls atomic.Int32

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/":
			// Includes both index- and index~ scripts; first bundle has no JWT, second has decoy + WebPlayKid.
			_, _ = w.Write([]byte(`<script src="/assets/index-empty123.js"></script><script src="/assets/index~main456.js"></script>`))
		case "/assets/index-empty123.js":
			_, _ = w.Write([]byte(`console.log("no token here");`))
		case "/assets/index~main456.js":
			n := scrapeCount.Add(1)
			tok := token1
			if n >= 2 {
				tok = token2
			}
			_, _ = fmt.Fprintf(w, `const build="2644.9.0-external"; const decoy="%s"; const real="%s";`, decoyJWT, tok)
		case "/v1/me/storefront":
			n := apiCalls.Add(1)
			if n == 1 {
				if r.Header.Get("Authorization") != "Bearer "+token1 {
					t.Errorf("first call auth = %q, want token1", r.Header.Get("Authorization"))
				}
				w.WriteHeader(http.StatusUnauthorized)
				return
			}
			if r.Header.Get("Authorization") != "Bearer "+token2 {
				t.Errorf("retry auth = %q, want token2", r.Header.Get("Authorization"))
			}
			_, _ = w.Write([]byte(`{"data":[{"id":"jp"}]}`))
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	c := NewClient(Config{
		APIBase:           srv.URL,
		WebPlayerBase:     srv.URL,
		AllowInsecureHTTP: true,
	})

	sf, err := c.AccountStorefront(context.Background(), "mut-1")
	if err != nil {
		t.Fatalf("AccountStorefront failed: %v", err)
	}
	if sf != "jp" {
		t.Fatalf("storefront = %q, want jp", sf)
	}
	if scrapeCount.Load() != 2 || apiCalls.Load() != 2 {
		t.Fatalf("scrapes=%d apiCalls=%d, want 2 and 2", scrapeCount.Load(), apiCalls.Load())
	}
	if got := c.WebBuild(); got != "2644.9.0-external" {
		t.Fatalf("WebBuild() = %q, want 2644.9.0-external", got)
	}
	if exp, ok := ParseJWTExpiry(token1); !ok || time.Until(exp) < 5*time.Hour {
		t.Fatalf("ParseJWTExpiry = %v, %v", exp, ok)
	}
}

func TestAccountStorefrontMultiAccountMapIsolation(t *testing.T) {
	var hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		switch r.Header.Get("Media-User-Token") {
		case "token-us":
			_, _ = w.Write([]byte(`{"data":[{"id":"us"}]}`))
		case "token-jp":
			_, _ = w.Write([]byte(`{"data":[{"id":"jp"}]}`))
		default:
			w.WriteHeader(http.StatusForbidden)
		}
	}))
	defer srv.Close()

	c := NewClient(Config{
		APIBase:           srv.URL,
		AllowInsecureHTTP: true,
		DeveloperTokenProvider: func(context.Context, bool) (string, time.Time, error) {
			return makeTestJWT("WebPlayKid", time.Now().Add(6*time.Hour)), time.Time{}, nil
		},
	})

	// Interleave two accounts repeatedly; each should only call Apple once.
	for i := 0; i < 4; i++ {
		if sf, err := c.AccountStorefront(context.Background(), "token-us"); err != nil || sf != "us" {
			t.Fatalf("iter %d us = %q, %v", i, sf, err)
		}
		if sf, err := c.AccountStorefront(context.Background(), "token-jp"); err != nil || sf != "jp" {
			t.Fatalf("iter %d jp = %q, %v", i, sf, err)
		}
	}
	if hits.Load() != 2 {
		t.Fatalf("storefront HTTP hits = %d, want 2 (no single-slot cache thrashing)", hits.Load())
	}
}

func TestWebPlaybackAndLicenseFailureTypeSemantics(t *testing.T) {
	var responseBody string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("X-Apple-Music-User-Token") != "mut" {
			t.Errorf("missing X-Apple-Music-User-Token")
		}
		_, _ = w.Write([]byte(responseBody))
	}))
	defer srv.Close()

	c := NewClient(Config{
		WebPlaybackURL:    srv.URL,
		WebLicenseURL:     srv.URL,
		AllowInsecureHTTP: true,
		DeveloperTokenProvider: func(context.Context, bool) (string, time.Time, error) {
			return makeTestJWT("WebPlayKid", time.Now().Add(6*time.Hour)), time.Time{}, nil
		},
	})

	// 2002 => token rejected, NOT region unavailable.
	responseBody = `{"failureType":"2002","customerMessage":"Session expired"}`
	_, err := c.WebPlayback(context.Background(), "mut", "111")
	if !IsUserTokenRejected(err) || IsRegionUnavailable(err) || !strings.Contains(err.Error(), "Session expired") {
		t.Fatalf("2002 err = %v (rejected=%v region=%v)", err, IsUserTokenRejected(err), IsRegionUnavailable(err))
	}

	// 3076 & 3077 => region unavailable, NOT token rejected!
	for _, ft := range []string{`3076`, `"3077"`} {
		responseBody = fmt.Sprintf(`{"failureType":%s,"customerMessage":"Not available in this storefront"}`, ft)
		_, err = c.WebPlayback(context.Background(), "mut", "111")
		if IsUserTokenRejected(err) {
			t.Fatalf("failureType %s must NOT be classified as UserTokenRejected: %v", ft, err)
		}
		if !IsRegionUnavailable(err) || !strings.Contains(err.Error(), "Not available in this storefront") {
			t.Fatalf("failureType %s err = %v (region=%v)", ft, err, IsRegionUnavailable(err))
		}
	}

	// Fallback to 28:ctrp256 flavor asset URL.
	responseBody = `{"songList":[{"assets":[{"flavor":"28:ctrp256","URL":"https://cdn.example/flavor.m3u8"}]}]}`
	got, err := c.WebPlayback(context.Background(), "mut", "111")
	if err != nil || got != "https://cdn.example/flavor.m3u8" {
		t.Fatalf("flavor fallback = %q, %v", got, err)
	}

	// License success.
	responseBody = `{"license":"BASE64LIC"}`
	lic, err := c.License(context.Background(), "mut", "111", "CHAL", "data:text/plain;base64,AAA")
	if err != nil || lic != "BASE64LIC" {
		t.Fatalf("License = %q, %v", lic, err)
	}
}

func TestSongLyricsSyllableFallbackAndConfigurableScript(t *testing.T) {
	var seenQueries []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		seenQueries = append(seenQueries, r.URL.Path+"?"+r.URL.RawQuery)
		switch r.URL.Path {
		case "/v1/catalog/jp/songs/100/syllable-lyrics":
			w.WriteHeader(http.StatusNotFound)
		case "/v1/catalog/jp/songs/100/lyrics":
			_, _ = w.Write([]byte(`{"data":[{"attributes":{"ttml":"<tt><body><p begin=\"1\">fallback</p></body></tt>"}}]}`))
		case "/v1/catalog/jp/songs/200/syllable-lyrics":
			_, _ = w.Write([]byte(`{"data":[{"attributes":{"ttmlLocalizations":"<tt><body><p begin=\"1\">word</p></body></tt>"}}]}`))
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	c := NewClient(Config{
		APIBase:           srv.URL,
		AllowInsecureHTTP: true,
		DeveloperTokenProvider: func(context.Context, bool) (string, time.Time, error) {
			return makeTestJWT("WebPlayKid", time.Now().Add(6*time.Hour)), time.Time{}, nil
		},
	})

	// 1. Syllable 404 falls back automatically to /lyrics, honoring custom lang + script.
	doc, err := c.SongLyrics(context.Background(), "mut", "jp", "100", LyricsOptions{Language: "zh-Hans-CN", Script: "ja-Latn"})
	if err != nil || !strings.Contains(doc, "fallback") {
		t.Fatalf("fallback SongLyrics = %q, %v", doc, err)
	}
	if len(seenQueries) != 2 || !strings.Contains(seenQueries[0], "l%5Bscript%5D=ja-Latn") || !strings.Contains(seenQueries[1], "/lyrics?") {
		t.Fatalf("queries = %q", seenQueries)
	}

	// 2. Empty script omits l[script].
	seenQueries = nil
	doc, err = c.SongLyrics(context.Background(), "mut", "jp", "200", LyricsOptions{Language: "en-US"})
	if err != nil || !strings.Contains(doc, "word") {
		t.Fatalf("direct syllable SongLyrics = %q, %v", doc, err)
	}
	if len(seenQueries) != 1 || strings.Contains(seenQueries[0], "script") {
		t.Fatalf("empty script should omit l[script], got %q", seenQueries)
	}
}

func TestSongLyricsFallbackErrorHandling(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/v1/catalog/us/songs/1/syllable-lyrics":
			w.WriteHeader(http.StatusNotFound)
		case "/v1/catalog/us/songs/1/lyrics":
			w.WriteHeader(http.StatusForbidden)
		case "/v1/catalog/us/songs/2/syllable-lyrics":
			_, _ = w.Write([]byte(`{"data":[]}`))
		case "/v1/catalog/us/songs/2/lyrics":
			w.WriteHeader(http.StatusInternalServerError)
		case "/v1/catalog/us/songs/3/syllable-lyrics":
			w.WriteHeader(http.StatusNotFound)
		case "/v1/catalog/us/songs/3/lyrics":
			_, _ = w.Write([]byte(`{"data":[]}`))
		case "/v1/catalog/us/songs/4/syllable-lyrics":
			_, _ = w.Write([]byte(`{"data":[]}`))
		case "/v1/catalog/us/songs/4/lyrics":
			w.WriteHeader(http.StatusNotFound)
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	c := NewClient(Config{
		APIBase:           srv.URL,
		AllowInsecureHTTP: true,
		DeveloperTokenProvider: func(context.Context, bool) (string, time.Time, error) {
			return makeTestJWT("WebPlayKid", time.Now().Add(6*time.Hour)), time.Time{}, nil
		},
	})

	// 404 on syllable-lyrics + 403 on lyrics -> return 403 (token rejected), not 404.
	if _, err := c.SongLyrics(context.Background(), "mut", "us", "1", LyricsOptions{}); !IsUserTokenRejected(err) || IsNotFound(err) {
		t.Fatalf("404->403 err = %v, want token-rejected 403", err)
	}

	// Empty on syllable-lyrics + 500 on lyrics -> return 500, not ErrNoLyrics.
	if _, err := c.SongLyrics(context.Background(), "mut", "us", "2", LyricsOptions{}); err == nil || errors.Is(err, ErrNoLyrics) {
		t.Fatalf("empty->500 err = %v, want 500 error", err)
	}

	// 404 on syllable-lyrics + empty on lyrics -> preserve original 404.
	if _, err := c.SongLyrics(context.Background(), "mut", "us", "3", LyricsOptions{}); !IsNotFound(err) {
		t.Fatalf("404->empty err = %v, want original 404", err)
	}

	// Empty on syllable-lyrics + 404 on lyrics -> preserve original ErrNoLyrics.
	if _, err := c.SongLyrics(context.Background(), "mut", "us", "4", LyricsOptions{}); !errors.Is(err, ErrNoLyrics) {
		t.Fatalf("empty->404 err = %v, want original ErrNoLyrics", err)
	}
}

func TestSongsBatchChunkingCatalogAndMotionArtwork(t *testing.T) {
	var batchCounts []int
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/v1/catalog/us/songs":
			ids := strings.Split(r.URL.Query().Get("ids"), ",")
			batchCounts = append(batchCounts, len(ids))
			data := make([]map[string]any, 0, len(ids))
			for _, id := range ids {
				data = append(data, map[string]any{
					"id":   id,
					"type": "songs",
					"attributes": map[string]any{
						"name":        "Song " + id,
						"audioTraits": []string{"lossless"},
					},
				})
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"data": data})
		case "/v1/catalog/us/albums/99":
			if r.URL.Query().Get("extend") == "editorialVideo" {
				_, _ = w.Write([]byte(`{"data":[{"attributes":{"editorialVideo":{"motionDetailSquare":{"video":"https://mvod.example/sq.m3u8","previewFrame":{"bgColor":"112233"}},"motionTallVideo3x4":{"video":"https://mvod.example/tall.m3u8"}}}}]}`))
				return
			}
			w.WriteHeader(http.StatusNotFound)
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	c := NewClient(Config{
		APIBase:           srv.URL,
		AllowInsecureHTTP: true,
		DeveloperTokenProvider: func(context.Context, bool) (string, time.Time, error) {
			return makeTestJWT("WebPlayKid", time.Now().Add(6*time.Hour)), time.Time{}, nil
		},
	})

	// 305 unique IDs (+ 1 duplicate) -> 2 requests of 300 and 5.
	ids := make([]string, 0, 306)
	for i := 1; i <= 305; i++ {
		ids = append(ids, fmt.Sprintf("%d", i))
	}
	ids = append(ids, "1") // duplicate
	songs, err := c.SongsBatch(context.Background(), "us", ids)
	if err != nil {
		t.Fatalf("SongsBatch failed: %v", err)
	}
	if len(songs) != 305 || len(batchCounts) != 2 || batchCounts[0] != 300 || batchCounts[1] != 5 {
		t.Fatalf("songs=%d batchCounts=%v", len(songs), batchCounts)
	}
	if songs[0].ID != "1" || songs[304].ID != "305" {
		t.Fatalf("order not preserved: first=%q last=%q", songs[0].ID, songs[304].ID)
	}

	motion, err := c.MotionArtwork(context.Background(), "us", "99")
	if err != nil || motion.Square != "https://mvod.example/sq.m3u8" || motion.Tall != "https://mvod.example/tall.m3u8" || motion.SquareColors.BgColor != "112233" {
		t.Fatalf("MotionArtwork = %+v, %v", motion, err)
	}

	// ParseURL & FormatArtworkURL checks.
	parsed, err := ParseURL("https://music.apple.com/jp/album/my-album/100?i=200", "song")
	if err != nil || parsed.Storefront != "jp" || parsed.Type != TypeSong || parsed.ID != "200" || parsed.TrackID != "200" {
		t.Fatalf("ParseURL = %+v, %v", parsed, err)
	}
	if got := FormatArtworkURL("https://is1.mzstatic.com/{w}x{h}bb.jpg", "png", "1400x1400"); got != "https://is1.mzstatic.com/1400x1400bb.png" {
		t.Fatalf("FormatArtworkURL = %q", got)
	}
}

func TestEnhancedHLSSatisfiesMaxRate(t *testing.T) {
	const master48 = `#EXTM3U
#EXT-X-MEDIA:TYPE=AUDIO,GROUP-ID="audio-alac-stereo-48000-24",SAMPLE-RATE="48000",BIT-DEPTH="24"
#EXT-X-STREAM-INF:BANDWIDTH=1800000,CODECS="alac",AUDIO="audio-alac-stereo-48000-24"
alac48.m3u8
`
	const master96 = master48 + `#EXT-X-MEDIA:TYPE=AUDIO,GROUP-ID="audio-alac-stereo-96000-24",SAMPLE-RATE="96000",BIT-DEPTH="24"
#EXT-X-STREAM-INF:BANDWIDTH=3600000,CODECS="alac",AUDIO="audio-alac-stereo-96000-24"
alac96.m3u8
`
	const master192 = master96 + `#EXT-X-MEDIA:TYPE=AUDIO,GROUP-ID="audio-alac-stereo-192000-24",SAMPLE-RATE="192000",BIT-DEPTH="24"
#EXT-X-STREAM-INF:BANDWIDTH=7200000,CODECS="alac",AUDIO="audio-alac-stereo-192000-24"
alac192.m3u8
`
	const masterAACOnly = `#EXTM3U
#EXT-X-STREAM-INF:BANDWIDTH=256000,CODECS="mp4a.40.2",AUDIO="audio-stereo-256"
aac.m3u8
`

	tests := []struct {
		name              string
		m3u8              string
		maxRate, maxDepth int
		want              bool
	}{
		{"48k satisfies 48k/24 cap", master48, 48000, 24, true},
		{"48k does not satisfy 96k/24 cap", master48, 96000, 24, false},
		{"48k does not satisfy uncapped hires", master48, 0, 0, false},
		{"96k satisfies 96k/24 cap", master96, 96000, 24, true},
		{"96k satisfies 48k/24 cap", master96, 48000, 24, true},
		{"96k does not satisfy 192k cap", master96, 192000, 24, false},
		{"192k satisfies uncapped hires", master192, 0, 0, true},
		{"aac only never satisfies ALAC", masterAACOnly, 48000, 24, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := EnhancedHLSSatisfiesMaxRate(tt.m3u8, tt.maxRate, tt.maxDepth); got != tt.want {
				t.Fatalf("EnhancedHLSSatisfiesMaxRate = %v, want %v", got, tt.want)
			}
		})
	}
}

func TestResolveNextURLAndInitialHopSecurity(t *testing.T) {
	var evilHit atomic.Bool
	evilSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		evilHit.Store(true)
		w.WriteHeader(http.StatusOK)
	}))
	defer evilSrv.Close()

	staticToken := func(context.Context, bool) (string, time.Time, error) {
		return makeTestJWT("WebPlayKid", time.Now().Add(time.Hour)), time.Now().Add(time.Hour), nil
	}

	// Production-like HTTPS client (AllowInsecureHTTP=false).
	strictClient := NewClient(Config{
		DeveloperTokenProvider: staticToken,
	})

	// Relative path resolves against DefaultAPIBase (allowed HTTPS host).
	got, err := strictClient.resolveNextURL("/v1/catalog/us/albums/1/tracks?offset=100")
	if err != nil {
		t.Fatalf("relative next URL rejected: %v", err)
	}
	if got != DefaultAPIBase+"/v1/catalog/us/albums/1/tracks?offset=100" {
		t.Fatalf("relative next URL = %q", got)
	}

	// Absolute HTTPS URL on an allowed Apple API host succeeds.
	if _, err := strictClient.resolveNextURL("https://api.music.apple.com/v1/catalog/us/albums/1/tracks?offset=100"); err != nil {
		t.Fatalf("allowed HTTPS host rejected: %v", err)
	}

	// Non-HTTPS scheme on allowed host is blocked when AllowInsecureHTTP is false.
	if _, err := strictClient.resolveNextURL("http://amp-api.music.apple.com/v1/catalog/us/albums/1/tracks?offset=100"); !errors.Is(err, ErrDisallowedURL) {
		t.Fatalf("plaintext HTTP next URL err = %v, want ErrDisallowedURL", err)
	}

	// Absolute HTTPS URL to a disallowed host is blocked before any credentials leave the process.
	if _, err := strictClient.resolveNextURL("https://evil.example.com/v1/steal"); !errors.Is(err, ErrDisallowedURL) {
		t.Fatalf("off-host HTTPS next URL err = %v, want ErrDisallowedURL", err)
	}

	// Scheme-relative URL is blocked.
	if _, err := strictClient.resolveNextURL("//evil.example.com/v1/steal"); !errors.Is(err, ErrDisallowedURL) {
		t.Fatalf("scheme-relative next URL err = %v, want ErrDisallowedURL", err)
	}

	// End-to-end pagination test: page 1 returns a poisoned absolute `next` pointing to evilSrv.
	// Use a dedicated API host (localhost vs 127.0.0.1) so evilSrv is outside AllowedAPIHosts.
	var apiSrv *httptest.Server
	apiSrv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = fmt.Fprintf(w, `{"data":[{"id":"1","type":"albums","attributes":{"name":"A"},"relationships":{"tracks":{"data":[{"id":"10","type":"songs","attributes":{"name":"T1"}}],"next":%q}}}]}`, evilSrv.URL+"/steal")
	}))
	defer apiSrv.Close()

	// Override APIBase to localhost (allowed) while evilSrv runs on 127.0.0.1 (disallowed).
	localBase := strings.Replace(apiSrv.URL, "127.0.0.1", "localhost", 1)
	c := NewClient(Config{
		APIBase:                localBase,
		AllowInsecureHTTP:      true,
		DeveloperTokenProvider: staticToken,
		HTTPClient:             apiSrv.Client(),
	})

	_, err = c.Album(context.Background(), "us", "1")
	if !errors.Is(err, ErrDisallowedURL) {
		t.Fatalf("Album with poisoned pagination next err = %v, want ErrDisallowedURL", err)
	}
	if evilHit.Load() {
		t.Fatal("disallowed pagination host was contacted with credentials")
	}
}
