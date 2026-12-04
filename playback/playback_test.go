package playback

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/AMDL-Web/amcore-go/ampapi"
)

type captured struct {
	mu     sync.Mutex
	bodies []map[string]any
	paths  []string
}

func (c *captured) note(r *http.Request) {
	body := map[string]any{}
	if r.Body != nil {
		_ = json.NewDecoder(r.Body).Decode(&body)
	}
	c.mu.Lock()
	c.paths = append(c.paths, r.URL.String())
	c.bodies = append(c.bodies, body)
	c.mu.Unlock()
}

func (c *captured) all() []string {
	c.mu.Lock()
	defer c.mu.Unlock()
	return append([]string(nil), c.paths...)
}

func testResolver(t *testing.T, handler http.HandlerFunc, configure func(*Config)) (*Resolver, *httptest.Server) {
	t.Helper()
	ts := httptest.NewServer(handler)
	hc := ts.Client()
	cfg := Config{
		HTTPClient: hc,
		API: ampapi.NewClient(ampapi.Config{
			HTTPClient:        hc,
			APIBase:           ts.URL,
			WebPlaybackURL:    ts.URL + "/webPlayback",
			WebLicenseURL:     ts.URL + "/license",
			WebPlayerBase:     ts.URL,
			AllowInsecureHTTP: true,
			DeveloperTokenProvider: func(context.Context, bool) (string, time.Time, error) {
				return "dev", time.Now().Add(time.Hour), nil
			},
		}),
		MediaUserToken: func(context.Context, bool) (string, error) { return "user", nil },
		Storefront:     func(context.Context) (string, error) { return "us", nil },
		HelperBase:     func(context.Context) (string, error) { return ts.URL + "/s", nil },
	}
	if configure != nil {
		configure(&cfg)
	}
	r, err := New(cfg)
	if err != nil {
		t.Fatal(err)
	}
	return r, ts
}

func catalogAnswer(id string, traits []string, master string) map[string]any {
	return map[string]any{"data": []any{map[string]any{
		"id":         id,
		"type":       "songs",
		"attributes": map[string]any{"name": id, "audioTraits": traits, "extendedAssetUrls": map[string]any{"enhancedHls": master}},
	}}}
}

