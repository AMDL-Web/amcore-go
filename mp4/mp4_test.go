package mp4

import (
	"bytes"
	"context"
	"crypto/aes"
	"crypto/cipher"
	"encoding/binary"
	"errors"
	"math"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/AMDL-Web/amcore-go/fairplay"
	mp4ff "github.com/Eyevinn/mp4ff/mp4"
)

func makeEncryptedAudioEntry(origFormat, scheme string, kid []byte, ivSize byte, constIV []byte, cryptBlocks, skipBlocks byte) *mp4ff.AudioSampleEntryBox {
	entry := mp4ff.NewAudioSampleEntryBox("enca")
	sinf := &mp4ff.SinfBox{}
	sinf.AddChild(&mp4ff.FrmaBox{DataFormat: origFormat})
	sinf.AddChild(&mp4ff.SchmBox{SchemeType: scheme, SchemeVersion: 0x00010000})
	tenc := &mp4ff.TencBox{
		Version:                1,
		DefaultCryptByteBlock:  cryptBlocks,
		DefaultSkipByteBlock:   skipBlocks,
		DefaultIsProtected:     1,
		DefaultPerSampleIVSize: ivSize,
		DefaultKID:             mp4ff.UUID(bytes.Clone(kid)),
		DefaultConstantIV:      bytes.Clone(constIV),
	}
	schi := &mp4ff.SchiBox{}
	schi.AddChild(tenc)
	sinf.AddChild(schi)
	entry.AddChild(sinf)
	return entry
}

func makeTestPSSH() *mp4ff.PsshBox {
	return &mp4ff.PsshBox{
		Version:  0,
		SystemID: mp4ff.UUID{0xed, 0xef, 0x8b, 0xa9, 0x79, 0xd6, 0x4a, 0xce, 0xa3, 0xc8, 0x27, 0xdc, 0xd5, 0x1d, 0x21, 0xed},
		Data:     []byte{0x01, 0x02, 0x03, 0x04},
	}
}

func TestPrepareInitAndInspectEncryption(t *testing.T) {
	kid := []byte{0x01, 0x02, 0x03, 0x04, 0x05, 0x06, 0x07, 0x08, 0x09, 0x0a, 0x0b, 0x0c, 0x0d, 0x0e, 0x0f, 0x10}
	constIV := []byte{0xa0, 0xa1, 0xa2, 0xa3, 0xa4, 0xa5, 0xa6, 0xa7, 0xa8, 0xa9, 0xaa, 0xab, 0xac, 0xad, 0xae, 0xaf}

	init := mp4ff.CreateEmptyInit()
	trak := init.AddEmptyTrack(44100, "audio", "und")
	stbl := trak.Mdia.Minf.Stbl
	stbl.Stsd.AddChild(makeEncryptedAudioEntry("alac", "cbcs", kid, 0, constIV, 1, 9))
	stbl.Stsd.AddChild(makeEncryptedAudioEntry("alac", "cbcs", kid, 0, constIV, 1, 9))
	// Add both encryption sample groups (must be stripped) and a roll sample group (must survive).
	stbl.AddChild(&mp4ff.SbgpBox{GroupingType: "seig"})
	stbl.AddChild(&mp4ff.SgpdBox{GroupingType: "seig"})
	stbl.AddChild(&mp4ff.SbgpBox{GroupingType: "seam"})
	stbl.AddChild(&mp4ff.SbgpBox{GroupingType: "roll"})
	init.Moov.AddChild(makeTestPSSH())
	init.Moov.Mvex.Trex.DefaultSampleDescriptionIndex = 2

	// Round-trip through bytes to ensure DecodeBox / ReadInitSegment parses everything cleanly.
	var raw bytes.Buffer
	if err := init.Encode(&raw); err != nil {
		t.Fatal(err)
	}
	parsed, endOff, err := ReadInitSegment(bytes.NewReader(raw.Bytes()), 0)
	if err != nil {
		t.Fatalf("ReadInitSegment = %v", err)
	}
	if endOff != uint64(raw.Len()) {
		t.Fatalf("endOff = %d, want %d", endOff, raw.Len())
	}

	info, err := PrepareInit(parsed, InitOptions{
		DurationSeconds: 12.5,
		PrimingSamples:  AACPrimingSamples,
	})
	if err != nil {
		t.Fatalf("PrepareInit = %v", err)
	}
	if info.Scheme != "cbcs" || info.Codec != "alac" || info.TrackID != 1 || info.Timescale != 44100 {
		t.Fatalf("InitEncryption = %+v", info)
	}
	if !bytes.Equal(info.DefaultKID, kid) || !bytes.Equal(info.DefaultConstantIV, constIV) {
		t.Fatalf("KID/IV mismatch: got KID=%x IV=%x", info.DefaultKID, info.DefaultConstantIV)
	}
	if info.DefaultCryptByteBlock != 1 || info.DefaultSkipByteBlock != 9 || info.DefaultSampleDescIndex != 2 {
		t.Fatalf("pattern/desc mismatch: %+v", info)
	}

	// Verify enca -> alac, sinf & pssh removed, sample entries collapsed to 1, trex reset to 1.
	stsd := parsed.Moov.Trak.Mdia.Minf.Stbl.Stsd
	if len(stsd.Children) != 1 || stsd.SampleCount != 1 {
		t.Fatalf("stsd count = (%d, %d), want (1, 1)", len(stsd.Children), stsd.SampleCount)
	}
	if stsd.Children[0].Type() != "alac" {
		t.Fatalf("sample entry type = %q, want alac", stsd.Children[0].Type())
	}
	if parsed.Moov.GetSinf(1) != nil {
		t.Fatal("sinf box was not stripped")
	}
	if len(parsed.Moov.Psshs) != 0 {
		t.Fatalf("pssh count = %d, want 0", len(parsed.Moov.Psshs))
	}
	if parsed.Moov.Mvex.Trex.DefaultSampleDescriptionIndex != 1 {
		t.Fatalf("trex DefaultSampleDescriptionIndex = %d, want 1", parsed.Moov.Mvex.Trex.DefaultSampleDescriptionIndex)
	}

	// Verify seig/seam stripped while roll preserved.
	var sawRoll bool
	for _, ch := range parsed.Moov.Trak.Mdia.Minf.Stbl.Children {
		switch b := ch.(type) {
		case *mp4ff.SbgpBox:
			if b.GroupingType == "seig" || b.GroupingType == "seam" {
				t.Fatalf("encryption sbgp %q survived PrepareInit", b.GroupingType)
			}
			if b.GroupingType == "roll" {
				sawRoll = true
			}
		case *mp4ff.SgpdBox:
			if b.GroupingType == "seig" || b.GroupingType == "seam" {
				t.Fatalf("encryption sgpd %q survived PrepareInit", b.GroupingType)
			}
		}
	}
	if !sawRoll {
		t.Fatal("non-encryption roll sbgp box was unexpectedly stripped")
	}

	// Verify duration patching + edts priming skip.
	mdhd := parsed.Moov.Trak.Mdia.Mdhd
	if mdhd.Duration != uint64(math.Round(12.5*44100)) {
		t.Fatalf("mdhd.Duration = %d, want %d", mdhd.Duration, uint64(math.Round(12.5*44100)))
	}
	mvhd := parsed.Moov.Mvhd
	wantMovieDur := uint64(math.Round(12.5 * float64(mvhd.Timescale)))
	if mvhd.Duration != wantMovieDur || parsed.Moov.Trak.Tkhd.Duration != wantMovieDur {
		t.Fatalf("mvhd/tkhd duration = (%d, %d), want %d", mvhd.Duration, parsed.Moov.Trak.Tkhd.Duration, wantMovieDur)
	}
	edts := parsed.Moov.Trak.Edts
	if edts == nil || len(edts.Elst) != 1 || len(edts.Elst[0].Entries) != 1 {
		t.Fatalf("expected edts/elst box, got %+v", edts)
	}
	if got := edts.Elst[0].Entries[0].MediaTime; got != int64(AACPrimingSamples) {
		t.Fatalf("elst MediaTime = %d, want %d", got, AACPrimingSamples)
	}
}

