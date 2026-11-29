package amhelper

import (
	"bufio"
	"bytes"
	"context"
	"crypto/aes"
	"crypto/cipher"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"image"
	"image/color"
	"image/jpeg"
	"image/png"
	"io"
	"math"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	ammp4 "github.com/AMDL-Web/amcore-go/mp4"
	"github.com/AMDL-Web/amcore-go/wrapper"
	mp4ff "github.com/Eyevinn/mp4ff/mp4"
)

func loadFairPlayGolden(t *testing.T) (tmplJSON, ct, pt []byte) {
	t.Helper()
	read := func(ext string) []byte {
		b, err := os.ReadFile(filepath.Join("..", "fairplay", "testdata", "track_1720704575_s1."+ext))
		if err != nil {
			t.Fatalf("read golden .%s: %v", ext, err)
		}
		return b
	}
	return read("json"), read("ct"), read("pt")
}

func makeLoudnessBox(lkfsCode byte, truePeak uint16) []byte {
	// Version 1, 1 set, eq=0, downmix=0, drc=0, samplePeak=0, truePeak, 1 measurement (programLoudness)
	peaks := uint32(truePeak & 0xfff)
	return []byte{
		1, 0, 0, 0, 1,
		0, 0, 0,
		byte(peaks >> 16), byte(peaks >> 8), byte(peaks),
		0x23, 1, 1, lkfsCode, 0x23,
	}
}

func mp4Box(typ string, payload []byte) []byte {
	out := make([]byte, 8+len(payload))
	binary.BigEndian.PutUint32(out[0:4], uint32(len(out)))
	copy(out[4:8], typ)
	copy(out[8:], payload)
	return out
}

func appendLudtToInit(t *testing.T, initBytes []byte, trackLKFS, albumLKFS byte, trackPeak, albumPeak uint16) []byte {
	t.Helper()
	// Decode ftyp + moov, inject raw udta/ludt box into first trak by rebuilding moov/trak sizes.
	ludt := mp4Box("ludt", append(mp4Box("tlou", makeLoudnessBox(trackLKFS, trackPeak)), mp4Box("alou", makeLoudnessBox(albumLKFS, albumPeak))...))
	udta := mp4Box("udta", ludt)

	// Locate moov and first trak inside initBytes.
	ftypSize := int(binary.BigEndian.Uint32(initBytes[0:4]))
	moov := initBytes[ftypSize:]
	moovBody := moov[8:]
	var newMoovBody []byte
	injected := false
	for pos := 0; pos < len(moovBody); {
		sz := int(binary.BigEndian.Uint32(moovBody[pos : pos+4]))
		typ := string(moovBody[pos+4 : pos+8])
		box := moovBody[pos : pos+sz]
		if typ == "trak" && !injected {
			injected = true
			trakBody := append(bytes.Clone(box[8:]), udta...)
			newMoovBody = append(newMoovBody, mp4Box("trak", trakBody)...)
		} else {
			newMoovBody = append(newMoovBody, box...)
		}
		pos += sz
	}
	return append(bytes.Clone(initBytes[:ftypSize]), mp4Box("moov", newMoovBody)...)
}

