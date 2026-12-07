package mp4

import (
	"bufio"
	"bytes"
	"encoding/binary"
	"math/rand/v2"
	"os/exec"
	"strconv"
	"strings"
	"testing"

	mp4ff "github.com/Eyevinn/mp4ff/mp4"
)

func TestFindALACBodyEndBitFastParityPureGo(t *testing.T) {
	_, _, pt := loadFairPlayGolden(t)
	goldenParams := ALACParams{
		MaxSamplesPerFrame: 4096,
		SampleSize:         16,
		RiceHistoryMult:    40,
		RiceInitialHistory: 10,
		RiceLimit:          14,
		Channels:           2,
	}

	// Verify golden FairPlay ALAC sample parity and every byte truncation.
	for cut := 0; cut <= len(pt); cut++ {
		sub := pt[:cut]
		want := findALACBodyEndBitSlow(sub, &goldenParams)
		got := findALACBodyEndBit(sub, &goldenParams)
		if got != want {
			t.Fatalf("golden truncation cut=%d/%d: fast=%d want=%d", cut, len(pt), got, want)
		}
		if got >= 0 {
			// Verify fast alacEndTagAt matches slow bit reader.
			br := newALACBitReader(sub)
			wantEnd := br.skip(got) == nil && br.left() >= 3
			if wantEnd {
				tag, err := br.show(3)
				wantEnd = err == nil && tag == 7
			}
			if gotEnd := alacEndTagAt(sub, got); gotEnd != wantEnd {
				t.Fatalf("alacEndTagAt cut=%d bodyEnd=%d: got=%v want=%v", cut, got, gotEnd, wantEnd)
			}
		}
	}

	// Edge RiceLimit values (0, 1, 14, 31, 32, 33) and sample sizes (16, 24).
	for _, limit := range []uint8{0, 1, 14, 31, 32, 33} {
		p := goldenParams
		p.RiceLimit = limit
		if got, want := findALACBodyEndBit(pt, &p), findALACBodyEndBitSlow(pt, &p); got != want {
			t.Fatalf("RiceLimit=%d: fast=%d want=%d", limit, got, want)
		}
	}

	// Random single-bit corruptions and fuzz packets (pure Go, deterministic).
	rng := rand.New(rand.NewPCG(42, 99))
	buf := make([]byte, len(pt))
	for trial := range 500 {
		copy(buf, pt)
		bit := rng.IntN(len(buf) * 8)
		buf[bit/8] ^= 1 << uint(7-(bit&7))
		want := findALACBodyEndBitSlow(buf, &goldenParams)
		got := findALACBodyEndBit(buf, &goldenParams)
		if got != want {
			t.Fatalf("bitflip trial %d (bit=%d): fast=%d want=%d", trial, bit, got, want)
		}
	}
	for trial := range 500 {
		n := rng.IntN(256)
		fuzz := make([]byte, n)
		for j := range fuzz {
			fuzz[j] = byte(rng.Uint32())
		}
		want := findALACBodyEndBitSlow(fuzz, &goldenParams)
		got := findALACBodyEndBit(fuzz, &goldenParams)
		if got != want {
			t.Fatalf("fuzz trial %d (len=%d): fast=%d want=%d", trial, n, got, want)
		}
	}
}

func generateRichALACFixture(tb testing.TB, durationSec string, sampleRate int, sampleFmt string, channels int) []byte {
	tb.Helper()
	filter := "anoisesrc=d=" + durationSec + ":c=pink:a=0.45:r=" + strconv.Itoa(sampleRate) +
		"[n];sine=f=440:d=" + durationSec + ":r=" + strconv.Itoa(sampleRate) +
		"[s];[n][s]amix=inputs=2:weights=0.7 0.3,volume='if(lt(mod(t,2),0.25),0,1)':eval=frame"
	if channels == 2 {
		filter += ",pan=stereo|c0=c0|c1=0.9*c0"
	}
	cmd := exec.Command("ffmpeg",
		"-v", "error",
		"-f", "lavfi", "-i", filter,
		"-c:a", "alac",
		"-sample_fmt", sampleFmt,
		"-movflags", "+frag_keyframe+empty_moov+default_base_moof",
		"-frag_duration", "2000000",
		"-f", "mp4",
		"pipe:1",
	)
	out, err := cmd.Output()
	if err != nil {
		tb.Fatalf("ffmpeg generate ALAC failed: %v", err)
	}
	return out
}