func loadFairPlayGolden(t *testing.T) (*fairplay.Template, []byte, []byte) {
	t.Helper()
	read := func(ext string) []byte {
		b, err := os.ReadFile(filepath.Join("..", "fairplay", "testdata", "track_1720704575_s1."+ext))
		if err != nil {
			t.Fatalf("read golden .%s: %v", ext, err)
		}
		return b
	}
	tmpl, err := fairplay.ParseTemplate(read("json"))
	if err != nil {
		t.Fatalf("ParseTemplate: %v", err)
	}
	return tmpl, read("ct"), read("pt")
}

func TestDecryptStreamFairPlayGoldenPassthroughAndRefragment(t *testing.T) {
	tmpl, ct, pt := loadFairPlayGolden(t)
	fpDec, err := NewFairPlayDecrypter(tmpl)
	if err != nil {
		t.Fatal(err)
	}

	const timescale = 44100
	const sampleDur = 4096 // ~11 samples/sec
	const samplesPerFrag = 24

	// Build a 2-fragment FairPlay CBCS MP4 with two sample entries, pssh, and senc boxes.
	init := mp4ff.CreateEmptyInit()
	trak := init.AddEmptyTrack(timescale, "audio", "und")
	kid := make([]byte, 16)
	constIV := make([]byte, 16)
	trak.Mdia.Minf.Stbl.Stsd.AddChild(makeEncryptedAudioEntry("alac", "cbcs", kid, 0, constIV, 1, 0))
	trak.Mdia.Minf.Stbl.Stsd.AddChild(makeEncryptedAudioEntry("alac", "cbcs", kid, 0, constIV, 1, 0))

	var encBuf bytes.Buffer
	if err := init.Encode(&encBuf); err != nil {
		t.Fatal(err)
	}
	var decodeTime uint64
	for f := range 2 {
		frag, err := mp4ff.CreateFragment(uint32(f+1), trak.Tkhd.TrackID)
		if err != nil {
			t.Fatal(err)
		}
		frag.Moof.Traf.Tfhd.Flags |= mp4ff.TfhdSampleDescriptionIndexPresentFlag
		frag.Moof.Traf.Tfhd.SampleDescriptionIndex = uint32(f + 1)
		frag.Moof.AddChild(makeTestPSSH())
		for range samplesPerFrag {
			frag.AddFullSample(mp4ff.FullSample{
				Sample:     mp4ff.NewSample(mp4ff.SyncSampleFlags, sampleDur, uint32(len(ct)), 0),
				DecodeTime: decodeTime,
				Data:       bytes.Clone(ct),
			})
			decodeTime += sampleDur
		}
		if err := frag.Encode(&encBuf); err != nil {
			t.Fatal(err)
		}
	}

	keyOf := func(_ int, _ bool) (SampleDecrypter, error) { return fpDec, nil }

	t.Run("passthrough", func(t *testing.T) {
		var out bytes.Buffer
		var progress []uint64
		flushes := 0
		err := DecryptStream(context.Background(), bytes.NewReader(encBuf.Bytes()), &out, keyOf, StreamOptions{
			Mode:       OutputPassthrough,
			Check:      PlausibilityChecker("alac"),
			OnFlush:    func() { flushes++ },
			OnProgress: func(n uint64) { progress = append(progress, n) },
		})
		if err != nil {
			t.Fatalf("DecryptStream(passthrough) = %v", err)
		}
		if len(progress) != 2 || progress[1] != uint64(encBuf.Len()) {
			t.Fatalf("progress = %v, want 2 steps ending at %d", progress, encBuf.Len())
		}
		if flushes != 3 { // init + 2 fragments
			t.Fatalf("flushes = %d, want 3", flushes)
		}
		decoded, err := mp4ff.DecodeFile(bytes.NewReader(out.Bytes()))
		if err != nil {
			t.Fatalf("DecodeFile(passthrough) = %v", err)
		}
		totalSamples := 0
		for _, seg := range decoded.Segments {
			for _, frag := range seg.Fragments {
				if len(frag.Moof.Psshs) != 0 {
					t.Fatal("fragment pssh was not stripped")
				}
				if frag.Moof.Traf.Tfhd.SampleDescriptionIndex > 1 {
					t.Fatalf("fragment SampleDescriptionIndex = %d, want <= 1", frag.Moof.Traf.Tfhd.SampleDescriptionIndex)
				}
				ss, err := frag.GetFullSamples(decoded.Init.Moov.Mvex.Trex)
				if err != nil {
					t.Fatal(err)
				}
				for _, s := range ss {
					if !bytes.Equal(s.Data, pt) {
						t.Fatalf("passthrough sample %d does not match FairPlay golden plaintext", totalSamples)
					}
					totalSamples++
				}
			}
		}
		if totalSamples != 2*samplesPerFrag {
			t.Fatalf("totalSamples = %d, want %d", totalSamples, 2*samplesPerFrag)
		}
	})

	t.Run("refragment", func(t *testing.T) {
		var out bytes.Buffer
		flushes := 0
		err := DecryptStream(context.Background(), bytes.NewReader(encBuf.Bytes()), &out, keyOf, StreamOptions{
			Mode:             OutputRefragment,
			FragmentDuration: time.Second,
			DurationSeconds:  4.5,
			Check:            PlausibilityChecker("alac"),
			OnFlush:          func() { flushes++ },
		})
		if err != nil {
			t.Fatalf("DecryptStream(refragment) = %v", err)
		}
		decoded, err := mp4ff.DecodeFile(bytes.NewReader(out.Bytes()))
		if err != nil {
			t.Fatalf("DecodeFile(refragment) = %v", err)
		}
		fragCount := 0
		sampleCount := 0
		for _, seg := range decoded.Segments {
			for _, frag := range seg.Fragments {
				fragCount++
				ss, err := frag.GetFullSamples(decoded.Init.Moov.Mvex.Trex)
				if err != nil {
					t.Fatal(err)
				}
				for _, s := range ss {
					if !bytes.Equal(s.Data, pt) {
						t.Fatalf("refragment sample %d does not match FairPlay golden plaintext", sampleCount)
					}
					if s.DecodeTime != uint64(sampleCount)*sampleDur {
						t.Fatalf("sample %d DecodeTime = %d, want %d", sampleCount, s.DecodeTime, uint64(sampleCount)*sampleDur)
					}
					sampleCount++
				}
			}
		}
		// Each 24-sample fragment is ~2.23s -> splits into 3 chunks per input fragment = 6 total.
		if fragCount < 4 {
			t.Fatalf("refragment emitted %d chunks, want >= 4", fragCount)
		}
		if flushes != fragCount+1 {
			t.Fatalf("flushes = %d, want %d", flushes, fragCount+1)
		}
		if sampleCount != 2*samplesPerFrag {
			t.Fatalf("sampleCount = %d, want %d", sampleCount, 2*samplesPerFrag)
		}
	})
}