func buildEncryptedFairPlayMP4(t *testing.T, ct []byte, samples int) (fullMP4 []byte, headLen int) {
	t.Helper()
	init := mp4ff.CreateEmptyInit()
	trak := init.AddEmptyTrack(44100, "audio", "und")
	entry := mp4ff.NewAudioSampleEntryBox("enca")
	sinf := &mp4ff.SinfBox{}
	sinf.AddChild(&mp4ff.FrmaBox{DataFormat: "alac"})
	sinf.AddChild(&mp4ff.SchmBox{SchemeType: "cbcs", SchemeVersion: 0x00010000})
	schi := &mp4ff.SchiBox{}
	schi.AddChild(&mp4ff.TencBox{
		Version:               1,
		DefaultCryptByteBlock: 1,
		DefaultIsProtected:    1,
		DefaultKID:            make(mp4ff.UUID, 16),
		DefaultConstantIV:     make([]byte, 16),
	})
	sinf.AddChild(schi)
	entry.AddChild(sinf)
	trak.Mdia.Minf.Stbl.Stsd.AddChild(entry)
	trak.Mdia.Minf.Stbl.Stsd.AddChild(entry)

	var initBuf bytes.Buffer
	if err := init.Encode(&initBuf); err != nil {
		t.Fatal(err)
	}
	// Track -16 LKFS (167), Album -13.75 LKFS (176), peaks -4.4375 dB (782), -2.71875 dB (727).
	head := appendLudtToInit(t, initBuf.Bytes(), 167, 176, 782, 727)

	var out bytes.Buffer
	out.Write(head)
	frag, err := mp4ff.CreateFragment(1, trak.Tkhd.TrackID)
	if err != nil {
		t.Fatal(err)
	}
	frag.Moof.Traf.Tfhd.Flags |= mp4ff.TfhdSampleDescriptionIndexPresentFlag
	frag.Moof.Traf.Tfhd.SampleDescriptionIndex = 2
	var dt uint64
	for range samples {
		frag.AddFullSample(mp4ff.FullSample{
			Sample:     mp4ff.NewSample(mp4ff.SyncSampleFlags, 4096, uint32(len(ct)), 0),
			DecodeTime: dt,
			Data:       bytes.Clone(ct),
		})
		dt += 4096
	}
	if err := frag.Encode(&out); err != nil {
		t.Fatal(err)
	}
	return out.Bytes(), len(head)
}

func buildEncryptedCENCMP4(t *testing.T, key []byte, samples int) ([]byte, [][]byte) {
	t.Helper()
	init := mp4ff.CreateEmptyInit()
	trak := init.AddEmptyTrack(44100, "audio", "und")
	entry := mp4ff.NewAudioSampleEntryBox("enca")
	sinf := &mp4ff.SinfBox{}
	sinf.AddChild(&mp4ff.FrmaBox{DataFormat: "mp4a"})
	sinf.AddChild(&mp4ff.SchmBox{SchemeType: "cenc", SchemeVersion: 0x00010000})
	schi := &mp4ff.SchiBox{}
	schi.AddChild(&mp4ff.TencBox{
		Version:                1,
		DefaultIsProtected:     1,
		DefaultPerSampleIVSize: 8,
		DefaultKID:             make(mp4ff.UUID, 16),
	})
	sinf.AddChild(schi)
	entry.AddChild(sinf)
	trak.Mdia.Minf.Stbl.Stsd.AddChild(entry)

	var initBuf bytes.Buffer
	if err := init.Encode(&initBuf); err != nil {
		t.Fatal(err)
	}
	// Track -5 LKFS (211), Album -5 LKFS (211).
	head := appendLudtToInit(t, initBuf.Bytes(), 211, 211, 645, 645)

	block, err := aes.NewCipher(key)
	if err != nil {
		t.Fatal(err)
	}
	frag, err := mp4ff.CreateFragment(1, trak.Tkhd.TrackID)
	if err != nil {
		t.Fatal(err)
	}
	senc := mp4ff.CreateSencBox()
	senc.SetPerSampleIVSize(8)
	var expected [][]byte
	var dt uint64
	for i := range samples {
		plain := make([]byte, 48)
		plain[0] = 0x20
		for j := 1; j < len(plain); j++ {
			plain[j] = byte(i + j)
		}
		expected = append(expected, bytes.Clone(plain))
		iv8 := []byte{0, 0, 0, 0, 0, 0, 0, byte(i + 1)}
		var iv16 [16]byte
		copy(iv16[:], iv8)
		ct := bytes.Clone(plain)
		cipher.NewCTR(block, iv16[:]).XORKeyStream(ct, ct)
		frag.AddFullSample(mp4ff.FullSample{
			Sample:     mp4ff.NewSample(mp4ff.SyncSampleFlags, 1024, uint32(len(ct)), 0),
			DecodeTime: dt,
			Data:       ct,
		})
		if err := senc.AddSample(mp4ff.SencSample{IV: iv8}); err != nil {
			t.Fatal(err)
		}
		dt += 1024
	}
	frag.Moof.Traf.AddChild(senc)

	var out bytes.Buffer
	out.Write(head)
	if err := frag.Encode(&out); err != nil {
		t.Fatal(err)
	}
	return out.Bytes(), expected
}