func extractALACPacketsFromFMP4(tb testing.TB, raw []byte) ([][]byte, ALACParams) {
	tb.Helper()
	f, err := mp4ff.DecodeFile(bytes.NewReader(raw))
	if err != nil {
		tb.Fatal(err)
	}
	var moovBuf bytes.Buffer
	if err := f.Init.Moov.Encode(&moovBuf); err != nil {
		tb.Fatal(err)
	}
	tracks, err := findSoundTracks(moovBuf.Bytes())
	if err != nil || len(tracks) == 0 {
		tb.Fatalf("findSoundTracks: err=%v count=%d", err, len(tracks))
	}
	params, err := extractALACParams(moovBuf.Bytes(), tracks[0].entry)
	if err != nil {
		tb.Fatal(err)
	}
	var pkts [][]byte
	for _, seg := range f.Segments {
		for _, frag := range seg.Fragments {
			full, err := frag.GetFullSamples(f.Init.Moov.Mvex.Trex)
			if err != nil {
				tb.Fatal(err)
			}
			for _, s := range full {
				pkts = append(pkts, s.Data)
			}
		}
	}
	return pkts, params
}

func TestFindALACBodyEndBitFastParityFFmpeg(t *testing.T) {
	if _, err := exec.LookPath("ffmpeg"); err != nil {
		t.Skip("ffmpeg not available")
	}
	cases := []struct {
		name       string
		sampleRate int
		sampleFmt  string
		channels   int
	}{
		{"44.1k-16b-stereo", 44100, "s16p", 2},
		{"44.1k-16b-mono", 44100, "s16p", 1},
		{"48k-24b-stereo", 48000, "s32p", 2},
		{"96k-24b-stereo", 96000, "s32p", 2},
		{"192k-24b-stereo", 192000, "s32p", 2},
	}
	rng := rand.New(rand.NewPCG(7, 13))
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			raw := generateRichALACFixture(t, "4", tc.sampleRate, tc.sampleFmt, tc.channels)
			pkts, params := extractALACPacketsFromFMP4(t, raw)
			for i, pkt := range pkts {
				want := findALACBodyEndBitSlow(pkt, &params)
				got := findALACBodyEndBit(pkt, &params)
				if got != want {
					t.Fatalf("packet %d (len=%d): fast=%d want=%d", i, len(pkt), got, want)
				}
			}
			samplePkt := pkts[len(pkts)/2]
			for cut := 0; cut <= len(samplePkt); cut++ {
				sub := samplePkt[:cut]
				if got, want := findALACBodyEndBit(sub, &params), findALACBodyEndBitSlow(sub, &params); got != want {
					t.Fatalf("truncation cut=%d/%d: fast=%d want=%d", cut, len(samplePkt), got, want)
				}
			}
			buf := make([]byte, len(samplePkt))
			for trial := range 200 {
				copy(buf, samplePkt)
				bit := rng.IntN(len(buf) * 8)
				buf[bit/8] ^= 1 << uint(7-(bit&7))
				if got, want := findALACBodyEndBit(buf, &params), findALACBodyEndBitSlow(buf, &params); got != want {
					t.Fatalf("bitflip trial %d: fast=%d want=%d", trial, got, want)
				}
			}
		})
	}
}

func TestDecodeSmallBoxLimitAndPlausiblePrefixEnd(t *testing.T) {
	// decodeSmallBox rejects oversized metadata boxes without allocating.
	var scratch []byte
	br := bufio.NewReader(bytes.NewReader(nil))
	hdr := mp4ff.BoxHeader{Name: "moof", Size: maxMetaBoxBytes + 1, Hdrlen: 8}
	if _, err := decodeSmallBox(br, hdr, 0, &scratch); err == nil || !strings.Contains(err.Error(), "exceeds limit") {
		t.Fatalf("decodeSmallBox oversized err = %v, want exceeds limit", err)
	}
	if len(scratch) != 0 {
		t.Fatalf("scratch unexpectedly allocated %d bytes on rejected box", len(scratch))
	}

	// writeBoxHeader round-trips 32-bit and 64-bit headers.
	var b32 [8]byte
	writeBoxHeader(b32[:], mp4ff.BoxHeader{Name: "mdat", Size: 1024, Hdrlen: 8})
	if binary.BigEndian.Uint32(b32[:4]) != 1024 || string(b32[4:8]) != "mdat" {
		t.Fatalf("writeBoxHeader 32-bit = %x", b32)
	}
	var b64 [16]byte
	writeBoxHeader(b64[:], mp4ff.BoxHeader{Name: "mdat", Size: 5 << 30, Hdrlen: 16})
	if binary.BigEndian.Uint32(b64[:4]) != 1 || string(b64[4:8]) != "mdat" || binary.BigEndian.Uint64(b64[8:16]) != 5<<30 {
		t.Fatalf("writeBoxHeader 64-bit = %x", b64)
	}

	// plausiblePrefixEnd skips short samples and caps at DefaultPlausibleSampleCount.
	samples := make([][]byte, 20)
	samples[0] = make([]byte, 4) // short, skipped
	samples[1] = make([]byte, 8) // short, skipped
	for i := 2; i < len(samples); i++ {
		samples[i] = make([]byte, MinEncryptedSampleLen)
	}
	if got, want := plausiblePrefixEnd(samples), 2+DefaultPlausibleSampleCount; got != want {
		t.Fatalf("plausiblePrefixEnd = %d, want %d", got, want)
	}
	if got := plausiblePrefixEnd(samples[:5]); got != 5 {
		t.Fatalf("plausiblePrefixEnd(short slice) = %d, want 5", got)
	}
}