func encryptCENCSample(t *testing.T, key, iv8, plain []byte, subs []mp4ff.SubSamplePattern) []byte {
	t.Helper()
	block, err := aes.NewCipher(key)
	if err != nil {
		t.Fatal(err)
	}
	var iv [aes.BlockSize]byte
	copy(iv[:], iv8)
	stream := cipher.NewCTR(block, iv[:])
	out := bytes.Clone(plain)
	if len(subs) == 0 {
		stream.XORKeyStream(out, out)
		return out
	}
	at := 0
	for _, s := range subs {
		at += int(s.BytesOfClearData)
		end := at + int(s.BytesOfProtectedData)
		stream.XORKeyStream(out[at:end], out[at:end])
		at = end
	}
	return out
}

func TestDecryptStreamCENCFullAndSubsample(t *testing.T) {
	key := []byte{0x10, 0x11, 0x12, 0x13, 0x14, 0x15, 0x16, 0x17, 0x18, 0x19, 0x1a, 0x1b, 0x1c, 0x1d, 0x1e, 0x1f}
	kid := []byte{0xaa, 0xbb, 0xcc, 0xdd, 0xee, 0xff, 0x00, 0x11, 0x22, 0x33, 0x44, 0x55, 0x66, 0x77, 0x88, 0x99}

	init := mp4ff.CreateEmptyInit()
	trak := init.AddEmptyTrack(44100, "audio", "und")
	trak.Mdia.Minf.Stbl.Stsd.AddChild(makeEncryptedAudioEntry("mp4a", "cenc", kid, 8, nil, 0, 0))

	var encBuf bytes.Buffer
	if err := init.Encode(&encBuf); err != nil {
		t.Fatal(err)
	}

	var expected [][]byte
	var decodeTime uint64
	const sampleDur = 1024

	// Fragment 1: full-sample CENC with 8-byte per-sample IVs.
	frag1, err := mp4ff.CreateFragment(1, trak.Tkhd.TrackID)
	if err != nil {
		t.Fatal(err)
	}
	senc1 := mp4ff.CreateSencBox()
	senc1.SetPerSampleIVSize(8)
	for i := range 20 {
		plain := make([]byte, 48+i)
		plain[0] = 0x20 // AAC CPE, instance 0 (plausible AAC)
		for j := 1; j < len(plain); j++ {
			plain[j] = byte(i + j)
		}
		iv := []byte{0, 0, 0, 0, 0, 0, 0, byte(i + 1)}
		ct := encryptCENCSample(t, key, iv, plain, nil)
		expected = append(expected, plain)
		frag1.AddFullSample(mp4ff.FullSample{
			Sample:     mp4ff.NewSample(mp4ff.SyncSampleFlags, sampleDur, uint32(len(ct)), 0),
			DecodeTime: decodeTime,
			Data:       ct,
		})
		if err := senc1.AddSample(mp4ff.SencSample{IV: iv}); err != nil {
			t.Fatal(err)
		}
		decodeTime += sampleDur
	}
	frag1.Moof.Traf.AddChild(senc1)
	if err := frag1.Encode(&encBuf); err != nil {
		t.Fatal(err)
	}

	// Fragment 2: subsample CENC (clear + protected + clear + protected; continuous CTR counter).
	frag2, err := mp4ff.CreateFragment(2, trak.Tkhd.TrackID)
	if err != nil {
		t.Fatal(err)
	}
	senc2 := mp4ff.CreateSencBox()
	senc2.SetPerSampleIVSize(8)
	senc2.Flags = 0x02 // ISO 23001-7 UseSubSampleEncryption
	for i := range 20 {
		plain := make([]byte, 64)
		plain[0] = 0x00 // AAC SCE, instance 0
		for j := 1; j < len(plain); j++ {
			plain[j] = byte(0x80 + i + j)
		}
		subs := []mp4ff.SubSamplePattern{
			{BytesOfClearData: 4, BytesOfProtectedData: 20},
			{BytesOfClearData: 8, BytesOfProtectedData: 32},
		}
		iv := []byte{1, 0, 0, 0, 0, 0, 0, byte(i + 1)}
		ct := encryptCENCSample(t, key, iv, plain, subs)
		expected = append(expected, plain)
		frag2.AddFullSample(mp4ff.FullSample{
			Sample:     mp4ff.NewSample(mp4ff.SyncSampleFlags, sampleDur, uint32(len(ct)), 0),
			DecodeTime: decodeTime,
			Data:       ct,
		})
		if err := senc2.AddSample(mp4ff.SencSample{IV: iv, SubSamples: subs}); err != nil {
			t.Fatal(err)
		}
		decodeTime += sampleDur
	}
	frag2.Moof.Traf.AddChild(senc2)
	if err := frag2.Encode(&encBuf); err != nil {
		t.Fatal(err)
	}

	cencDec, err := NewCENCDecrypter(key)
	if err != nil {
		t.Fatal(err)
	}
	keyOf := func(_ int, _ bool) (SampleDecrypter, error) { return cencDec, nil }

	for _, tc := range []struct {
		name string
		mode OutputMode
	}{
		{"passthrough", OutputPassthrough},
		{"refragment", OutputRefragment},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var out bytes.Buffer
			err := DecryptStream(context.Background(), bytes.NewReader(encBuf.Bytes()), &out, keyOf, StreamOptions{
				Mode:             tc.mode,
				FragmentDuration: 250 * time.Millisecond,
				PrimingSamples:   AACPrimingSamples,
				Check:            PlausibilityChecker("aac"),
			})
			if err != nil {
				t.Fatalf("DecryptStream(%s) = %v", tc.name, err)
			}
			decoded, err := mp4ff.DecodeFile(bytes.NewReader(out.Bytes()))
			if err != nil {
				t.Fatalf("DecodeFile(%s) = %v", tc.name, err)
			}
			if decoded.Init.Moov.Trak.Mdia.Minf.Stbl.Stsd.Children[0].Type() != "mp4a" {
				t.Fatalf("decrypted entry type = %q, want mp4a", decoded.Init.Moov.Trak.Mdia.Minf.Stbl.Stsd.Children[0].Type())
			}
			var got [][]byte
			for _, seg := range decoded.Segments {
				for _, frag := range seg.Fragments {
					if ok, _ := frag.Moof.Traf.ContainsSencBox(); ok {
						t.Fatal("senc box was not stripped from decrypted fragment")
					}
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
				t.Fatalf("got %d samples, want %d", len(got), len(expected))
			}
			for i := range expected {
				if !bytes.Equal(got[i], expected[i]) {
					t.Fatalf("%s sample %d mismatch:\ngot  %x\nwant %x", tc.name, i, got[i], expected[i])
				}
			}
		})
	}

	// Verify NewCENCDecrypterWithDefaultIV and error paths.
	defIV := []byte{1, 2, 3, 4, 5, 6, 7, 8}
	dDef, err := NewCENCDecrypterWithDefaultIV(key, defIV)
	if err != nil {
		t.Fatal(err)
	}
	plain := []byte("hello widevine cenc default iv!!")
	ct := encryptCENCSample(t, key, defIV, plain, nil)
	if err := dDef.DecryptSample(ct, SampleEncryption{}); err != nil {
		t.Fatalf("default IV decrypt = %v", err)
	}
	if !bytes.Equal(ct, plain) {
		t.Fatalf("default IV output = %q, want %q", ct, plain)
	}
	if err := cencDec.DecryptSample(make([]byte, 16), SampleEncryption{}); err == nil {
		t.Fatal("expected error for missing IV")
	}
	if err := cencDec.DecryptSample(make([]byte, 16), SampleEncryption{
		IV:         defIV,
		SubSamples: []mp4ff.SubSamplePattern{{BytesOfClearData: 10, BytesOfProtectedData: 10}},
	}); err == nil {
		t.Fatal("expected error for out-of-bounds subsample")
	}
}

