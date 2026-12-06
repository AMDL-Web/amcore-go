package fairplay

import (
	"bytes"
	"crypto/aes"
	"crypto/cipher"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"errors"
	"math/rand"
	"testing"
)

func TestAES128ScheduleAndInvert(t *testing.T) {
	rng := rand.New(rand.NewSource(42))
	for iter := range 200 {
		var key [16]byte
		rng.Read(key[:])
		decRK := expandAES128DecryptKeys(key)
		// decRK[0] is K_10; inverting key schedule must recover K_0 == key.
		gotKey := invertAES128KeySchedule(decRK[0])
		if gotKey != key {
			t.Fatalf("iter %d: invertAES128KeySchedule(%x) = %x, want %x", iter, decRK[0], gotKey, key)
		}
		if decRK[10] != key {
			t.Fatalf("iter %d: decRK[10] = %x, want %x", iter, decRK[10], key)
		}
	}
}

func TestAESCBCMatchesStdlibAllSizesAndAlignments(t *testing.T) {
	rng := rand.New(rand.NewSource(1337))
	var key, iv [16]byte
	rng.Read(key[:])
	rng.Read(iv[:])

	k, err := newAESCBCKey(key, iv)
	if err != nil {
		t.Fatal(err)
	}
	stdBlk, err := aes.NewCipher(key[:])
	if err != nil {
		t.Fatal(err)
	}

	sizes := make([]int, 0, 120)
	for b := 0; b <= 72; b++ {
		sizes = append(sizes, b*16)
	}
	sizes = append(sizes, 0, 1, 7, 15, 17, 31, 33, 65, 127, 129, 255, 257, 511, 513, 1024*16+13, 4096)

	for _, sz := range sizes {
		raw := make([]byte, sz+32)
		rng.Read(raw)
		for align := range 16 {
			src := raw[align : align+sz]
			got := bytes.Clone(src)
			k.decryptSample(got)

			want := bytes.Clone(src)
			aligned := sz &^ 15
			if aligned > 0 {
				cipher.NewCBCDecrypter(stdBlk, iv[:]).CryptBlocks(want[:aligned], want[:aligned])
			}
			if !bytes.Equal(got, want) {
				t.Fatalf("sz=%d align=%d: mismatch", sz, align)
			}
		}
	}
}

func TestGoldenExtractsVerifiedAESCBCAndCompactRoundTrip(t *testing.T) {
	g := loadGolden(t)
	tmpl := mustParse(t, g.template)
	if !tmpl.FastPath() {
		t.Fatal("expected golden template to activate verified AES-128-CBC fast path")
	}

	compact, ok := tmpl.CompactJSON()
	if !ok {
		t.Fatal("CompactJSON returned false on fast-path template")
	}
	if len(compact) > 128 {
		t.Fatalf("CompactJSON unexpectedly large: %d bytes", len(compact))
	}
	tmpl2 := mustParse(t, compact)
	if !tmpl2.FastPath() {
		t.Fatal("re-parsed CompactJSON template did not use fast path")
	}

	buf := bytes.Clone(g.ct)
	tmpl2.DecryptSample(buf)
	checkPlain(t, buf, g.pt)

	// Verify additive aesKey + aesIv fields work on legacy-shaped payloads too.
	var keyObj struct {
		Key string `json:"key"`
		IV  string `json:"iv"`
	}
	if err := json.Unmarshal(compact, &keyObj); err != nil {
		t.Fatal(err)
	}
	additive, _ := json.Marshal(map[string]string{
		"adamId": "1720704575",
		"keyUri": "skd://example",
		"aesKey": keyObj.Key,
		"aesIv":  keyObj.IV,
	})
	tmpl3 := mustParse(t, additive)
	buf3 := bytes.Clone(g.ct)
	tmpl3.DecryptSample(buf3)
	checkPlain(t, buf3, g.pt)

	// Verify malformed compact and additive templates fail cleanly.
	for _, bad := range []string{
		`{"arch":"aes128cbc"}`,
		`{"arch":"aes128cbc","key":"AAAA","iv":"AAAAAAAAAAAAAAAAAAAAAA"}`,
		`{"arch":"aes128cbc","key":"AAAAAAAAAAAAAAAAAAAAAA","iv":"AAAA"}`,
		`{"arch":"aes128cbc","key":"***","iv":"AAAAAAAAAAAAAAAAAAAAAA"}`,
		`{"aesKey":"***","aesIv":"AAAAAAAAAAAAAAAAAAAAAA"}`,
		`{"aesKey":"AAAA","aesIv":"AAAAAAAAAAAAAAAAAAAAAA"}`,
	} {
		if _, err := ParseTemplate([]byte(bad)); err == nil {
			t.Errorf("ParseTemplate(%s) succeeded, want error", bad)
		}
	}

	// Zero-value and nil Templates must report FastPath=false, CompactJSON=false,
	// and handle DecryptSample safely without panicking.
	var zero Template
	if zero.FastPath() {
		t.Fatal("zero-value Template reported FastPath=true")
	}
	if _, ok := zero.CompactJSON(); ok {
		t.Fatal("zero-value Template returned CompactJSON")
	}
	scratch := bytes.Clone(g.ct[:32])
	zero.DecryptSample(scratch)
	(*Template)(nil).DecryptSample(scratch)
}

