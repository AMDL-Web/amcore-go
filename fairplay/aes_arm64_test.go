//go:build arm64 && !purego

package fairplay

import (
	"bytes"
	"crypto/aes"
	"crypto/cipher"
	"math/rand"
	"testing"
)

func TestARM64CryptoKernelAllSizesAndAlignments(t *testing.T) {
	if !hasARM64AES {
		t.Skip("CPU does not advertise ARMv8 AES crypto extensions")
	}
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

	for blocks := 1; blocks <= 100; blocks++ {
		sz := blocks * 16
		raw := make([]byte, sz+16)
		rng.Read(raw)
		for _, align := range []int{0, 1, 7, 15} {
			src := raw[align : align+sz]
			got := bytes.Clone(src)
			cbcDecryptARM64Asm(&k.decRK, &k.iv, &got[0], blocks)

			want := bytes.Clone(src)
			cipher.NewCBCDecrypter(stdBlk, iv[:]).CryptBlocks(want, want)
			if !bytes.Equal(got, want) {
				t.Fatalf("ARM64 AESD mismatch at blocks=%d align=%d", blocks, align)
			}
		}
	}
}
