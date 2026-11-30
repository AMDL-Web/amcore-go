package amhelper

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	mp4ff "github.com/Eyevinn/mp4ff/mp4"
)

func TestSongDecryptSampleFallbackEndToEnd(t *testing.T) {
	_, ct, pt := loadFairPlayGolden(t)
	const nSamples = 6
	mp4Data, headLen := buildEncryptedFairPlayMP4(t, ct, nSamples)

	var keyHits, decryptHits atomic.Int32
	mockWrap := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/status":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"code": 0,
				"data": map[string]any{
					"ready":   true,
					"regions": []string{"us"},
					"capabilities": map[string]bool{
						"key":           false,
						"decryptSample": true,
					},
				},
			})
		case "/m3u8":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"code": 0,
				"data": map[string]any{"m3u8": "https://aod.itunes.apple.com/master.m3u8"},
			})
		case "/key":
			keyHits.Add(1)
			http.NotFound(w, r)
		case "/decrypt-sample":
			decryptHits.Add(1)
			var req struct {
				AdamID string `json:"adamId"`
				URI    string `json:"uri"`
				Sample string `json:"sample"`
			}
			if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
				t.Errorf("decode /decrypt-sample: %v", err)
			}
			raw, err := base64.StdEncoding.DecodeString(req.Sample)
			if err != nil {
				t.Errorf("decode base64: %v", err)
			}
			if !bytes.Equal(raw, ct) {
				t.Errorf("ciphertext len=%d mismatch golden len=%d", len(raw), len(ct))
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"code": 0,
				"data": map[string]any{
					"adamId":         req.AdamID,
					"keyUri":         req.URI,
					"decryptedBytes": len(pt) &^ 15,
					"sample":         base64.StdEncoding.EncodeToString(pt),
				},
			})
		default:
			http.NotFound(w, r)
		}
	}))
	defer mockWrap.Close()

	master := `#EXTM3U
#EXT-X-MEDIA:TYPE=AUDIO,GROUP-ID="audio-alac-stereo-48000-24",NAME="ALAC48",SAMPLE-RATE=48000,BIT-DEPTH=24
#EXT-X-STREAM-INF:AVERAGE-BANDWIDTH=1500000,BANDWIDTH=1600000,AUDIO="audio-alac-stereo-48000-24"
alac48.m3u8
`
	media := fmt.Sprintf(`#EXTM3U
#EXT-X-TARGETDURATION:15
#EXT-X-KEY:METHOD=SAMPLE-AES,URI="skd://itunes.apple.com/P000000000/s1/e1",KEYFORMAT="com.apple.streamingkeydelivery"
#EXT-X-MAP:URI="song.mp4",BYTERANGE="%d@0"
#EXT-X-KEY:METHOD=SAMPLE-AES,URI="skd://itunes.apple.com/1720704575/c23",KEYFORMAT="com.apple.streamingkeydelivery"
#EXTINF:1.67,
#EXT-X-BYTERANGE:%d@%d
song.mp4
#EXT-X-ENDLIST
`, headLen, len(mp4Data)-headLen, headLen)

	mockCDN := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/master.m3u8":
			_, _ = w.Write([]byte(master))
		case "/alac48.m3u8":
			_, _ = w.Write([]byte(media))
		case "/song.mp4":
			http.ServeContent(w, r, "song.mp4", time.Time{}, bytes.NewReader(mp4Data))
		default:
			http.NotFound(w, r)
		}
	}))
	defer mockCDN.Close()

	srv, err := Start(Config{
		Wrapper: mockWrap.URL,
		Cache:   t.TempDir(),
		Apple:   mockCDN.URL,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer srv.Close()

	// /prepare should succeed without touching /key.
	prepResp, err := http.Get(srv.BaseURL() + "/prepare/1720704575?device=1")
	if err != nil || prepResp.StatusCode != http.StatusOK {
		t.Fatalf("GET /prepare = (%v, %v)", prepResp, err)
	}
	prepResp.Body.Close()
	if keyHits.Load() != 0 {
		t.Fatalf("/prepare hit /key %d times, want 0", keyHits.Load())
	}

	// /song should stream decrypted ALAC samples via POST /decrypt-sample.
	songResp, err := http.Get(srv.BaseURL() + "/song/1720704575.m4a?device=1")
	if err != nil || songResp.StatusCode != http.StatusOK {
		t.Fatalf("GET /song = (%v, %v)", songResp, err)
	}
	body, err := io.ReadAll(songResp.Body)
	songResp.Body.Close()
	if err != nil {
		t.Fatal(err)
	}
	if keyHits.Load() != 0 {
		t.Fatalf("/song hit /key %d times, want 0", keyHits.Load())
	}
	if decryptHits.Load() != nSamples {
		t.Fatalf("/decrypt-sample hits = %d, want %d", decryptHits.Load(), nSamples)
	}

	parsed, err := mp4ff.DecodeFile(bytes.NewReader(body))
	if err != nil {
		t.Fatalf("decode decrypted mp4: %v", err)
	}
	if len(parsed.Segments) == 0 || len(parsed.Segments[0].Fragments) == 0 {
		t.Fatal("decrypted mp4 has no fragments")
	}
	trex := parsed.Init.Moov.Mvex.Trex
	var gotSamples int
	for _, seg := range parsed.Segments {
		for _, frag := range seg.Fragments {
			samples, err := frag.GetFullSamples(trex)
			if err != nil {
				t.Fatal(err)
			}
			for _, s := range samples {
				if !bytes.Equal(s.Data, pt) {
					t.Fatalf("sample %d mismatch golden plaintext", gotSamples)
				}
				gotSamples++
			}
		}
	}
	if gotSamples != nSamples {
		t.Fatalf("got %d decrypted samples, want %d", gotSamples, nSamples)
	}
}
