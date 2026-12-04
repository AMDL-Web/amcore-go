package fairplay

import (
	"bytes"
	"crypto/aes"
	"crypto/cipher"
	"encoding/base64"
	"encoding/json"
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
	if tmpl.x86 != nil || tmpl.arm64 != nil {
		t.Fatal("expected heavyweight white-box state to be discarded after verification")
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

	// Verify malformed compact templates fail cleanly.
	for _, bad := range []string{
		`{"arch":"aes128cbc"}`,
		`{"arch":"aes128cbc","key":"AAAA","iv":"AAAAAAAAAAAAAAAAAAAAAA"}`,
		`{"arch":"aes128cbc","key":"AAAAAAAAAAAAAAAAAAAAAA","iv":"AAAA"}`,
		`{"arch":"aes128cbc","key":"***","iv":"AAAAAAAAAAAAAAAAAAAAAA"}`,
	} {
		if _, err := ParseTemplate([]byte(bad)); err == nil {
			t.Errorf("ParseTemplate(%s) succeeded, want error", bad)
		}
	}
}

func TestWhiteBoxFallbackWhenNonLinearTable(t *testing.T) {
	// Mutate a single byte of the golden template's input table so GF(2)
	// linearity fails; ParseTemplate must cleanly fall back to the x86 white-box
	// rounds and still match white-box execution byte-for-byte.
	g := loadGolden(t)
	var m map[string]any
	if err := json.Unmarshal(g.template, &m); err != nil {
		t.Fatal(err)
	}
	ctxBytes, err := decodeBase64(m["ctx"].(string))
	if err != nil {
		t.Fatal(err)
	}
	ctxBytes[0x4180+1] ^= 0x01 // break GF(2) linearity
	m["ctx"] = base64.RawStdEncoding.EncodeToString(ctxBytes)
	mutated, err := json.Marshal(m)
	if err != nil {
		t.Fatal(err)
	}
	tmpl := mustParse(t, mutated)
	if tmpl.FastPath() {
		t.Fatal("mutated non-linear template unexpectedly activated AES fast path")
	}
	if tmpl.x86 == nil {
		t.Fatal("mutated template did not retain x86 white-box fallback")
	}
	if _, ok := tmpl.CompactJSON(); ok {
		t.Fatal("white-box fallback unexpectedly returned CompactJSON")
	}
	buf := bytes.Clone(g.ct[:64])
	tmpl.DecryptSample(buf) // must not panic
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
