package motionvideo

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/AMDL-Web/amcore-go/hls"
)

const testMasterPlaylist = `#EXTM3U
#EXT-X-VERSION:7
#EXT-X-INDEPENDENT-SEGMENTS
#EXT-X-I-FRAME-STREAM-INF:BANDWIDTH=893943,CODECS="avc1.64001f",RESOLUTION=486x486,URI="iframe_486.m3u8"
#EXT-X-STREAM-INF:AVERAGE-BANDWIDTH=2067878,BANDWIDTH=2120834,VIDEO-RANGE=SDR,CODECS="avc1.64001f",FRAME-RATE=30.000,RESOLUTION=768x768
v768.m3u8
#EXT-X-STREAM-INF:BANDWIDTH=318785,CODECS="hvc1.2.20000000.L123.B0",FRAME-RATE=30.000,RESOLUTION=360x360
h360.m3u8
#EXT-X-STREAM-INF:BANDWIDTH=265024,CODECS="avc1.64001f",FRAME-RATE=30.000,RESOLUTION=360x360
v360.m3u8
#EXT-X-STREAM-INF:BANDWIDTH=1156729,CODECS="avc1.64001f",FRAME-RATE=30.000,RESOLUTION=486x486
v486b.m3u8
#EXT-X-STREAM-INF:BANDWIDTH=796401,CODECS="avc1.64001f",FRAME-RATE=30.000,RESOLUTION=486x486
v486a.m3u8
#EXT-X-STREAM-INF:BANDWIDTH=4052768,CODECS="avc1.640020",FRAME-RATE=30.000,RESOLUTION=1080x1080
v1080.m3u8
`

func TestFetchByBoundsAndShortSide(t *testing.T) {
	files := map[string][]byte{
		"https://example.test/a/master.m3u8": []byte(testMasterPlaylist),
		"https://example.test/a/v486a.m3u8": []byte(`#EXTM3U
#EXT-X-MAP:URI="seg.mp4",BYTERANGE="4@0"
#EXTINF:2.0,
#EXT-X-BYTERANGE:6@4
seg.mp4
`),
		"https://example.test/a/v486b.m3u8": []byte(`#EXTM3U
#EXT-X-MAP:URI="init.mp4"
#EXTINF:2.0,
s1.m4s
#EXTINF:2.0,
s2.m4s
`),
		"https://example.test/a/seg.mp4":  []byte("0123456789"),
		"https://example.test/a/init.mp4": []byte("INIT"),
		"https://example.test/a/s1.m4s":   []byte("SEG1"),
		"https://example.test/a/s2.m4s":   []byte("SEG2"),
	}
	get := func(u string) ([]byte, error) {
		b, ok := files[u]
		if !ok {
			return nil, fmt.Errorf("unexpected URL %s", u)
		}
		return b, nil
	}

	// PickVideoByBounds picks lowest bandwidth on tie -> v486a.m3u8.
	got, err := FetchByBounds("https://example.test/a/master.m3u8", 400, 400, 486, 486, get)
	if err != nil {
		t.Fatal(err)
	}
	if string(got) != "0123456789" {
		t.Fatalf("FetchByBounds = %q, want %q", got, "0123456789")
	}

	// PickVideoByShortSide picks highest bandwidth on tie -> v486b.m3u8.
	got, err = FetchByShortSide("https://example.test/a/master.m3u8", 400, get)
	if err != nil {
		t.Fatal(err)
	}
	if string(got) != "INITSEG1SEG2" {
		t.Fatalf("FetchByShortSide = %q, want %q", got, "INITSEG1SEG2")
	}

	// Bounds too small for any H.264 variant -> ErrNoVariant.
	if _, err := ChooseByBounds("https://example.test/a/master.m3u8", 100, 100, 200, 200, get); !errors.Is(err, ErrNoVariant) {
		t.Fatalf("ChooseByBounds = %v, want ErrNoVariant", err)
	}

	// Encrypted media playlist -> hls.ErrEncryptedStream.
	encGet := func(u string) ([]byte, error) {
		return []byte("#EXTM3U\n#EXT-X-KEY:METHOD=SAMPLE-AES,URI=\"skd://x\"\n#EXTINF:2,\ns.m4s\n"), nil
	}
	if _, err := FetchVariant(hls.VideoVariant{URI: "https://example.test/v.m3u8"}, encGet); !errors.Is(err, hls.ErrEncryptedStream) {
		t.Fatalf("encrypted FetchVariant = %v, want hls.ErrEncryptedStream", err)
	}
}