func mutateGoldenCtx(t *testing.T, mutate func(ctx []byte)) []byte {
	t.Helper()
	g := loadGolden(t)
	var m map[string]any
	if err := json.Unmarshal(g.template, &m); err != nil {
		t.Fatal(err)
	}
	ctxBytes, err := decodeBase64(m["ctx"].(string))
	if err != nil {
		t.Fatal(err)
	}
	mutate(ctxBytes)
	m["ctx"] = base64.RawStdEncoding.EncodeToString(ctxBytes)
	mutated, err := json.Marshal(m)
	if err != nil {
		t.Fatal(err)
	}
	return mutated
}

func TestParseTemplateFailsClosedOnX86ExtractFailure(t *testing.T) {
	t.Run("non-linear input table", func(t *testing.T) {
		mutated := mutateGoldenCtx(t, func(ctx []byte) {
			ctx[0x4180+1] ^= 0x01 // break GF(2) linearity
		})
		tmpl, err := ParseTemplate(mutated)
		if !errors.Is(err, ErrAESExtractFailed) {
			t.Fatalf("ParseTemplate err = %v, want errors.Is(_, ErrAESExtractFailed)", err)
		}
		if tmpl != nil {
			t.Fatal("ParseTemplate returned non-nil Template on extraction failure")
		}
	})

	t.Run("corrupted Td0 table", func(t *testing.T) {
		mutated := mutateGoldenCtx(t, func(ctx []byte) {
			// Corrupt all 4 byte lanes of Td0 word 0 so no lane matches 0x0e*InvSBox.
			for i := range 4 {
				ctx[19136+i] ^= 0x01
			}
		})
		tmpl, err := ParseTemplate(mutated)
		if !errors.Is(err, ErrAESExtractFailed) {
			t.Fatalf("ParseTemplate err = %v, want errors.Is(_, ErrAESExtractFailed)", err)
		}
		if tmpl != nil {
			t.Fatal("ParseTemplate returned non-nil Template on Td extraction failure")
		}
	})
}

func TestParseTemplateFailsClosedOnX86VerifyFailure(t *testing.T) {
	// Mutate a Round-3 Td table byte (0x46a0) that is not read by buildLinearMaps,
	// findTdCin, or Round-1 key extraction, so AES extraction succeeds and the
	// 3-block white-box self-verification detects the mismatch and fails closed.
	mutated := mutateGoldenCtx(t, func(ctx []byte) {
		for i := 0; i < 1024; i++ {
			ctx[0x46a0+i] ^= 0xff
		}
	})
	tmpl, err := ParseTemplate(mutated)
	if !errors.Is(err, ErrAESVerifyFailed) {
		t.Fatalf("ParseTemplate err = %v, want errors.Is(_, ErrAESVerifyFailed)", err)
	}
	if tmpl != nil {
		t.Fatal("ParseTemplate returned non-nil Template on self-verification failure")
	}
}