func TestHealthStatusAccountsTokenWakeAndSetWrapper(t *testing.T) {
	tmplJSON, _, _ := loadFairPlayGolden(t)
	var sawAuth atomic.Value
	var wakeHits atomic.Int32
	mockWrap := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		sawAuth.Store(r.Header.Get("Authorization"))
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/status":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"code": 0, "msg": "SUCCESS",
				"data": map[string]any{
					"ready": true, "clientCount": 3, "regions": []string{"US", "JP"},
					"instances": []map[string]any{
						{"id": "inst-us", "region": "US", "name": "alice@example.com", "ready": true},
						{"id": "inst-jp", "region": "JP", "name": "bob@example.com", "ready": true},
						{"id": "inst-uk", "region": "GB", "name": "unready@example.com", "ready": false},
					},
				},
			})
		case "/token":
			inst := r.URL.Query().Get("instance")
			region := "us"
			if inst == "inst-jp" {
				region = "jp"
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"code": 0, "msg": "SUCCESS",
				"data": map[string]any{
					"region": region, "music_token": "mut-" + inst, "next_refresh_at": 1800000000,
				},
			})
		case "/key":
			if r.URL.Query().Get("adamId") == "0" && r.URL.Query().Get("uri") == wrapper.PrefetchKeyURI {
				wakeHits.Add(1)
			}
			_, _ = w.Write([]byte(`{"code":0,"msg":"SUCCESS","data":` + string(tmplJSON) + `}`))
		default:
			http.NotFound(w, r)
		}
	}))
	defer mockWrap.Close()

	srv, err := Start(Config{Cache: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	defer srv.Close()

	// /health works without a wrapper; /status returns 502 wrapper error.
	res, err := http.Get(srv.BaseURL() + "/health")
	if err != nil || res.StatusCode != http.StatusOK {
		t.Fatalf("GET /health = (%v, %v)", res, err)
	}
	res.Body.Close()

	res, err = http.Get(srv.Base() + "/status")
	if err != nil || res.StatusCode != http.StatusBadGateway {
		t.Fatalf("GET /status without wrapper = (%v, %v)", res, err)
	}
	res.Body.Close()

	// Hot-swap wrapper via SetWrapper.
	if err := srv.SetWrapper(mockWrap.URL, "secret-key"); err != nil {
		t.Fatalf("SetWrapper = %v", err)
	}

	// /status
	res, err = http.Get(srv.BaseURL() + "/status")
	if err != nil || res.StatusCode != http.StatusOK {
		t.Fatalf("GET /status = (%v, %v)", res, err)
	}
	var st struct {
		Ready   bool     `json:"ready"`
		Regions []string `json:"regions"`
	}
	_ = json.NewDecoder(res.Body).Decode(&st)
	res.Body.Close()
	if !st.Ready || len(st.Regions) != 2 {
		t.Fatalf("status = %+v", st)
	}
	if sawAuth.Load() != "Bearer secret-key" {
		t.Fatalf("Authorization = %v, want Bearer secret-key", sawAuth.Load())
	}

	// /accounts
	res, err = http.Get(srv.BaseURL() + "/accounts")
	if err != nil || res.StatusCode != http.StatusOK {
		t.Fatalf("GET /accounts = (%v, %v)", res, err)
	}
	var accs struct {
		Accounts []struct {
			ID     string `json:"id"`
			Region string `json:"region"`
			Name   string `json:"name"`
		} `json:"accounts"`
	}
	_ = json.NewDecoder(res.Body).Decode(&accs)
	res.Body.Close()
	if len(accs.Accounts) != 2 || accs.Accounts[0].Region != "us" || accs.Accounts[1].Region != "jp" {
		t.Fatalf("accounts = %+v", accs.Accounts)
	}

	// /token by Apple ID, by region, unknown account (404), and unready account (404).
	res, err = http.Get(srv.BaseURL() + "/token?account=bob@example.com")
	if err != nil || res.StatusCode != http.StatusOK {
		t.Fatalf("GET /token(bob) = (%v, %v)", res, err)
	}
	var tok tokenResponse
	_ = json.NewDecoder(res.Body).Decode(&tok)
	res.Body.Close()
	if tok.Token != "mut-inst-jp" || tok.Region != "jp" || tok.Account != "bob@example.com" || tok.Instance != "inst-jp" {
		t.Fatalf("token = %+v", tok)
	}

	res, err = http.Get(srv.BaseURL() + "/token?account=unready@example.com")
	if err != nil || res.StatusCode != http.StatusNotFound {
		t.Fatalf("GET /token(unready) status = %d, want 404", res.StatusCode)
	}
	res.Body.Close()

	res, err = http.Get(srv.BaseURL() + "/token?account=nobody")
	if err != nil || res.StatusCode != http.StatusNotFound {
		t.Fatalf("GET /token(nobody) status = %d, want 404", res.StatusCode)
	}
	res.Body.Close()

	// POST /wake: first returns woke=true and hits /key, second is throttled (woke=false).
	for i, wantWoke := range []bool{true, false} {
		res, err = http.Post(srv.BaseURL()+"/wake", "application/json", nil)
		if err != nil || res.StatusCode != http.StatusOK {
			t.Fatalf("POST /wake #%d = (%v, %v)", i, res, err)
		}
		var body struct{ Woke bool }
		_ = json.NewDecoder(res.Body).Decode(&body)
		res.Body.Close()
		if body.Woke != wantWoke {
			t.Fatalf("wake #%d = %v, want %v", i, body.Woke, wantWoke)
		}
	}
	// Wait briefly for the async wake goroutine to complete.
	deadline := time.Now().Add(2 * time.Second)
	for wakeHits.Load() == 0 && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	if wakeHits.Load() != 1 {
		t.Fatalf("wakeHits = %d, want 1", wakeHits.Load())
	}
}

func TestPrepareFindAndSongFairPlayGoldenDecrypt(t *testing.T) {
	tmplJSON, ct, pt := loadFairPlayGolden(t)
	const nSamples = 18
	mp4Data, headLen := buildEncryptedFairPlayMP4(t, ct, nSamples)

	var keyHits, m3u8Hits atomic.Int32
	mockWrap := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/m3u8":
			m3u8Hits.Add(1)
			_ = json.NewEncoder(w).Encode(map[string]any{
				"code": 0, "msg": "SUCCESS",
				"data": map[string]any{"m3u8": "https://aod.itunes.apple.com/master_device.m3u8"},
			})
		case "/key":
			keyHits.Add(1)
			_, _ = w.Write([]byte(`{"code":0,"msg":"SUCCESS","data":` + string(tmplJSON) + `}`))
		default:
			http.NotFound(w, r)
		}
	}))
	defer mockWrap.Close()

	masterCatalog := `#EXTM3U
#EXT-X-MEDIA:TYPE=AUDIO,GROUP-ID="audio-alac-stereo-48000-24",NAME="ALAC48",SAMPLE-RATE=48000,BIT-DEPTH=24
#EXT-X-MEDIA:TYPE=AUDIO,GROUP-ID="audio-stereo-256-binaural",NAME="Binaural"
#EXT-X-MEDIA:TYPE=AUDIO,GROUP-ID="audio-HE-stereo-64",NAME="HE"
#EXT-X-STREAM-INF:AVERAGE-BANDWIDTH=1500000,BANDWIDTH=1600000,AUDIO="audio-alac-stereo-48000-24"
alac48.m3u8
#EXT-X-STREAM-INF:AVERAGE-BANDWIDTH=260000,BANDWIDTH=270000,AUDIO="audio-stereo-256-binaural"
binaural.m3u8
#EXT-X-STREAM-INF:AVERAGE-BANDWIDTH=64000,BANDWIDTH=68000,AUDIO="audio-HE-stereo-64"
he.m3u8
`
	masterDevice := masterCatalog + `#EXT-X-MEDIA:TYPE=AUDIO,GROUP-ID="audio-alac-stereo-96000-24",NAME="ALAC96",SAMPLE-RATE=96000,BIT-DEPTH=24
#EXT-X-STREAM-INF:AVERAGE-BANDWIDTH=3200000,BANDWIDTH=3500000,AUDIO="audio-alac-stereo-96000-24"
alac96.m3u8
`
	mediaM3U8 := fmt.Sprintf(`#EXTM3U
#EXT-X-TARGETDURATION:15
#EXT-X-KEY:METHOD=SAMPLE-AES,URI="skd://itunes.apple.com/P000000000/s1/e1",KEYFORMAT="com.apple.streamingkeydelivery"
#EXT-X-MAP:URI="song.mp4",BYTERANGE="%d@0"
#EXT-X-KEY:METHOD=SAMPLE-AES,URI="skd://itunes.apple.com/1720704575/c23",KEYFORMAT="com.apple.streamingkeydelivery"
#EXTINF:1.67,
#EXT-X-BYTERANGE:%d@%d
song.mp4
#EXT-X-ENDLIST
`, headLen, len(mp4Data)-headLen, headLen)

	// Simulate one mid-stream drop on the first full GET to exercise resumingBody.
	var droppedOnce atomic.Bool
	mockCDN := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/master_catalog.m3u8":
			_, _ = w.Write([]byte(masterCatalog))
		case "/master_device.m3u8":
			_, _ = w.Write([]byte(masterDevice))
		case "/alac48.m3u8", "/alac96.m3u8", "/binaural.m3u8", "/he.m3u8":
			_, _ = w.Write([]byte(mediaM3U8))
		case "/song.mp4":
			w.Header().Set("ETag", `"v1"`)
			if r.Header.Get("Range") == "" && droppedOnce.CompareAndSwap(false, true) {
				// Announce full Content-Length, send only half, then close connection cleanly (unexpected EOF).
				w.Header().Set("Content-Length", strconv.Itoa(len(mp4Data)))
				w.WriteHeader(http.StatusOK)
				_, _ = w.Write(mp4Data[:len(mp4Data)/2])
				return
			}
			http.ServeContent(w, r, "song.mp4", time.Time{}, bytes.NewReader(mp4Data))
		default:
			http.NotFound(w, r)
		}
	}))
	defer mockCDN.Close()

	// Speed up resume retry backoff for tests.
	origWaits := resumeWaits
	resumeWaits = []time.Duration{0, time.Millisecond, time.Millisecond}
	defer func() { resumeWaits = origWaits }()

	srv, err := Start(Config{
		Wrapper: mockWrap.URL,
		Cache:   t.TempDir(),
		Apple:   mockCDN.URL,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer srv.Close()

	// 1. /find with catalog master & maxRate=48000 -> resolves ALAC48 + loudness, does NOT hit /key.
	res, err := http.Get(srv.BaseURL() + "/find/1720704575?master=https://aod.itunes.apple.com/master_catalog.m3u8&maxRate=48000")
	if err != nil || res.StatusCode != http.StatusOK {
		t.Fatalf("GET /find = (%v, %v)", res, err)
	}
	var findResp struct {
		Track
		Timings Timings `json:"timings"`
	}
	_ = json.NewDecoder(res.Body).Decode(&findResp)
	res.Body.Close()
	if findResp.Codec != "alac" || findResp.SampleRate != 48000 || findResp.BitDepth != 24 || findResp.Timings.Source != "catalog" {
		t.Fatalf("findResp = %+v", findResp)
	}
	if findResp.Loudness == nil || findResp.Loudness.LKFS != -16 || findResp.Loudness.Album == nil || findResp.Loudness.Album.LKFS != -13.75 {
		t.Fatalf("findResp loudness = %+v", findResp.Loudness)
	}
	if keyHits.Load() != 0 {
		t.Fatalf("/find unexpectedly hit /key %d times", keyHits.Load())
	}

	// 2. /find for binaural, he, and unavailable downmix (404 noAudio).
	res, err = http.Get(srv.BaseURL() + "/find/1720704575?kind=binaural&master=https://aod.itunes.apple.com/master_catalog.m3u8")
	if err != nil || res.StatusCode != http.StatusOK {
		t.Fatalf("GET /find(binaural) = (%v, %v)", res, err)
	}
	var binResp Track
	_ = json.NewDecoder(res.Body).Decode(&binResp)
	res.Body.Close()
	if binResp.Codec != "aac" || binResp.BitRate != 256000 {
		t.Fatalf("binaural track = %+v", binResp)
	}

	res, err = http.Get(srv.BaseURL() + "/find/1720704575?kind=downmix&master=https://aod.itunes.apple.com/master_catalog.m3u8")
	if err != nil || res.StatusCode != http.StatusNotFound {
		t.Fatalf("GET /find(downmix) status = %d, want 404", res.StatusCode)
	}
	res.Body.Close()

	// 3. /prepare with device=1 -> picks 96kHz Hi-Res from wrapper /m3u8 and warms keys.
	res, err = http.Get(srv.BaseURL() + "/prepare/1720704575?device=1&master=https://aod.itunes.apple.com/master_catalog.m3u8")
	if err != nil || res.StatusCode != http.StatusOK {
		t.Fatalf("GET /prepare = (%v, %v)", res, err)
	}
	var prepResp struct {
		Track
		Timings Timings `json:"timings"`
	}
	_ = json.NewDecoder(res.Body).Decode(&prepResp)
	res.Body.Close()
	if prepResp.SampleRate != 96000 || prepResp.Timings.Source != "wrapper" || m3u8Hits.Load() != 1 {
		t.Fatalf("prepResp = %+v, m3u8Hits=%d", prepResp, m3u8Hits.Load())
	}

	// 4. /song/{id}.m4a -> streams decrypted FairPlay golden vector with mid-stream Range recovery!
	res, err = http.Get(srv.BaseURL() + "/song/1720704575.m4a?device=1&master=https://aod.itunes.apple.com/master_catalog.m3u8")
	if err != nil || res.StatusCode != http.StatusOK {
		t.Fatalf("GET /song = (%v, %v)", res, err)
	}
	if res.Header.Get("X-Sample-Rate") != "96000" || res.Header.Get("X-Bit-Depth") != "24" {
		t.Fatalf("song headers = (%q, %q)", res.Header.Get("X-Sample-Rate"), res.Header.Get("X-Bit-Depth"))
	}
	streamed, err := io.ReadAll(res.Body)
	res.Body.Close()
	if err != nil {
		t.Fatalf("read /song body: %v", err)
	}
	decoded, err := mp4ff.DecodeFile(bytes.NewReader(streamed))
	if err != nil {
		t.Fatalf("DecodeFile(/song): %v", err)
	}
	gotSamples := 0
	for _, seg := range decoded.Segments {
		for _, frag := range seg.Fragments {
			ss, err := frag.GetFullSamples(decoded.Init.Moov.Mvex.Trex)
			if err != nil {
				t.Fatal(err)
			}
			for _, s := range ss {
				if !bytes.Equal(s.Data, pt) {
					t.Fatalf("sample %d mismatch vs FairPlay golden plaintext", gotSamples)
				}
				gotSamples++
			}
		}
	}
	if gotSamples != nSamples {
		t.Fatalf("decoded %d samples, want %d", gotSamples, nSamples)
	}
}

func TestAACRegisterStreamCENCLoudnessAndWidevine(t *testing.T) {
	key := []byte{0x10, 0x11, 0x12, 0x13, 0x14, 0x15, 0x16, 0x17, 0x18, 0x19, 0x1a, 0x1b, 0x1c, 0x1d, 0x1e, 0x1f}
	cencMP4, expected := buildEncryptedCENCMP4(t, key, 16)

	mockCDN := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/aac.mp4" {
			http.ServeContent(w, r, "aac.mp4", time.Time{}, bytes.NewReader(cencMP4))
			return
		}
		http.NotFound(w, r)
	}))
	defer mockCDN.Close()

	srv, err := Start(Config{Apple: mockCDN.URL})
	if err != nil {
		t.Fatal(err)
	}
	defer srv.Close()

	// POST /aac/{id} registers CENC track and extracts loudness from pre-opened stream.
	body := fmt.Sprintf(`{"media":"https://aod.itunes.apple.com/aac.mp4","key":"%s","seconds":1.5}`, hex.EncodeToString(key))
	res, err := http.Post(srv.BaseURL()+"/aac/123456", "application/json", strings.NewReader(body))
	if err != nil || res.StatusCode != http.StatusOK {
		t.Fatalf("POST /aac = (%v, %v)", res, err)
	}
	var regResp struct {
		OK       bool     `json:"ok"`
		Loudness Loudness `json:"loudness"`
	}
	_ = json.NewDecoder(res.Body).Decode(&regResp)
	res.Body.Close()
	if !regResp.OK || regResp.Loudness.LKFS != -5 || regResp.Loudness.Album == nil || regResp.Loudness.Album.LKFS != -5 {
		t.Fatalf("aac register response = %+v", regResp)
	}
	if math.Abs(regResp.Loudness.SoundCheckGain()-(-11.0)) > 1e-9 {
		t.Fatalf("SoundCheckGain = %v, want -11", regResp.Loudness.SoundCheckGain())
	}

	// GET /aac/{id}.m4a streams decrypted CENC fMP4 with AAC priming edit list.
	res, err = http.Get(srv.BaseURL() + "/aac/123456.m4a")
	if err != nil || res.StatusCode != http.StatusOK {
		t.Fatalf("GET /aac.m4a = (%v, %v)", res, err)
	}
	raw, err := io.ReadAll(res.Body)
	res.Body.Close()
	if err != nil {
		t.Fatal(err)
	}
	decoded, err := mp4ff.DecodeFile(bytes.NewReader(raw))
	if err != nil {
		t.Fatalf("DecodeFile(/aac.m4a) = %v", err)
	}
	edts := decoded.Init.Moov.Trak.Edts
	if edts == nil || len(edts.Elst) != 1 || edts.Elst[0].Entries[0].MediaTime != int64(ammp4.AACPrimingSamples) {
		t.Fatalf("expected AAC priming edit list %d, got %+v", ammp4.AACPrimingSamples, edts)
	}
	var got [][]byte
	for _, seg := range decoded.Segments {
		for _, frag := range seg.Fragments {
			ss, err := frag.GetFullSamples(decoded.Init.Moov.Mvex.Trex)
			if err != nil {
				t.Fatal(err)
			}
			for _, s := range ss {
				got = append(got, s.Data)
			}
		}
	}
	if len(got) != len(expected) {
		t.Fatalf("got %d AAC samples, want %d", len(got), len(expected))
	}
	for i := range expected {
		if !bytes.Equal(got[i], expected[i]) {
			t.Fatalf("AAC sample %d mismatch", i)
		}
	}

	// POST /widevine/challenge & /widevine/keys error path.
	res, err = http.Post(srv.BaseURL()+"/widevine/challenge", "application/json",
		strings.NewReader(`{"kid":"00112233445566778899aabbccddeeff"}`))
	if err != nil || res.StatusCode != http.StatusOK {
		t.Fatalf("POST /widevine/challenge = (%v, %v)", res, err)
	}
	var wvResp struct {
		Session   string `json:"session"`
		Challenge string `json:"challenge"`
	}
	_ = json.NewDecoder(res.Body).Decode(&wvResp)
	res.Body.Close()
	if wvResp.Session == "" || len(wvResp.Challenge) < 32 {
		t.Fatalf("unexpected widevine challenge resp = %+v", wvResp)
	}

	res, err = http.Post(srv.BaseURL()+"/widevine/keys", "application/json",
		strings.NewReader(`{"session":"missing","license":"AAAA"}`))
	if err != nil || res.StatusCode != http.StatusNotFound {
		t.Fatalf("POST /widevine/keys(missing) status = %d, want 404", res.StatusCode)
	}
	res.Body.Close()
}

