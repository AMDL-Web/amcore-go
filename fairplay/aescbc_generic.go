//go:build (!amd64 && !arm64) || purego

package fairplay

import "crypto/cipher"

func cbcDecryptAES128(k *aesCBCKey, data []byte) {
	cipher.NewCBCDecrypter(k.stdBlock(), k.iv[:]).CryptBlocks(data, data)
}