func TestDownloadVariantRangeAndFallback(t *testing.T) {
	payload := []byte("PREFIX_INIT_SEG1_SEG2_TRAILING")
	// Contiguous byte ranges: offset 7 len 5 ("INIT_") + offset 12 len 9 ("SEG1_SEG2") => 7..20 (14 bytes).
	mediaPlaylist := `#EXTM3U
#EXT-X-MAP:URI="clip.mp4",BYTERANGE="5@7"
#EXTINF:2.0,
#EXT-X-BYTERANGE:9@12
clip.mp4
`
	var rangeHeaderSeen string
	var force200 bool
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/master.m3u8":
			_, _ = w.Write([]byte(testMasterPlaylist))
		case "/v486a.m3u8", "/v486b.m3u8":
			_, _ = w.Write([]byte(mediaPlaylist))
		case "/clip.mp4":
			rangeHeaderSeen = r.Header.Get("Range")
			if !force200 && strings.HasPrefix(rangeHeaderSeen, "bytes=") {
				spec := strings.TrimPrefix(rangeHeaderSeen, "bytes=")
				a, b, _ := strings.Cut(spec, "-")
				start, _ := strconv.Atoi(a)
				end, _ := strconv.Atoi(b)
				w.WriteHeader(http.StatusPartialContent)
				_, _ = w.Write(payload[start : end+1])
				return
			}
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write(payload)
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	ctx := context.Background()

	// 1. Range request with 206 Partial Content.
	var buf bytes.Buffer
	v, n, err := DownloadByBounds(ctx, srv.Client(), srv.URL+"/master.m3u8", 400, 400, 486, 486, &buf, 0)
	if err != nil {
		t.Fatal(err)
	}
	if filepath.Base(v.URI) != "v486a.m3u8" {
		t.Fatalf("variant = %s, want v486a.m3u8", v.URI)
	}
	if rangeHeaderSeen != "bytes=7-20" {
		t.Fatalf("Range header = %q, want %q", rangeHeaderSeen, "bytes=7-20")
	}
	if n != 14 || buf.String() != "INIT_SEG1_SEG2" {
		t.Fatalf("downloaded %d bytes %q, want 14 %q", n, buf.String(), "INIT_SEG1_SEG2")
	}

	// 2. Server ignores Range and replies 200 OK -> client slices offset/length cleanly.
	force200 = true
	buf.Reset()
	v, n, err = DownloadByShortSide(ctx, srv.Client(), srv.URL+"/master.m3u8", 400, &buf, 0)
	if err != nil {
		t.Fatal(err)
	}
	if filepath.Base(v.URI) != "v486b.m3u8" {
		t.Fatalf("variant = %s, want v486b.m3u8", v.URI)
	}
	if n != 14 || buf.String() != "INIT_SEG1_SEG2" {
		t.Fatalf("200 fallback downloaded %d bytes %q, want 14 %q", n, buf.String(), "INIT_SEG1_SEG2")
	}

	// 3. Budget exceeded -> ErrFileTooLarge.
	buf.Reset()
	_, _, err = DownloadByBounds(ctx, srv.Client(), srv.URL+"/master.m3u8", 400, 400, 486, 486, &buf, 10)
	if !errors.Is(err, ErrFileTooLarge) {
		t.Fatalf("over-budget error = %v, want ErrFileTooLarge", err)
	}
}

func TestCacheLRUAndPaths(t *testing.T) {
	// nil cache safety
	var nilCache *Cache
	if _, ok := nilCache.Get("k"); ok {
		t.Fatal("nil cache Get returned true")
	}
	if _, ok := nilCache.GetPath("k"); ok {
		t.Fatal("nil cache GetPath returned true")
	}
	if err := nilCache.Put("k", []byte("x")); err != nil {
		t.Fatalf("nil cache Put error: %v", err)
	}
	nilCache.Trim()

	dir := t.TempDir()
	c := NewCache(dir, 250)
	if err := c.Put("a", make([]byte, 100)); err != nil {
		t.Fatal(err)
	}
	if _, err := c.PutReader("b", bytes.NewReader(make([]byte, 100))); err != nil {
		t.Fatal(err)
	}

	// Create one stale .part file and one fresh .part file.
	stalePart := filepath.Join(dir, "stale.part")
	freshPart := filepath.Join(dir, "fresh.part")
	if err := os.WriteFile(stalePart, make([]byte, 50), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(freshPart, make([]byte, 50), 0o600); err != nil {
		t.Fatal(err)
	}
	old := time.Now().Add(-time.Hour)
	_ = os.Chtimes(stalePart, old, old)
	_ = os.Chtimes(c.Path("a"), old, old)
	_ = os.Chtimes(c.Path("b"), old.Add(time.Minute), old.Add(time.Minute))

	// Touch "a" via GetPath so "b" becomes the oldest entry.
	p, ok := c.GetPath("a")
	if !ok || p != c.Path("a") {
		t.Fatalf("GetPath(a) = %q, %v", p, ok)
	}
	if err := c.Put("c", make([]byte, 100)); err != nil {
		t.Fatal(err)
	}

	_, hasA := c.Get("a")
	_, hasB := c.Get("b")
	_, hasC := c.Get("c")
	if !hasA || hasB || !hasC {
		t.Fatalf("after LRU trim: a=%v b=%v c=%v (want true, false, true)", hasA, hasB, hasC)
	}
	if _, err := os.Stat(stalePart); !os.IsNotExist(err) {
		t.Errorf("stale .part file was not swept: %v", err)
	}
	if _, err := os.Stat(freshPart); err != nil {
		t.Errorf("fresh .part file should not be swept: %v", err)
	}
}
