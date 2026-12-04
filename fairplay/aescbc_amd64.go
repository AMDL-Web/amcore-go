//go:build amd64 && !purego

package fairplay

import "crypto/cipher"

var (
	hasAESNI   bool
	hasVAES256 bool
	hasVAES512 bool
)

func init() {
	maxLeaf, _, _, _ := cpuid(0, 0)
	if maxLeaf < 1 {
		return
	}
	_, _, ecx1, _ := cpuid(1, 0)
	aesni := ecx1&(1<<25) != 0
	osxsave := ecx1&(1<<27) != 0
	avx := ecx1&(1<<28) != 0
	hasAESNI = aesni
	if !aesni || !osxsave || !avx || maxLeaf < 7 {
		return
	}
	xcr0, _ := xgetbv(0)
	osAVX := xcr0&0x6 == 0x6
	osAVX512 := xcr0&0xe6 == 0xe6
	if !osAVX {
		return
	}
	_, ebx7, ecx7, _ := cpuid(7, 0)
	avx2 := ebx7&(1<<5) != 0
	avx512f := ebx7&(1<<16) != 0
	avx512vl := ebx7&(1<<31) != 0
	vaes := ecx7&(1<<9) != 0
	hasVAES256 = avx2 && vaes
	hasVAES512 = hasVAES256 && osAVX512 && avx512f && avx512vl
}

//go:noescape
func cpuid(eaxArg, ecxArg uint32) (eax, ebx, ecx, edx uint32)

//go:noescape
func xgetbv(ecxArg uint32) (eax, edx uint32)

//go:noescape
func cbcDecryptAESNIAsm(decRK *[11][16]byte, iv *[16]byte, data *byte, blocks int)

//go:noescape
func cbcDecryptVAES256Asm(decRK *[11][16]byte, iv *[16]byte, data *byte, blocks int)

//go:noescape
func cbcDecryptVAES512Asm(decRK *[11][16]byte, iv *[16]byte, data *byte, blocks int)

func cbcDecryptAES128(k *aesCBCKey, data []byte) {
	blocks := len(data) >> 4
	if blocks == 0 {
		return
	}
	if hasVAES512 && blocks >= 32 {
		cbcDecryptVAES512Asm(&k.decRK, &k.iv, &data[0], blocks)
		return
	}
	if hasVAES256 && blocks >= 8 {
		cbcDecryptVAES256Asm(&k.decRK, &k.iv, &data[0], blocks)
		return
	}
	if hasAESNI {
		cbcDecryptAESNIAsm(&k.decRK, &k.iv, &data[0], blocks)
		return
	}
	cipher.NewCBCDecrypter(k.stdBlock(), k.iv[:]).CryptBlocks(data, data)
}