func TestUploadRangeAndCoverDownscale(t *testing.T) {
	// Prepare a 400 KiB upload payload and a 1200x1200 PNG cover.
	uploadData := make([]byte, 400<<10)
	for i := range uploadData {
		uploadData[i] = byte(i * 31)
	}
	var pngBuf bytes.Buffer
	bigImg := image.NewRGBA(image.Rect(0, 0, 1200, 1200))
	for y := range 1200 {
		for x := range 1200 {
			bigImg.Set(x, y, color.RGBA{R: 120, G: 80, B: 200, A: 255})
		}
	}
	if err := png.Encode(&pngBuf, bigImg); err != nil {
		t.Fatal(err)
	}

	mockBlob := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/up.m4a":
			http.ServeContent(w, r, "up.m4a", time.Time{}, bytes.NewReader(uploadData))
		case "/cov.png":
			w.Header().Set("Content-Type", "image/png")
			_, _ = w.Write(pngBuf.Bytes())
		default:
			http.NotFound(w, r)
		}
	}))
	defer mockBlob.Close()

	coversDir := t.TempDir()
	uploadsDir := t.TempDir()
	srv, err := Start(Config{Covers: coversDir, Uploads: uploadsDir, Apple: mockBlob.URL})
	if err != nil {
		t.Fatal(err)
	}
	defer srv.Close()

	// POST /upload/{id} + GET /upload/{id}.m4a (Range + full + 416).
	res, err := http.Post(srv.BaseURL()+"/upload/i.testSong1", "application/json",
		strings.NewReader(`{"url":"https://us.blobstore.apple.com/up.m4a"}`))
	if err != nil || res.StatusCode != http.StatusOK {
		t.Fatalf("POST /upload = (%v, %v)", res, err)
	}
	var upResp struct{ Size int64 }
	_ = json.NewDecoder(res.Body).Decode(&upResp)
	res.Body.Close()
	if upResp.Size != int64(len(uploadData)) {
		t.Fatalf("upload size = %d, want %d", upResp.Size, len(uploadData))
	}

	req, _ := http.NewRequest(http.MethodGet, srv.BaseURL()+"/upload/i.testSong1.m4a", nil)
	req.Header.Set("Range", "bytes=100-1099")
	res, err = http.DefaultClient.Do(req)
	if err != nil || res.StatusCode != http.StatusPartialContent {
		t.Fatalf("GET /upload range = (%v, %v)", res, err)
	}
	chunk, _ := io.ReadAll(res.Body)
	res.Body.Close()
	if !bytes.Equal(chunk, uploadData[100:1100]) {
		t.Fatal("upload range bytes mismatch")
	}

	res, err = http.Get(srv.BaseURL() + "/upload/i.testSong1.m4a")
	if err != nil || res.StatusCode != http.StatusOK {
		t.Fatalf("GET /upload full = (%v, %v)", res, err)
	}
	full, _ := io.ReadAll(res.Body)
	res.Body.Close()
	if !bytes.Equal(full, uploadData) {
		t.Fatal("upload full bytes mismatch")
	}

	// POST /cover/{uuid} downscales 1200x1200 -> 600x600 JPEG.
	coverUUID := "12345678-1234-5678-9abc-123456789abc"
	res, err = http.Post(srv.BaseURL()+"/cover/"+coverUUID, "application/json",
		strings.NewReader(`{"url":"https://us.blobstore.apple.com/cov.png"}`))
	if err != nil || res.StatusCode != http.StatusOK {
		t.Fatalf("POST /cover = (%v, %v)", res, err)
	}
	res.Body.Close()
	f, err := os.Open(filepath.Join(coversDir, "cover-"+coverUUID+".jpg"))
	if err != nil {
		t.Fatalf("open saved cover: %v", err)
	}
	defer f.Close()
	img, err := jpeg.Decode(f)
	if err != nil {
		t.Fatalf("decode saved JPEG cover: %v", err)
	}
	if img.Bounds().Dx() != coverWidth || img.Bounds().Dy() != coverWidth {
		t.Fatalf("saved cover dimensions = %v, want %dx%d", img.Bounds(), coverWidth, coverWidth)
	}
}