// TestDecryptStreamCENCWithSaioNonZeroMoofOffset guards against regressions
// where ParseReadSenc used moofStartPos=0 instead of moof.StartPos, causing
// saio relative-offset validation to fail on real CENC files in passthrough mode.
func TestDecryptStreamCENCWithSaioNonZeroMoofOffset(t *testing.T) {
	key := []byte("0123456789abcdef")
	iv := []byte("12345678")
	kid := mp4ff.UUID([]byte("fedcba9876543210"))

	init := mp4ff.CreateEmptyInit()
	trak := init.AddEmptyTrack(44100, "audio", "und")
	trak.Mdia.Minf.Stbl.Stsd.AddChild(mp4ff.NewAudioSampleEntryBox("mp4a"))
	ipd, err := mp4ff.InitProtect(init, key, iv, "cenc", kid, nil)
	if err != nil {
		t.Fatalf("InitProtect: %v", err)
	}

	frag, err := mp4ff.CreateFragment(1, trak.Tkhd.TrackID)
	if err != nil {
		t.Fatal(err)
	}
	var expected [][]byte
	for i := range 8 {
		plain := bytes.Repeat([]byte{byte(0x20 + i)}, 48)
		expected = append(expected, bytes.Clone(plain))
		frag.AddFullSample(mp4ff.FullSample{
			Sample:     mp4ff.NewSample(mp4ff.SyncSampleFlags, 1024, uint32(len(plain)), 0),
			DecodeTime: uint64(i * 1024),
			Data:       plain,
		})
	}
	if _, err := mp4ff.EncryptFragment(frag, key, iv, ipd); err != nil {
		t.Fatalf("EncryptFragment: %v", err)
	}

	var encBuf bytes.Buffer
	if err := init.Encode(&encBuf); err != nil {
		t.Fatal(err)
	}
	if err := frag.Encode(&encBuf); err != nil {
		t.Fatal(err)
	}

	dec, err := NewCENCDecrypter(key)
	if err != nil {
		t.Fatal(err)
	}
	for _, mode := range []OutputMode{OutputPassthrough, OutputRefragment} {
		var out bytes.Buffer
		if err := DecryptStream(context.Background(), bytes.NewReader(encBuf.Bytes()), &out,
			func(int, bool) (SampleDecrypter, error) { return dec, nil },
			StreamOptions{Mode: mode},
		); err != nil {
			t.Fatalf("DecryptStream(mode=%d) with saio+senc failed: %v", mode, err)
		}
		decoded, err := mp4ff.DecodeFile(bytes.NewReader(out.Bytes()))
		if err != nil {
			t.Fatalf("DecodeFile(mode=%d): %v", mode, err)
		}
		idx := 0
		for _, seg := range decoded.Segments {
			for _, f := range seg.Fragments {
				ss, err := f.GetFullSamples(decoded.Init.Moov.Mvex.Trex)
				if err != nil {
					t.Fatal(err)
				}
				for _, s := range ss {
					if !bytes.Equal(s.Data, expected[idx]) {
						t.Fatalf("mode %d sample %d mismatch", mode, idx)
					}
					idx++
				}
			}
		}
		if idx != len(expected) {
			t.Fatalf("mode %d decoded %d samples, want %d", mode, idx, len(expected))
		}
	}
}

func TestPlausibilityAndWrongKeyRetry(t *testing.T) {
	// Unit checks for PlausibleALAC / PlausibleAAC / PlausibilityChecker.
	if !PlausibleALAC([]byte{0x20, 0x00, 0x00, 0xff}) {
		t.Fatal("valid stereo ALAC header rejected")
	}
	if !PlausibleALAC([]byte{0x00, 0x00, 0x1f}) {
		t.Fatal("valid mono ALAC header rejected")
	}
	if PlausibleALAC([]byte{0x20, 0x01, 0x00}) || PlausibleALAC([]byte{0x60, 0x00, 0x00}) || PlausibleALAC([]byte{0x00, 0x00}) {
		t.Fatal("invalid ALAC header accepted")
	}
	if !PlausibleAAC([]byte{0x20}) || !PlausibleAAC([]byte{0x01}) {
		t.Fatal("valid AAC header rejected")
	}
	if PlausibleAAC([]byte{0x22}) || PlausibleAAC([]byte{0x80}) || PlausibleAAC(nil) {
		t.Fatal("invalid AAC header accepted")
	}
	if PlausibilityChecker("ec-3") != nil {
		t.Fatal("expected nil checker for ec-3")
	}

	xorDec := func(mask byte) SampleDecrypter {
		return SampleDecrypterFunc(func(s []byte, _ SampleEncryption) error {
			for i := range len(s) / 16 * 16 {
				s[i] ^= mask
			}
			return nil
		})
	}

	// Build a 2-fragment stream (desc 1 and desc 2) whose plaintext starts with valid ALAC headers.
	init := mp4ff.CreateEmptyInit()
	trak := init.AddEmptyTrack(96000, "audio", "und")
	trak.Mdia.Minf.Stbl.Stsd.AddChild(mp4ff.NewAudioSampleEntryBox("alac"))
	trak.Mdia.Minf.Stbl.Stsd.AddChild(mp4ff.NewAudioSampleEntryBox("alac"))
	var encBuf bytes.Buffer
	_ = init.Encode(&encBuf)

	rightMasks := map[int]byte{1: 0x5a, 2: 0xa5}
	var expected [][]byte
	var dt uint64
	for f := range 2 {
		desc := f + 1
		frag, _ := mp4ff.CreateFragment(uint32(desc), trak.Tkhd.TrackID)
		frag.Moof.Traf.Tfhd.Flags |= mp4ff.TfhdSampleDescriptionIndexPresentFlag
		frag.Moof.Traf.Tfhd.SampleDescriptionIndex = uint32(desc)
		for i := range 10 {
			plain := make([]byte, 32)
			plain[0] = 0x20 // CPE, instance 0
			plain[1] = 0x00
			plain[2] = 0x10 // top 3 bits of byte 2 are zero -> unused == 0
			plain[3] = byte(desc)
			plain[4] = byte(i)
			expected = append(expected, bytes.Clone(plain))
			ct := bytes.Clone(plain)
			_ = xorDec(rightMasks[desc]).DecryptSample(ct, SampleEncryption{})
			frag.AddFullSample(mp4ff.FullSample{
				Sample:     mp4ff.NewSample(mp4ff.SyncSampleFlags, 4096, uint32(len(ct)), 0),
				DecodeTime: dt,
				Data:       ct,
			})
			dt += 4096
		}
		_ = frag.Encode(&encBuf)
	}

	for _, mode := range []OutputMode{OutputPassthrough, OutputRefragment} {
		askedFresh := map[int]int{}
		keyOf := func(desc int, fresh bool) (SampleDecrypter, error) {
			if fresh {
				askedFresh[desc]++
				return xorDec(rightMasks[desc]), nil
			}
			if desc == 2 {
				return xorDec(0x33), nil // stale key decrypting to noise
			}
			return xorDec(rightMasks[desc]), nil
		}
		var out bytes.Buffer
		err := DecryptStream(context.Background(), bytes.NewReader(encBuf.Bytes()), &out, keyOf, StreamOptions{
			Mode:  mode,
			Check: PlausibilityChecker("alac"),
		})
		if err != nil {
			t.Fatalf("mode %d wrong-key retry failed: %v", mode, err)
		}
		if askedFresh[1] != 0 || askedFresh[2] != 1 {
			t.Fatalf("mode %d askedFresh = %v, want {2: 1}", mode, askedFresh)
		}
		decoded, err := mp4ff.DecodeFile(bytes.NewReader(out.Bytes()))
		if err != nil {
			t.Fatal(err)
		}
		idx := 0
		for _, seg := range decoded.Segments {
			for _, frag := range seg.Fragments {
				ss, _ := frag.GetFullSamples(decoded.Init.Moov.Mvex.Trex)
				for _, s := range ss {
					if !bytes.Equal(s.Data, expected[idx]) {
						t.Fatalf("mode %d sample %d mismatch after key refresh", mode, idx)
					}
					idx++
				}
			}
		}
		if idx != len(expected) {
			t.Fatalf("mode %d got %d samples, want %d", mode, idx, len(expected))
		}

		// When even the fresh key produces noise, DecryptStream must return ErrPlausibilityFailed.
		err = DecryptStream(context.Background(), bytes.NewReader(encBuf.Bytes()), &bytes.Buffer{},
			func(int, bool) (SampleDecrypter, error) { return xorDec(0x33), nil },
			StreamOptions{Mode: mode, Check: PlausibilityChecker("alac")},
		)
		if !errors.Is(err, ErrPlausibilityFailed) {
			t.Fatalf("mode %d persistent bad key err = %v, want ErrPlausibilityFailed", mode, err)
		}
	}
}