func TestParseTemplateFailsClosedOnArm64ExtractFailure(t *testing.T) {
	const spBase uint64 = 0x10000
	makeArm64JSON := func(frame []byte) []byte {
		t.Helper()
		ctx := make([]byte, arm64CtxSize)
		regs := make([]string, 31)
		for i := range regs {
			regs[i] = "0x0"
		}
		raw, err := json.Marshal(map[string]any{
			"arch":    "arm64",
			"ctx":     base64.RawStdEncoding.EncodeToString(ctx),
			"frame":   base64.RawStdEncoding.EncodeToString(frame),
			"x":       regs,
			"spBase":  "0x10000",
			"ctxBase": "0x20000",
			"blkBase": "0x30000",
		})
		if err != nil {
			t.Fatal(err)
		}
		return raw
	}

	t.Run("invalid input table pointer", func(t *testing.T) {
		frame := make([]byte, arm64FrameSize)
		tmpl, err := ParseTemplate(makeArm64JSON(frame))
		if !errors.Is(err, ErrAESExtractFailed) {
			t.Fatalf("ParseTemplate err = %v, want errors.Is(_, ErrAESExtractFailed)", err)
		}
		if tmpl != nil {
			t.Fatal("ParseTemplate returned non-nil Template on arm64 pointer failure")
		}
	})

	t.Run("non-linear input/output tables", func(t *testing.T) {
		frame := make([]byte, arm64FrameSize)
		binary.LittleEndian.PutUint64(frame[0x2418:], spBase+0x3000)
		binary.LittleEndian.PutUint64(frame[0x2410:], spBase+0x3100)
		// All zeros in tIn/tOut -> non-bijective.
		tmpl, err := ParseTemplate(makeArm64JSON(frame))
		if !errors.Is(err, ErrAESExtractFailed) {
			t.Fatalf("ParseTemplate err = %v, want errors.Is(_, ErrAESExtractFailed)", err)
		}
		if tmpl != nil {
			t.Fatal("ParseTemplate returned non-nil Template on arm64 non-linear table")
		}
	})

	t.Run("missing Td mask", func(t *testing.T) {
		frame := make([]byte, arm64FrameSize)
		binary.LittleEndian.PutUint64(frame[0x2418:], spBase+0x3000)
		binary.LittleEndian.PutUint64(frame[0x2410:], spBase+0x3100)
		for i := range 256 {
			frame[0x3000+i] = byte(i)
			frame[0x3100+i] = byte(i)
		}
		for i, slot := range []uint32{0x26f0, 0x2730, 0x26f8, 0x2710} {
			binary.LittleEndian.PutUint64(frame[slot:], spBase+0x4000+uint64(i)*1024)
		}
		tmpl, err := ParseTemplate(makeArm64JSON(frame))
		if !errors.Is(err, ErrAESExtractFailed) {
			t.Fatalf("ParseTemplate err = %v, want errors.Is(_, ErrAESExtractFailed)", err)
		}
		if tmpl != nil {
			t.Fatal("ParseTemplate returned non-nil Template on arm64 missing Td mask")
		}
	})
}

func BenchmarkParseTemplate(b *testing.B) {
	g := loadGolden(b)
	tmpl := mustParse(b, g.template)
	compact, _ := tmpl.CompactJSON()

	b.Run("LegacyX86", func(b *testing.B) {
		b.ReportAllocs()
		for b.Loop() {
			if _, err := ParseTemplate(g.template); err != nil {
				b.Fatal(err)
			}
		}
	})
	b.Run("CompactAES128CBC", func(b *testing.B) {
		b.ReportAllocs()
		for b.Loop() {
			if _, err := ParseTemplate(compact); err != nil {
				b.Fatal(err)
			}
		}
	})
}
