//go:build amd64 && !purego

package fairplay

import (
	"bytes"
	"crypto/aes"
	"crypto/cipher"
	"encoding/json"
	"math/rand"
	"testing"
)

func TestAMD64AllKernelsIndividually(t *testing.T) {
	rng := rand.New(rand.NewSource(2026))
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

	type kernel struct {
		name string
		ok   bool
		fn   func(*[11][16]byte, *[16]byte, *byte, int)
	}
	kernels := []kernel{
		{"AESNI", hasAESNI, cbcDecryptAESNIAsm},
		{"VAES256", hasVAES256, cbcDecryptVAES256Asm},
		{"VAES512", hasVAES512, cbcDecryptVAES512Asm},
	}

	for _, kn := range kernels {
		t.Run(kn.name, func(t *testing.T) {
			if !kn.ok {
				t.Skipf("CPU does not support %s", kn.name)
			}
			for blocks := 1; blocks <= 100; blocks++ {
				sz := blocks * 16
				raw := make([]byte, sz+16)
				rng.Read(raw)
				for _, align := range []int{0, 1, 7, 15} {
					src := raw[align : align+sz]
					got := bytes.Clone(src)
					kn.fn(&k.decRK, &k.iv, &got[0], blocks)

					want := bytes.Clone(src)
					cipher.NewCBCDecrypter(stdBlk, iv[:]).CryptBlocks(want, want)
					if !bytes.Equal(got, want) {
						t.Fatalf("%s mismatch at blocks=%d align=%d", kn.name, blocks, align)
					}
				}
			}
		})
	}
}

func BenchmarkAMD64Kernels64KiB(b *testing.B) {
	g := loadGolden(b)
	tmpl := mustParse(b, g.template)
	if tmpl.aes == nil {
		b.Fatal("expected AES fast path")
	}
	k := tmpl.aes
	src := benchCiphertext(g.ct, 64<<10)
	blocks := len(src) >> 4

	run := func(name string, ok bool, fn func(*[11][16]byte, *[16]byte, *byte, int)) {
		b.Run(name, func(b *testing.B) {
			if !ok {
				b.Skipf("CPU does not support %s", name)
			}
			buf := make([]byte, len(src))
			b.SetBytes(int64(len(src)))
			b.ReportAllocs()
			for b.Loop() {
				copy(buf, src)
				fn(&k.decRK, &k.iv, &buf[0], blocks)
			}
		})
	}
	run("AESNI", hasAESNI, cbcDecryptAESNIAsm)
	run("VAES256", hasVAES256, cbcDecryptVAES256Asm)
	run("VAES512", hasVAES512, cbcDecryptVAES512Asm)
	b.Run("WhiteBoxX86", func(b *testing.B) {
		var sc x86ParseScratch
		// Benchmark raw white-box for apples-to-apples comparison on this host.
		rawCtx, _ := decodeBase64(mustExtractField(b, g.template, "ctx"))
		rawSt, _ := decodeBase64(mustExtractField(b, g.template, "state"))
		copy(sc.tmpl.ctx.b[:], rawCtx)
		for i := range sc.tmpl.ctx.w {
			sc.tmpl.ctx.w[i] = uint32(sc.tmpl.ctx.b[4*i]) | uint32(sc.tmpl.ctx.b[4*i+1])<<8 |
				uint32(sc.tmpl.ctx.b[4*i+2])<<16 | uint32(sc.tmpl.ctx.b[4*i+3])<<24
		}
		for _, off := range stSlots {
			if int(off) < stSize {
				pos := stateSize - int(off)
				sc.tmpl.stInit[off] = uint32(rawSt[pos]) | uint32(rawSt[pos+1])<<8 |
					uint32(rawSt[pos+2])<<16 | uint32(rawSt[pos+3])<<24
			}
		}
		buf := make([]byte, len(src))
		b.SetBytes(int64(len(src)))
		for b.Loop() {
			copy(buf, src)
			decryptSampleX86(&sc.tmpl.ctx, &sc.tmpl.stInit, sc.tmpl.r1, buf)
		}
	})
}

func mustExtractField(tb testing.TB, raw []byte, key string) string {
	tb.Helper()
	var m map[string]string
	for k, v := range mustJSONMap(tb, raw) {
		if s, ok := v.(string); ok {
			if m == nil {
				m = map[string]string{}
			}
			m[k] = s
		}
	}
	return m[key]
}

func mustJSONMap(tb testing.TB, raw []byte) map[string]any {
	tb.Helper()
	var out map[string]any
	if err := json.Unmarshal(raw, &out); err != nil {
		tb.Fatal(err)
	}
	return out
}