func makeLoudnessSetV1(eq, downmix, drc byte, samplePeak, truePeak uint16, lkfsCode byte) []byte {
	ids := uint16(downmix&0x7f)<<6 | uint16(drc&0x3f)
	peaks := uint32(samplePeak&0xfff)<<12 | uint32(truePeak&0xfff)
	return []byte{
		eq & 0x3f,
		byte(ids >> 8), byte(ids),
		byte(peaks >> 16), byte(peaks >> 8), byte(peaks),
		0x23, // measurement system / reliability
		1,    // measurement_count
		programLoudness, lkfsCode, 0x23,
	}
}

func TestReadLoudnessAndSoundCheck(t *testing.T) {
	// Track: -16 LKFS (code 167 -> -57.75 + 0.25*167 = -16.0), truePeak = 782 -> 20 - 782/32 = -4.4375 dB.
	// Album: -13.75 LKFS (code 176 -> -57.75 + 0.25*176 = -13.75), truePeak = 727 -> 20 - 727/32 = -2.71875 dB.
	tlouBody := append([]byte{1, 0, 0, 0, 2}, makeLoudnessSetV1(0, 5, 0, 0, 640, 200)...) // downmix=5 -> skipped
	tlouBody = append(tlouBody, makeLoudnessSetV1(0, 0, 0, 800, 782, 167)...)

	alouBody := append([]byte{1, 0, 0, 0, 1}, makeLoudnessSetV1(0, 0, 0, 0, 727, 176)...)

	ludt := mp4Box("ludt", append(mp4Box("tlou", tlouBody), mp4Box("alou", alouBody)...))
	udta := mp4Box("udta", ludt)
	trak := mp4Box("trak", udta)
	moov := mp4Box("moov", trak)
	ftyp := mp4Box("ftyp", []byte("M4A \x00\x00\x00\x00M4A "))
	stream := append(append(ftyp, moov...), mp4Box("mdat", []byte("trailing"))...)

	head, err := ReadHeader(bytes.NewReader(stream))
	if err != nil {
		t.Fatalf("ReadHeader = %v", err)
	}
	l, ok := ReadLoudness(head)
	if !ok {
		t.Fatalf("ReadLoudness ok = false, got %+v", l)
	}
	if l.LKFS != -16.0 {
		t.Fatalf("track LKFS = %v, want -16", l.LKFS)
	}
	if gotDB := 20 * math.Log10(l.Peak); math.Abs(gotDB-(-4.4375)) > 1e-9 {
		t.Fatalf("track peak = %v dB, want -4.4375 dB", gotDB)
	}
	if l.Album == nil || l.Album.LKFS != -13.75 {
		t.Fatalf("album loudness = %+v, want -13.75 LKFS", l.Album)
	}
	if gotDB := 20 * math.Log10(l.Album.Peak); math.Abs(gotDB-(-2.71875)) > 1e-9 {
		t.Fatalf("album peak = %v dB, want -2.71875 dB", gotDB)
	}

	// Sound Check gains (-16 LKFS target).
	if g := l.SoundCheckGain(); g != 0 {
		t.Fatalf("SoundCheckGain(-16) = %v, want 0", g)
	}
	if g := l.AlbumSoundCheckGain(); g != -2.25 {
		t.Fatalf("AlbumSoundCheckGain(-13.75) = %v, want -2.25", g)
	}
	if g := l.SoundCheckGainFor(-14.0); g != 2.0 {
		t.Fatalf("SoundCheckGainFor(-14) = %v, want 2.0", g)
	}

	// Sample peak fallback when truePeak == 0, plus version 0 box and truncated box check.
	v0 := []byte{0, 0, 0, 0, 0, 0, 0x28, 0x00, 0x00, 0x23, 1, programLoudness, 211, 0x23} // samplePeak=640 (0 dB), LKFS=-5
	lv0, ok := ParseLoudnessBox(v0)
	if !ok || lv0.LKFS != -5 || math.Abs(lv0.Peak-1.0) > 1e-9 {
		t.Fatalf("v0 ParseLoudnessBox = (%+v, %v), want (-5 LKFS, peak 1.0)", lv0, ok)
	}
	if _, ok := ParseLoudnessBox(v0[:len(v0)-2]); ok {
		t.Fatal("truncated tlou should not parse")
	}

	// Missing moov returns ok=false with non-nil zero Album.
	empty, ok := ReadLoudness(ftyp)
	if ok || empty.Album == nil || empty.SoundCheckGain() != 0 || empty.AlbumSoundCheckGain() != 0 {
		t.Fatalf("empty loudness = (%+v, %v)", empty, ok)
	}
}