func TestResolveAACFromCacheRegistersWithAmhelper(t *testing.T) {
	dir := t.TempDir()
	st := state{
		AAC:      map[string]aacEntry{"100": {Media: "https://aod.example/audio.mp4", Key: strings.Repeat("00", 16), Seconds: 200.5}},
		AACOrder: []string{"100"},
		Audio:    map[string]audioEntry{},
		NoAudio:  map[string]int64{},
	}
	raw, _ := json.Marshal(st)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, stateFileName), raw, 0o600); err != nil {
		t.Fatal(err)
	}
	rec := &captured{}
	r, ts := testResolver(t, func(w http.ResponseWriter, req *http.Request) {
		rec.note(req)
		if req.URL.Path == "/s/aac/100" {
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"loudness":{"lkfs":-10,"peak":0.8}}`))
			return
		}
		http.NotFound(w, req)
	}, func(cfg *Config) { cfg.CacheDir = dir })
	defer ts.Close()

	stream, err := r.Resolve(context.Background(), Request{ID: "100", Kind: KindCatalog, Quality: "high"})
	if err != nil {
		t.Fatal(err)
	}
	if stream.URL != ts.URL+"/s/aac/100.m4a" || stream.Codec != "aac" || stream.Quality != "high" || stream.Duration != 200500*time.Millisecond {
		t.Fatalf("stream %+v", stream)
	}
	if len(rec.all()) != 1 || rec.bodies[0]["media"] != "https://aod.example/audio.mp4" || rec.bodies[0]["seconds"] != 200.5 {
		t.Fatalf("helper calls %v body %+v", rec.all(), rec.bodies[0])
	}
}

// A Widevine content key kept by KID is used when the song's own entry was
// evicted or never written, so webPlayback and the playlist still answer the
// media URL but the license server is not asked again.
func TestResolveAACUsesWidevineKeyCachedByKID(t *testing.T) {
	dir := t.TempDir()
	const keyHex = "01010101010101010101010101010101"
	st := state{
		Widevine:      map[string]string{"00000000000000000000000000000000": keyHex},
		WidevineOrder: []string{"00000000000000000000000000000000"},
		Audio:         map[string]audioEntry{},
		NoAudio:       map[string]int64{},
	}
	raw, _ := json.Marshal(st)
	if err := os.WriteFile(filepath.Join(dir, stateFileName), raw, 0o600); err != nil {
		t.Fatal(err)
	}
	rec := &captured{}
	var serverURL string
	r, ts := testResolver(t, func(w http.ResponseWriter, req *http.Request) {
		rec.note(req)
		w.Header().Set("Content-Type", "application/json")
		switch req.URL.Path {
		case "/webPlayback":
			_ = json.NewEncoder(w).Encode(map[string]any{"songList": []any{map[string]any{"hls-playlist-url": serverURL + "/plist"}}})
		case "/plist":
			w.Header().Set("Content-Type", "application/vnd.apple.mpegurl")
			_, _ = w.Write([]byte(`#EXTM3U
#EXT-X-KEY:METHOD=SAMPLE-AES-CTR,URI="data:text/plain;base64,AAAAAAAAAAAAAAAAAAAAAA==",KEYFORMAT="urn:uuid:edef8ba9-79d6-4ace-a3c8-27dcd51d21ed"
#EXT-X-MAP:URI="track.mp4",BYTERANGE="800@0"
#EXTINF:10.0,
track.mp4
`))
		case "/license":
			t.Error("the license server was asked for a key already kept by KID")
			http.Error(w, "no", http.StatusTeapot)
		case "/s/aac/100":
			_ = json.NewEncoder(w).Encode(map[string]any{"loudness": map[string]any{"lkfs": -10, "peak": .8}})
		default:
			http.NotFound(w, req)
		}
	}, func(cfg *Config) { cfg.CacheDir = dir })
	serverURL = ts.URL
	defer ts.Close()

	stream, err := r.Resolve(context.Background(), Request{ID: "100", Kind: KindCatalog, Quality: "high"})
	if err != nil {
		t.Fatal(err)
	}
	if stream.URL != ts.URL+"/s/aac/100.m4a" {
		t.Fatalf("stream %+v", stream)
	}
	for _, path := range rec.all() {
		if strings.HasPrefix(path, "/license") {
			t.Fatalf("license asked: %v", rec.all())
		}
	}
	var registered map[string]any
	for _, body := range rec.bodies {
		if body["media"] != nil {
			registered = body
		}
	}
	if registered["key"] != keyHex {
		t.Fatalf("registered key %v in %+v", registered["key"], registered)
	}
	info, err := os.Stat(filepath.Join(dir, stateFileName))
	if err != nil {
		t.Fatalf("stat state file: %v", err)
	}
	if runtime.GOOS != "windows" && info.Mode().Perm() != 0o600 {
		t.Fatalf("state mode %v, want 0600", info.Mode())
	}
}

func TestResolveFairPlayUsesCatalogMasterAndCachesPositivePrepare(t *testing.T) {
	rec := &captured{}
	r, ts := testResolver(t, func(w http.ResponseWriter, req *http.Request) {
		rec.note(req)
		w.Header().Set("Content-Type", "application/json")
		switch {
		case req.URL.Path == "/v1/catalog/us/songs/100":
			_ = json.NewEncoder(w).Encode(catalogAnswer("100", []string{"lossless"}, "https://aod.example/master.m3u8"))
		case req.URL.Path == "/s/prepare/100":
			_ = json.NewEncoder(w).Encode(map[string]any{"sampleRate": 48000, "bitDepth": 24, "bandwidth": 1200000, "seconds": 201.25, "loudness": map[string]any{"lkfs": -11, "peak": .9}})
		default:
			http.NotFound(w, req)
		}
	}, func(cfg *Config) {
		cfg.WrapperEndpoint = func(context.Context) (Endpoint, error) { return Endpoint{URL: "wrapper", Mode: "remote"}, nil }
	})
	defer ts.Close()

	req := Request{ID: "100", Kind: KindCatalog, Quality: "lossless", Ahead: true}
	stream, err := r.Resolve(context.Background(), req)
	if err != nil {
		t.Fatal(err)
	}
	if stream.Quality != "lossless" || stream.Codec != "alac" || stream.SampleRate != 48000 || stream.Duration != 201250*time.Millisecond {
		t.Fatalf("stream %+v", stream)
	}
	var prepare *url.URL
	for _, raw := range rec.all() {
		if u, _ := url.Parse(raw); strings.HasPrefix(u.Path, "/s/prepare/") {
			prepare = u
		}
	}
	if prepare == nil {
		t.Fatalf("no prepare in %v", rec.all())
	}
	q := prepare.Query()
	if q.Get("master") != "https://aod.example/master.m3u8" || q.Get("maxRate") != "48000" || q.Get("maxBits") != "24" || q.Get("ahead") != "1" {
		t.Fatalf("prepare query %s", q)
	}
	before := len(rec.all())
	if _, err := r.Resolve(context.Background(), req); err != nil {
		t.Fatal(err)
	}
	if len(rec.all()) != before {
		t.Fatalf("positive prepare was not cached: %v", rec.all())
	}
}

func TestUploadResolveRegistersBlobstoreURL(t *testing.T) {
	rec := &captured{}
	r, ts := testResolver(t, func(w http.ResponseWriter, req *http.Request) {
		rec.note(req)
		w.Header().Set("Content-Type", "application/json")
		switch req.URL.Path {
		case "/webPlayback":
			_ = json.NewEncoder(w).Encode(map[string]any{"songList": []any{map[string]any{"assets": []any{map[string]any{
				"URL": "https://us-sd-blobstore.apple.com/upload.m4a", "metadata": map[string]any{"fileExtension": "m4a"},
			}}}}})
		case "/s/upload/i.up":
			_ = json.NewEncoder(w).Encode(map[string]any{"size": 1234})
		default:
			http.NotFound(w, req)
		}
	}, nil)
	defer ts.Close()
	stream, err := r.Resolve(context.Background(), Request{ID: "i.up", Kind: KindUpload, Quality: "hires"})
	if err != nil {
		t.Fatal(err)
	}
	if stream.URL != ts.URL+"/s/upload/i.up.m4a" || stream.Size != 1234 {
		t.Fatalf("stream %+v", stream)
	}
	if rec.bodies[1]["url"] != "https://us-sd-blobstore.apple.com/upload.m4a" {
		t.Fatalf("upload registration %+v", rec.bodies)
	}
}

func TestPlaybackFailureType3076IsRegionalUnavailability(t *testing.T) {
	r, ts := testResolver(t, func(w http.ResponseWriter, req *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{"failureType": "3076"})
	}, nil)
	defer ts.Close()
	_, err := r.Resolve(context.Background(), Request{ID: "100", Kind: KindCatalog, Quality: "high"})
	if err == nil || CodeOf(err) != "unavailable" || !InRegionError(err) {
		t.Fatalf("error %v code %q region %v", err, CodeOf(err), InRegionError(err))
	}
}

func TestQualityCandidates(t *testing.T) {
	ask := splitQuality("hires+headphones")
	if ask.level != "hires" || ask.atmos != "headphones" {
		t.Fatalf("ask %+v", ask)
	}
	cs := candidatesFor(ask, audioInfo{lossless: true, hiRes: true, atmos: true}, true)
	if len(cs) != 2 || cs[0].hlsKind != "binaural" || cs[1].codec != "alac" || !cs[1].deviceHint {
		t.Fatalf("candidates %+v", cs)
	}
	cs = candidatesFor(splitQuality("atmos-speakers"), audioInfo{}, false)
	if len(cs) != 1 || cs[0].quality != "atmos-downmix" {
		t.Fatalf("atmos candidates %+v", cs)
	}
}