func TestInspectALACPacketFFmpegEscapeFramesAndParity(t *testing.T) {
	if _, err := exec.LookPath("ffmpeg"); err != nil {
		t.Skip("ffmpeg not available")
	}
	for _, tc := range []struct {
		name       string
		sampleRate int
		sampleFmt  string
	}{
		{"16bit-44.1k", 44100, "s16p"},
		{"24bit-48k", 48000, "s32p"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cmd := exec.Command("ffmpeg",
				"-v", "error",
				"-f", "lavfi", "-i", "anoisesrc=d=1.2:c=white:a=0.8:r="+strconv.Itoa(tc.sampleRate),
				"-ac", "2",
				"-c:a", "alac",
				"-compression_level", "0",
				"-sample_fmt", tc.sampleFmt,
				"-movflags", "+frag_keyframe+empty_moov+default_base_moof",
				"-f", "mp4",
				"pipe:1",
			)
			raw, err := cmd.Output()
			if err != nil {
				t.Fatalf("ffmpeg escape ALAC failed: %v", err)
			}
			pkts, params := extractALACPacketsFromFMP4(t, raw)
			if len(pkts) == 0 {
				t.Fatal("expected ALAC escape packets")
			}
			for i, pkt := range pkts {
				fastEnd, fastEsc := findALACBodyEnd(pkt, &params)
				slowEnd, slowEsc := findALACBodyEndSlow(pkt, &params)
				if fastEnd != slowEnd || fastEsc != slowEsc {
					t.Fatalf("pkt %d parity mismatch: fast=(%d,%v) slow=(%d,%v)", i, fastEnd, fastEsc, slowEnd, slowEsc)
				}
				st := InspectALACPacket(pkt, params)
				if !st.Valid() || !st.IsEscape || !st.CleanTerminator() || st.DamagedEscape() || st.NeedsRepair() {
					t.Fatalf("pkt %d (len=%d) unexpected inspection: %+v", i, len(pkt), st)
				}
			}
			if allocs := testing.AllocsPerRun(20, func() {
				_ = InspectALACPacket(pkts[0], params)
			}); allocs != 0 {
				t.Fatalf("InspectALACPacket allocs/op = %v, want 0", allocs)
			}
		})
	}
}

func BenchmarkFindALACBodyEndBit(b *testing.B) {
	if _, err := exec.LookPath("ffmpeg"); err != nil {
		b.Skip("ffmpeg not available")
	}
	for _, tc := range []struct {
		name       string
		sampleRate int
		sampleFmt  string
	}{
		{"44.1k-16b", 44100, "s16p"},
		{"96k-24b", 96000, "s32p"},
		{"192k-24b", 192000, "s32p"},
	} {
		raw := generateRichALACFixture(b, "6", tc.sampleRate, tc.sampleFmt, 2)
		pkts, params := extractALACPacketsFromFMP4(b, raw)
		var totalBytes int64
		for _, p := range pkts {
			totalBytes += int64(len(p))
		}
		b.Run(tc.name+"/slow", func(b *testing.B) {
			b.SetBytes(totalBytes)
			b.ReportAllocs()
			for b.Loop() {
				for _, p := range pkts {
					if findALACBodyEndBitSlow(p, &params) < 0 {
						b.Fatal("parse error")
					}
				}
			}
		})
		b.Run(tc.name+"/fast", func(b *testing.B) {
			b.SetBytes(totalBytes)
			b.ReportAllocs()
			for b.Loop() {
				for _, p := range pkts {
					if findALACBodyEndBit(p, &params) < 0 {
						b.Fatal("parse error")
					}
				}
			}
		})
	}
}