func TestDecryptStreamCENCMixedClearAndEncrypted(t *testing.T) {
	key := []byte{0x20, 0x21, 0x22, 0x23, 0x24, 0x25, 0x26, 0x27, 0x28, 0x29, 0x2a, 0x2b, 0x2c, 0x2d, 0x2e, 0x2f}
	kid := []byte{0x11, 0x22, 0x33, 0x44, 0x55, 0x66, 0x77, 0x88, 0x99, 0xaa, 0xbb, 0xcc, 0xdd, 0xee, 0xff, 0x00}

	init := mp4ff.CreateEmptyInit()
	trak := init.AddEmptyTrack(44100, "audio", "und")
	trak.Mdia.Minf.Stbl.Stsd.AddChild(makeEncryptedAudioEntry("mp4a", "cenc", kid, 8, nil, 0, 0))

	var streamBuf bytes.Buffer
	if err := init.Encode(&streamBuf); err != nil {
		t.Fatal(err)
	}

	const sampleDur = 1024
	var expected [][]byte
	var decodeTime uint64

	// Fragment 1: clear (no senc box, no default constant IV).
	frag1, err := mp4ff.CreateFragment(1, trak.Tkhd.TrackID)
	if err != nil {
		t.Fatal(err)
	}
	for i := range 6 {
		plain := make([]byte, 40+i)
		plain[0] = 0x20
		for j := 1; j < len(plain); j++ {
			plain[j] = byte(0x10 + i + j)
		}
		expected = append(expected, plain)
		frag1.AddFullSample(mp4ff.FullSample{
			Sample:     mp4ff.NewSample(mp4ff.SyncSampleFlags, sampleDur, uint32(len(plain)), 0),
			DecodeTime: decodeTime,
			Data:       bytes.Clone(plain),
		})
		decodeTime += sampleDur
	}
	if err := frag1.Encode(&streamBuf); err != nil {
		t.Fatal(err)
	}

	// Fragment 2: encrypted CENC fragment with per-sample IVs.
	frag2, err := mp4ff.CreateFragment(2, trak.Tkhd.TrackID)
	if err != nil {
		t.Fatal(err)
	}
	senc2 := mp4ff.CreateSencBox()
	senc2.SetPerSampleIVSize(8)
	for i := range 8 {
		plain := make([]byte, 48+i)
		plain[0] = 0x20
		for j := 1; j < len(plain); j++ {
			plain[j] = byte(0x50 + i + j)
		}
		iv := []byte{0, 0, 0, 0, 0, 0, 0, byte(i + 1)}
		ct := encryptCENCSample(t, key, iv, plain, nil)
		expected = append(expected, plain)
		frag2.AddFullSample(mp4ff.FullSample{
			Sample:     mp4ff.NewSample(mp4ff.SyncSampleFlags, sampleDur, uint32(len(ct)), 0),
			DecodeTime: decodeTime,
			Data:       ct,
		})
		if err := senc2.AddSample(mp4ff.SencSample{IV: iv}); err != nil {
			t.Fatal(err)
		}
		decodeTime += sampleDur
	}
	frag2.Moof.Traf.AddChild(senc2)
	if err := frag2.Encode(&streamBuf); err != nil {
		t.Fatal(err)
	}

	// Fragment 3: trailing clear fragment.
	frag3, err := mp4ff.CreateFragment(3, trak.Tkhd.TrackID)
	if err != nil {
		t.Fatal(err)
	}
	for i := range 4 {
		plain := make([]byte, 36+i)
		plain[0] = 0x00
		for j := 1; j < len(plain); j++ {
			plain[j] = byte(0x90 + i + j)
		}
		expected = append(expected, plain)
		frag3.AddFullSample(mp4ff.FullSample{
			Sample:     mp4ff.NewSample(mp4ff.SyncSampleFlags, sampleDur, uint32(len(plain)), 0),
			DecodeTime: decodeTime,
			Data:       bytes.Clone(plain),
		})
		decodeTime += sampleDur
	}
	if err := frag3.Encode(&streamBuf); err != nil {
		t.Fatal(err)
	}

	cencDec, err := NewCENCDecrypter(key)
	if err != nil {
		t.Fatal(err)
	}
	keyOf := func(_ int, _ bool) (SampleDecrypter, error) { return cencDec, nil }

	for _, tc := range []struct {
		name string
		mode OutputMode
	}{
		{"passthrough", OutputPassthrough},
		{"refragment", OutputRefragment},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var out bytes.Buffer
			if err := DecryptStream(context.Background(), bytes.NewReader(streamBuf.Bytes()), &out, keyOf, StreamOptions{
				Mode:             tc.mode,
				FragmentDuration: 200 * time.Millisecond,
			}); err != nil {
				t.Fatalf("DecryptStream(%s) = %v", tc.name, err)
			}
			decoded, err := mp4ff.DecodeFile(bytes.NewReader(out.Bytes()))
			if err != nil {
				t.Fatalf("DecodeFile(%s) = %v", tc.name, err)
			}
			idx := 0
			for _, seg := range decoded.Segments {
				for _, frag := range seg.Fragments {
					ss, err := frag.GetFullSamples(decoded.Init.Moov.Mvex.Trex)
					if err != nil {
						t.Fatal(err)
					}
					for _, s := range ss {
						if idx >= len(expected) || !bytes.Equal(s.Data, expected[idx]) {
							t.Fatalf("%s sample %d mismatch", tc.name, idx)
						}
						idx++
					}
				}
			}
			if idx != len(expected) {
				t.Fatalf("%s got %d samples, want %d", tc.name, idx, len(expected))
			}
		})
	}

	// Malformed senc (fewer IV entries than samples) on an encrypted fragment must still fail.
	var badBuf bytes.Buffer
	if err := init.Encode(&badBuf); err != nil {
		t.Fatal(err)
	}
	badFrag, err := mp4ff.CreateFragment(1, trak.Tkhd.TrackID)
	if err != nil {
		t.Fatal(err)
	}
	badSenc := mp4ff.CreateSencBox()
	badSenc.SetPerSampleIVSize(8)
	for i := range 2 {
		badFrag.AddFullSample(mp4ff.FullSample{
			Sample:     mp4ff.NewSample(mp4ff.SyncSampleFlags, sampleDur, 32, 0),
			DecodeTime: uint64(i * sampleDur),
			Data:       make([]byte, 32),
		})
	}
	if err := badSenc.AddSample(mp4ff.SencSample{IV: []byte{1, 2, 3, 4, 5, 6, 7, 8}}); err != nil {
		t.Fatal(err)
	}
	badFrag.Moof.Traf.AddChild(badSenc)
	if err := badFrag.Encode(&badBuf); err != nil {
		t.Fatal(err)
	}
	for _, mode := range []OutputMode{OutputPassthrough, OutputRefragment} {
		if err := DecryptStream(context.Background(), bytes.NewReader(badBuf.Bytes()), &bytes.Buffer{}, keyOf, StreamOptions{Mode: mode}); err == nil {
			t.Fatalf("mode %d accepted mismatched senc entry count", mode)
		}
	}
}

