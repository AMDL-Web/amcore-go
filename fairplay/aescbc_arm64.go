//go:build arm64 && !purego

package fairplay

import (
	"crypto/cipher"
	"encoding/binary"
	"os"
	"runtime"
)

var hasARM64AES bool

func init() {
	switch runtime.GOOS {
	case "darwin":
		// All Apple Silicon arm64 CPUs implement ARMv8 AES crypto extensions.
		hasARM64AES = true
	case "linux":
		hasARM64AES = detectLinuxARM64AES()
	}
}

func detectLinuxARM64AES() bool {
	// Parse AT_HWCAP (tag 16) from /proc/self/auxv without external deps.
	// Bit 3 (1 << 3) is HWCAP_AES on linux/arm64.
	const (
		atNull  = 0
		atHWCap = 16
		hwcapAE = 1 << 3
	)
	raw, err := os.ReadFile("/proc/self/auxv")
	if err != nil {
		return false
	}
	for i := 0; i+16 <= len(raw); i += 16 {
		tag := binary.LittleEndian.Uint64(raw[i : i+8])
		val := binary.LittleEndian.Uint64(raw[i+8 : i+16])
		if tag == atNull {
			break
		}
		if tag == atHWCap {
			return val&hwcapAE != 0
		}
	}
	return false
}

//go:noescape
func cbcDecryptARM64Asm(decRK *[11][16]byte, iv *[16]byte, data *byte, blocks int)

func cbcDecryptAES128(k *aesCBCKey, data []byte) {
	blocks := len(data) >> 4
	if blocks == 0 {
		return
	}
	if hasARM64AES {
		cbcDecryptARM64Asm(&k.decRK, &k.iv, &data[0], blocks)
		return
	}
	cipher.NewCBCDecrypter(k.stdBlock(), k.iv[:]).CryptBlocks(data, data)
}