func TestCLIBinaryStdinHandshakeAndCleanExit(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()

	bin := filepath.Join(t.TempDir(), "amhelper")
	build := exec.CommandContext(ctx, "go", "build", "-o", bin, "../cmd/amhelper")
	build.Env = append(os.Environ(), "CGO_ENABLED=0")
	if out, err := build.CombinedOutput(); err != nil {
		t.Fatalf("go build cmd/amhelper: %v\n%s", err, out)
	}

	cmd := exec.CommandContext(ctx, bin)
	stdin, err := cmd.StdinPipe()
	if err != nil {
		t.Fatal(err)
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	if _, err := io.WriteString(stdin, "{}\n"); err != nil {
		t.Fatal(err)
	}
	line, err := bufio.NewReader(stdout).ReadString('\n')
	if err != nil {
		t.Fatalf("read handshake line: %v", err)
	}
	var hello struct {
		Port   int    `json:"port"`
		Secret string `json:"secret"`
	}
	if err := json.Unmarshal([]byte(line), &hello); err != nil {
		t.Fatalf("unmarshal handshake %q: %v", line, err)
	}
	if hello.Port <= 0 || len(hello.Secret) != 32 {
		t.Fatalf("unexpected handshake = %+v", hello)
	}

	res, err := http.Get(fmt.Sprintf("http://127.0.0.1:%d/%s/health", hello.Port, hello.Secret))
	if err != nil || res.StatusCode != http.StatusOK {
		t.Fatalf("CLI GET /health = (%v, %v)", res, err)
	}
	res.Body.Close()

	// Closing stdin shuts down cmd/amhelper cleanly with exit code 0.
	if err := stdin.Close(); err != nil {
		t.Fatal(err)
	}
	if err := cmd.Wait(); err != nil {
		t.Fatalf("cmd/amhelper exit error: %v", err)
	}
}