func TestRepairALACTerminatorsAndVerifyMP4Layout(t *testing.T) {
	badPacket := minimalUncompressedALACPacket(false)
	badMP4 := minimalAudioMP4("alac", badPacket)

	// Layout verification catches the missing TYPE_END before repair.
	if err := VerifyMP4Layout(context.Background(), bytes.NewReader(badMP4), int64(len(badMP4))); err == nil {
		t.Fatal("VerifyMP4Layout passed on ALAC packet lacking TYPE_END")
	}

	// RepairALACTerminators fixes the missing TYPE_END and zeroes trailing pad bits.
	repaired, patched, err := RepairALACTerminators(badMP4)
	if err != nil {
		t.Fatalf("RepairALACTerminators = %v", err)
	}
	if patched != 1 {
		t.Fatalf("patched = %d, want 1", patched)
	}
	repairedPacket := mdatPayload(t, repaired)
	const bodyEndBit = 31
	if got := showBits(repairedPacket, bodyEndBit, 3); got != 7 {
		t.Fatalf("end tag bits = %03b, want 111", got)
	}
	for bit := bodyEndBit + 3; bit < len(repairedPacket)*8; bit++ {
		if got := showBits(repairedPacket, bit, 1); got != 0 {
			t.Fatalf("padding bit %d = %d, want 0", bit, got)
		}
	}

	// After repair, VerifyMP4Layout and VerifyMP4FileLayout pass cleanly.
	if err := VerifyMP4Layout(context.Background(), bytes.NewReader(repaired), int64(len(repaired))); err != nil {
		t.Fatalf("VerifyMP4Layout(repaired) = %v", err)
	}
	tmpPath := filepath.Join(t.TempDir(), "repaired.m4a")
	if err := os.WriteFile(tmpPath, repaired, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := VerifyMP4FileLayout(context.Background(), tmpPath); err != nil {
		t.Fatalf("VerifyMP4FileLayout = %v", err)
	}

	// Repairing an already-clean ALAC MP4 is a no-op.
	again, patchedAgain, err := RepairALACTerminators(repaired)
	if err != nil || patchedAgain != 0 || !bytes.Equal(again, repaired) {
		t.Fatalf("second repair = (patched=%d, err=%v)", patchedAgain, err)
	}

	// Non-ALAC (mp4a) passes layout check and is untouched by RepairALACTerminators.
	aacMP4 := minimalAudioMP4("mp4a", badPacket)
	if err := VerifyMP4Layout(context.Background(), bytes.NewReader(aacMP4), int64(len(aacMP4))); err != nil {
		t.Fatalf("VerifyMP4Layout(mp4a) = %v", err)
	}
	aacOut, aacPatched, err := RepairALACTerminators(aacMP4)
	if err != nil || aacPatched != 0 || !bytes.Equal(aacOut, aacMP4) {
		t.Fatalf("RepairALACTerminators(mp4a) = (patched=%d, err=%v)", aacPatched, err)
	}

	// Layout error cases: truncated file, stray trailing bytes, sample outside mdat.
	if err := VerifyMP4Layout(context.Background(), bytes.NewReader(repaired[:len(repaired)-5]), int64(len(repaired)-5)); err == nil {
		t.Fatal("VerifyMP4Layout accepted truncated file")
	}
	withStray := append(bytes.Clone(repaired), 0xde, 0xad, 0xbe)
	if err := VerifyMP4Layout(context.Background(), bytes.NewReader(withStray), int64(len(withStray))); err == nil {
		t.Fatal("VerifyMP4Layout accepted stray trailing bytes")
	}
	// Direct ScanALACPackets check with bad offset/EOF.
	params := ALACParams{MaxSamplesPerFrame: 1, SampleSize: 8, RiceHistoryMult: 40, RiceInitialHistory: 10, RiceLimit: 14, Channels: 1}
	if err := ScanALACPackets(context.Background(), bytes.NewReader(repairedPacket), int64(len(repairedPacket)), params, []SampleLocation{{Offset: 0, Size: len(repairedPacket)}}); err != nil {
		t.Fatalf("ScanALACPackets(valid) = %v", err)
	}
	if err := ScanALACPackets(context.Background(), bytes.NewReader(badPacket), int64(len(badPacket)), params, []SampleLocation{{Offset: 0, Size: len(badPacket)}}); err == nil {
		t.Fatal("ScanALACPackets accepted unterminated packet")
	}
}

func TestALACEscapeFrameStrictTailDetectionAndRepair(t *testing.T) {
	// Full 24-bit stereo 4096-sample escape frame (24580 bytes) matching Apple Music's
	// real packaging layout: 23-bit header + 196608-bit PCM + 3-bit END + 6-bit pad.
	params24 := ALACParams{
		MaxSamplesPerFrame: 4096,
		SampleSize:         24,
		RiceHistoryMult:    40,
		RiceInitialHistory: 10,
		RiceLimit:          14,
		Channels:           2,
	}
	makeEscape24 := func(tail4 [4]byte) []byte {
		pkt := make([]byte, 24580)
		// 3-bit CPE (1), 4-bit inst (0), 12-bit unused (0), hasSize=0, extraBits=0, notCompressed=1
		pkt[0] = 0b001_0000_0
		pkt[1] = 0
		pkt[2] = 0b000_0_00_1_0
		// Tail 4 bytes (bytes 24576..24579)
		copy(pkt[24576:], tail4[:])
		return pkt
	}

	// 1. Canonical clean escape frame: bit 0 of byte 24578 = 1, byte 24579 = 0xC0 (111 + 000000).
	clean := makeEscape24([4]byte{0x12, 0x34, 0x55, 0xC0})
	st := InspectALACPacket(clean, params24)
	if !st.Valid() || !st.IsEscape || !st.HasEndTag || !st.CleanPadding || st.DamagedEscape() || st.NeedsRepair() || !st.CleanTerminator() {
		t.Fatalf("clean escape inspection = %+v, want clean escape frame", st)
	}
	if st.BodyEndBit != 196631 || st.TrailingPadBits != 6 {
		t.Fatalf("clean escape bit offsets = (bodyEnd=%d, pad=%d), want (196631, 6)", st.BodyEndBit, st.TrailingPadBits)
	}

	// 2. Visible damaged escape frame: glibc 0x6010 chunk size overwrite (`10 60 00 00`).
	visible := makeEscape24([4]byte{0x10, 0x60, 0x00, 0x00})
	st = InspectALACPacket(visible, params24)
	if !st.Valid() || !st.IsEscape || st.HasEndTag || !st.DamagedEscape() || st.InvisibleDamagedEscape() || !st.NeedsRepair() || st.CleanTerminator() {
		t.Fatalf("visible damaged escape inspection = %+v", st)
	}

	// 3. "Invisible" damaged escape frame: END tag happens to be 111 but trailing 6 pad bits are
	// non-zero (e.g. real-world tail 111111101 -> penultimate LSB 1, last byte 0xFD).
	invisible := makeEscape24([4]byte{0xab, 0xcd, 0x01, 0xFD})
	st = InspectALACPacket(invisible, params24)
	if !st.Valid() || !st.IsEscape || !st.HasEndTag || st.CleanPadding || !st.DamagedEscape() || !st.InvisibleDamagedEscape() || !st.NeedsRepair() || st.CleanTerminator() {
		t.Fatalf("invisible damaged escape inspection = %+v", st)
	}

	// VerifyMP4Layout must reject the invisible damaged escape frame.
	invisibleMP4 := minimalALACMP4WithParams(params24, [][]byte{clean, visible, invisible})
	if err := VerifyMP4Layout(context.Background(), bytes.NewReader(invisibleMP4), int64(len(invisibleMP4))); err == nil {
		t.Fatal("VerifyMP4Layout accepted MP4 with damaged escape frames")
	}

	// RepairALAC patches both visible (#2) and invisible (#3) escape frames and reports exact counts/indices.
	repaired, report, err := RepairALAC(invisibleMP4)
	if err != nil {
		t.Fatalf("RepairALAC = %v", err)
	}
	if report.PatchedPackets != 2 || report.DamagedEscapeFrames != 2 || report.InvisibleDamagedFrames != 1 || report.TotalPackets != 3 || report.SamplesPerFrame != 4096 {
		t.Fatalf("RepairALAC report = %+v, want patched=2 damaged=2 invisible=1 total=3 spf=4096", report)
	}
	if len(report.DamagedFrameIndices) != 2 || report.DamagedFrameIndices[0] != 2 || report.DamagedFrameIndices[1] != 3 {
		t.Fatalf("DamagedFrameIndices = %v, want [2 3]", report.DamagedFrameIndices)
	}

	// After repair, VerifyMP4Layout passes and a second RepairALAC is an idempotent no-op.
	if err := VerifyMP4Layout(context.Background(), bytes.NewReader(repaired), int64(len(repaired))); err != nil {
		t.Fatalf("VerifyMP4Layout(repaired) = %v", err)
	}
	again, report2, err := RepairALAC(repaired)
	if err != nil || report2.PatchedPackets != 0 || report2.DamagedEscapeFrames != 0 || !bytes.Equal(again, repaired) {
		t.Fatalf("second RepairALAC = (report=%+v, err=%v)", report2, err)
	}

	// Verify invisible-only MP4 is also rejected before repair and reported accurately.
	invOnly := minimalALACMP4WithParams(params24, [][]byte{invisible})
	if err := VerifyMP4Layout(context.Background(), bytes.NewReader(invOnly), int64(len(invOnly))); err == nil {
		t.Fatal("VerifyMP4Layout accepted invisible-only damaged escape frame")
	}
	_, invReport, err := RepairALAC(invOnly)
	if err != nil || invReport.PatchedPackets != 1 || invReport.DamagedEscapeFrames != 1 || invReport.InvisibleDamagedFrames != 1 {
		t.Fatalf("RepairALAC(invOnly) = (report=%+v, err=%v)", invReport, err)
	}

	// Verify PatchALACPacketTerminator works standalone on a copy of the invisible packet.
	patchedInv := bytes.Clone(invisible)
	if !PatchALACPacketTerminator(patchedInv, st.BodyEndBit) {
		t.Fatal("PatchALACPacketTerminator returned false")
	}
	if patchedInv[24579] != 0xC0 || patchedInv[24578]&1 != 1 {
		t.Fatalf("patched tail = %02x %02x, want LSB=1 and 0xC0", patchedInv[24578], patchedInv[24579])
	}
	if after := InspectALACPacket(patchedInv, params24); !after.CleanTerminator() || after.DamagedEscape() {
		t.Fatalf("after PatchALACPacketTerminator inspection = %+v", after)
	}
}

func minimalALACMP4WithParams(params ALACParams, packets [][]byte) []byte {
	ftyp := mp4Box("ftyp", append([]byte("M4A \x00\x00\x00\x00M4A "), []byte("mp42")...))
	var mdatBody []byte
	for _, p := range packets {
		mdatBody = append(mdatBody, p...)
	}
	mdat := mp4Box("mdat", mdatBody)
	chunkOffset := uint32(len(ftyp) + 8)

	cookie := make([]byte, 28)
	binary.BigEndian.PutUint32(cookie[4:8], params.MaxSamplesPerFrame)
	cookie[9] = params.SampleSize
	cookie[10] = params.RiceHistoryMult
	cookie[11] = params.RiceInitialHistory
	cookie[12] = params.RiceLimit
	cookie[13] = params.Channels
	entryPayload := append(make([]byte, 28), mp4Box("alac", cookie)...)
	entry := mp4Box("alac", entryPayload)

	stsd := mp4Box("stsd", append([]byte{0, 0, 0, 0, 0, 0, 0, 1}, entry...))
	stszBody := make([]byte, 12+4*len(packets))
	binary.BigEndian.PutUint32(stszBody[8:12], uint32(len(packets)))
	for i, p := range packets {
		binary.BigEndian.PutUint32(stszBody[12+i*4:16+i*4], uint32(len(p)))
	}
	stsz := mp4Box("stsz", stszBody)
	stscBody := make([]byte, 20)
	binary.BigEndian.PutUint32(stscBody[4:8], 1)
	binary.BigEndian.PutUint32(stscBody[8:12], 1)
	binary.BigEndian.PutUint32(stscBody[12:16], uint32(len(packets)))
	binary.BigEndian.PutUint32(stscBody[16:20], 1)
	stsc := mp4Box("stsc", stscBody)
	stcoBody := make([]byte, 12)
	binary.BigEndian.PutUint32(stcoBody[4:8], 1)
	binary.BigEndian.PutUint32(stcoBody[8:12], chunkOffset)
	stco := mp4Box("stco", stcoBody)
	stbl := mp4Box("stbl", bytes.Join([][]byte{stsd, stsz, stsc, stco}, nil))
	minf := mp4Box("minf", stbl)
	hdlr := mp4Box("hdlr", append([]byte{0, 0, 0, 0, 0, 0, 0, 0}, append([]byte("soun"), make([]byte, 12)...)...))
	mdia := mp4Box("mdia", bytes.Join([][]byte{hdlr, minf}, nil))
	tkhd := mp4Box("tkhd", make([]byte, 20))
	trak := mp4Box("trak", bytes.Join([][]byte{tkhd, mdia}, nil))
	moov := mp4Box("moov", trak)
	return bytes.Join([][]byte{ftyp, mdat, moov}, nil)
}

func mdatPayload(t *testing.T, data []byte) []byte {
	t.Helper()
	for pos := 0; pos <= len(data)-8; {
		size := int(binary.BigEndian.Uint32(data[pos : pos+4]))
		if size < 8 || pos+size > len(data) {
			t.Fatalf("invalid MP4 box at offset %d", pos)
		}
		if string(data[pos+4:pos+8]) == "mdat" {
			return data[pos+8 : pos+size]
		}
		pos += size
	}
	t.Fatal("mdat box not found")
	return nil
}

func minimalUncompressedALACPacket(withEndTag bool) []byte {
	b := &testBitWriter{}
	b.write(0, 3)    // mono element
	b.write(0, 4)    // instance
	b.write(0, 12)   // unused
	b.write(0, 1)    // hasSize=0 -> use MaxSamplesPerFrame
	b.write(0, 2)    // extraBits=0
	b.write(1, 1)    // notCompressed=1
	b.write(0xa5, 8) // one 8-bit sample
	if withEndTag {
		b.write(7, 3)
	} else {
		b.write(0, 3)
	}
	b.write(0x2a, 6) // dirty padding bits
	return append([]byte(nil), b.buf...)
}

func minimalAudioMP4(sampleEntryType string, packet []byte) []byte {
	ftyp := mp4Box("ftyp", append([]byte("M4A \x00\x00\x00\x00M4A "), []byte("mp42")...))
	packetOffset := uint32(len(ftyp) + 8)
	mdat := mp4Box("mdat", packet)
	moov := minimalMoov(sampleEntryType, len(packet), packetOffset)
	return append(append(ftyp, mdat...), moov...)
}

func minimalMoov(sampleEntryType string, sampleSize int, packetOffset uint32) []byte {
	full := []byte{0, 0, 0, 0}
	u32 := func(v uint32) []byte {
		var out [4]byte
		binary.BigEndian.PutUint32(out[:], v)
		return out[:]
	}
	entryPayload := make([]byte, 28)
	if sampleEntryType == "alac" {
		cookie := make([]byte, 28)
		binary.BigEndian.PutUint32(cookie[4:8], 1)
		cookie[9] = 8
		cookie[10] = 40
		cookie[11] = 10
		cookie[12] = 14
		cookie[13] = 1
		entryPayload = append(entryPayload, mp4Box("alac", cookie)...)
	}
	stsd := mp4Box("stsd", append(full, append(u32(1), mp4Box(sampleEntryType, entryPayload)...)...))
	stsz := mp4Box("stsz", append(full, append(append(u32(0), u32(1)...), u32(uint32(sampleSize))...)...))
	stsc := mp4Box("stsc", append(full, append(u32(1), append(append(u32(1), u32(1)...), u32(1)...)...)...))
	stco := mp4Box("stco", append(full, append(u32(1), u32(packetOffset)...)...))
	stbl := mp4Box("stbl", append(append(append(stsd, stsz...), stsc...), stco...))
	minf := mp4Box("minf", stbl)
	hdlr := mp4Box("hdlr", append(append(full, u32(0)...), append([]byte("soun"), make([]byte, 12)...)...))
	mdia := mp4Box("mdia", append(hdlr, minf...))
	tkhdBody := append(full, make([]byte, 8)...)
	tkhdBody = append(tkhdBody, u32(1)...)
	tkhdBody = append(tkhdBody, u32(0)...)
	trak := mp4Box("trak", append(mp4Box("tkhd", tkhdBody), mdia...))
	return mp4Box("moov", trak)
}

func mp4Box(typ string, payload []byte) []byte {
	out := make([]byte, 8+len(payload))
	binary.BigEndian.PutUint32(out[0:4], uint32(len(out)))
	copy(out[4:8], typ)
	copy(out[8:], payload)
	return out
}

type testBitWriter struct {
	buf []byte
	pos int
}

func (w *testBitWriter) write(v uint32, n int) {
	for i := n - 1; i >= 0; i-- {
		if w.pos%8 == 0 {
			w.buf = append(w.buf, 0)
		}
		if (v>>uint(i))&1 == 1 {
			w.buf[w.pos/8] |= 1 << uint(7-(w.pos&7))
		}
		w.pos++
	}
}

func showBits(buf []byte, bitOffset, n int) uint32 {
	var out uint32
	for i := 0; i < n; i++ {
		bp := bitOffset + i
		out = (out << 1) | uint32((buf[bp/8]>>uint(7-(bp&7)))&1)
	}
	return out
}
