package fairplay

import (
	"crypto/aes"
	"crypto/cipher"
	"encoding/base64"
	"encoding/binary"
	"errors"
	"fmt"
	"sync"
)

// aesCBCKey holds an extracted and cryptographically verified AES-128-CBC key
// and initial vector equivalent to a FairPlay white-box template. Immutable and
// safe for concurrent use.
type aesCBCKey struct {
	decRK     [11][16]byte
	key       [16]byte
	iv        [16]byte
	blockOnce sync.Once
	block     cipher.Block // lazily initialized only when assembly is unavailable
}

func newAESCBCKey(key, iv [16]byte) (*aesCBCKey, error) {
	return &aesCBCKey{
		decRK: expandAES128DecryptKeys(key),
		key:   key,
		iv:    iv,
	}, nil
}

func (k *aesCBCKey) stdBlock() cipher.Block {
	k.blockOnce.Do(func() {
		// key is always 16 bytes, so aes.NewCipher never fails.
		k.block, _ = aes.NewCipher(k.key[:])
	})
	return k.block
}

func (k *aesCBCKey) decryptSample(sample []byte) {
	n := len(sample) / 16
	if n == 0 {
		return
	}
	cbcDecryptAES128(k, sample[:n*16])
}

// compactJSON encodes k in the compact "aes128cbc" template JSON format
// accepted directly by [ParseTemplate].
func (k *aesCBCKey) compactJSON() []byte {
	var keyB64 [22]byte
	var ivB64 [22]byte
	base64.RawStdEncoding.Encode(keyB64[:], k.key[:])
	base64.RawStdEncoding.Encode(ivB64[:], k.iv[:])
	out := make([]byte, 0, 96)
	out = append(out, `{"arch":"aes128cbc","key":"`...)
	out = append(out, keyB64[:]...)
	out = append(out, `","iv":"`...)
	out = append(out, ivB64[:]...)
	out = append(out, `"}`...)
	return out
}

func parseCompactAESCBC(keyB64, ivB64 string) (*aesCBCKey, error) {
	keyBytes, err := decodeBase64(keyB64)
	if err != nil {
		return nil, fmt.Errorf("decode key template aes key: %w", err)
	}
	if len(keyBytes) != 16 {
		return nil, fmt.Errorf("key template aes key is %d bytes, want 16", len(keyBytes))
	}
	ivBytes, err := decodeBase64(ivB64)
	if err != nil {
		return nil, fmt.Errorf("decode key template aes iv: %w", err)
	}
	if len(ivBytes) != 16 {
		return nil, fmt.Errorf("key template aes iv is %d bytes, want 16", len(ivBytes))
	}
	var key, iv [16]byte
	copy(key[:], keyBytes)
	copy(iv[:], ivBytes)
	return newAESCBCKey(key, iv)
}

// verifyInput is a deterministic 3-block (48-byte) non-trivial ciphertext used
// to cryptographically self-verify that an extracted (key, iv) pair reproduces
// the white-box output bit-for-bit across block 0 (IV) and blocks 1–2 (CBC
// chaining, 384 bits total).
var verifyInput = [48]byte{
	0x00, 0x00, 0x00, 0x00, 0x00, 0x00, 0x00, 0x00,
	0x00, 0x00, 0x00, 0x00, 0x00, 0x00, 0x00, 0x00,
	0x10, 0x11, 0x12, 0x13, 0x14, 0x15, 0x16, 0x17,
	0x18, 0x19, 0x1a, 0x1b, 0x1c, 0x1d, 0x1e, 0x1f,
	0x20, 0x31, 0x42, 0x53, 0x64, 0x75, 0x86, 0x97,
	0xa8, 0xb9, 0xca, 0xdb, 0xec, 0xfd, 0x0e, 0x1f,
}

// isGF2Linear checks in O(256) whether tbl is a GF(2)-linear byte map with
// tbl[0] == 0.
func isGF2Linear(tbl *[256]byte) bool {
	if tbl[0] != 0 {
		return false
	}
	for i := 1; i < 256; i++ {
		lb := i & -i
		if tbl[i] != tbl[i^lb]^tbl[lb] {
			return false
		}
	}
	return true
}

// buildLinearMaps derives L (input GF(2)-linear bijection) and Linv (its exact
// inverse) from tIn[256] and tOut[256] tables, validating bijectivity and
// GF(2) linearity.
func buildLinearMaps(tIn, tOut []byte) (L, Linv [256]byte, ok bool) {
	if len(tIn) < 256 || len(tOut) < 256 {
		return L, Linv, false
	}
	cIn := tIn[0]
	cOut := tOut[0]
	for i := range 256 {
		L[i] = tIn[i] ^ cIn
		Linv[i] = tOut[i] ^ cOut
	}
	if !isGF2Linear(&L) {
		return L, Linv, false
	}
	for i := range 256 {
		if Linv[L[i]] != byte(i) {
			return L, Linv, false
		}
	}
	return L, Linv, true
}

// findTdCin discovers the byte input mask cin for a 256-word AES Td table
// whose bytes are L(gmul(mult, InvSBox(L^{-1}(idx ^ cin)))) ^ const.
// It checks the common 0xE5 mask first in O(256), falling back to a full scan.
func findTdCin(words []uint32, L, Linv *[256]byte) (byte, bool) {
	if len(words) < 256 {
		return 0, false
	}
	// Precompute InvSBox(x) * 0x0e for all x.
	var target [256]byte
	for x := range 256 {
		target[x] = gfMul(aesInvSbox[x], 0x0e)
	}
	check := func(cin byte) bool {
		for shift := uint(0); shift < 32; shift += 8 {
			c0 := Linv[byte(words[L[0]^cin]>>shift)] ^ target[0]
			match := true
			for x := 1; x < 256; x++ {
				if Linv[byte(words[L[x]^cin]>>shift)]^target[x] != c0 {
					match = false
					break
				}
			}
			if match {
				return true
			}
		}
		return false
	}
	if check(0xe5) {
		return 0xe5, true
	}
	for c := range 256 {
		if c == 0xe5 {
			continue
		}
		if check(byte(c)) {
			return byte(c), true
		}
	}
	return 0, false
}

// x86IVSlots lists the 16 state offsets in Temari's x86 white-box that carry
// the CBC chaining state (initial IV on block 0, L(ct[bi-1]) on subsequent
// blocks) in plaintext byte order 0..15.
var x86IVSlots = [16]uint16{
	376, 400, 280, 992,
	352, 392, 224, 288,
	256, 208, 248, 264,
	240, 232, 1040, 192,
}

// extractX86AESKey algebraically extracts and cryptographically self-verifies
// the exact AES-128-CBC (key, iv) equivalent of an x86 Temari template.
func extractX86AESKey(ctx *ctxTable, stInit *state, r1 r1Entry) (*aesCBCKey, error) {
	L, Linv, ok := buildLinearMaps(ctx.b[0x4180:0x4280], ctx.b[0x5300:0x5400])
	if !ok {
		return nil, fmt.Errorf("%w: x86 input/output tables are not a GF(2)-linear bijection", ErrAESExtractFailed)
	}
	cin, ok := findTdCin(ctx.w[19136>>2:19136>>2+256], &L, &Linv)
	if !ok {
		return nil, fmt.Errorf("%w: x86 Td input mask not found", ErrAESExtractFailed)
	}

	// Evaluate round1_mid + round1_tail on an all-zero 16-byte ciphertext block
	// so every bit-level detail of rax/rcx/stInit matches the white-box exactly.
	var zeroCT [16]byte
	st := *stInit
	regs := round1Regs{
		rdi: 0x1EB2C6B4,
		rsi: 0x8,
		rdx: r1.rdx,
		rcx: r1.rcx,
		r9:  r1.r9,
		rax: r1.rax,
		rbp: r1.rbp,
	}
	mid := round1_mid(ctx, &st, zeroCT[:], &regs)
	r2 := round1_tail(ctx, &st, mid.rax, mid.r13&0xFF, mid.r15&0xFF, mid.r8&0xFF, mid.r14&0xFF)

	// Extract the exact 16 byte indices passed to Round-1 Td lookups in
	// round1_tail and round2_sub6400 when ct == 0.
	idx := [16]byte{
		byte(r2.rax),                  // byte 0:  t4(19136, v6)
		byte((r2.rdx >> 16) ^ 191),    // byte 1:  t4(12272, (a3>>16)&255^191)
		byte(r2.rsi ^ 93),             // byte 2:  t4(18080, a2^93)
		byte((r2.r8 ^ r2.r10) ^ 77),   // byte 3:  t4(14672, (a5^v9)&255^77)
		byte((r2.r9 >> 24) ^ 38),      // byte 4:  t4(19136, a6>>24^38)
		byte((r2.r13 >> 16) ^ 197),    // byte 5:  t4(12272, (v11>>16)&255^197)
		byte(r2.r15 ^ 225),            // byte 6:  t4(18080, v13^225)
		0,                             // byte 7: filled below from rbx_10
		byte((st[536] >> 24) ^ 115),   // byte 8:  t4(19136, st[536]>>24^115)
		byte((st[80] >> 16) ^ 209),    // byte 9:  t4(12272, (st[80]>>16)&255^209)
		byte(st[600] ^ 37),            // byte 10: t4(18080, st[600]^37)
		byte((st[144] ^ st[72]) ^ 77), // byte 11: t4(14672, (st[144]^st[72])&255^77)
		byte((r2.r11 >> 24) ^ 50),     // byte 12: t4(19136, v10>>24^50)
		byte(r2.r12),                  // byte 13: t4(12272, r12_5)
		byte(st[616] ^ 68),            // byte 14: t4(18080, st[616]^68)
		byte((st[592] ^ r2.r14) ^ 77), // byte 15: t4(14672, (st[592]^v12)&255^77)
	}
	// Byte 7: in round1_tail, rbx_10 = r8_2 ^ rbx_8 ^ 77 where
	// r8_2 = ctxb(0x2ee0 + st[1288]&255) and rbx_8 = st[96]&255 (L(ct[7])).
	r8_2 := ctxb(ctx, 0x2ee0+uint(stInit[1288]&255))
	idx[7] = byte((r8_2 ^ st[96]) ^ 77)

	var k10 [16]byte
	for i := range 16 {
		k10[i] = Linv[idx[i]^cin]
	}
	key := invertAES128KeySchedule(k10)

	var iv [16]byte
	for i, slot := range x86IVSlots {
		iv[i] = Linv[byte(stInit[slot])]
	}

	aesKey, err := newAESCBCKey(key, iv)
	if err != nil {
		return nil, fmt.Errorf("%w: x86 init AES key: %v", ErrAESExtractFailed, err)
	}

	// Cryptographic 3-block (48-byte) self-verification against the white-box.
	want := verifyInput
	decryptSampleX86(ctx, stInit, r1, want[:])
	got := verifyInput
	aesKey.decryptSample(got[:])
	if got != want {
		return nil, fmt.Errorf("%w: x86 3-block plaintext mismatch against white-box", ErrAESVerifyFailed)
	}
	return aesKey, nil
}

// extractArm64AESKey extracts and cryptographically self-verifies the exact
// AES-128-CBC (key, iv) equivalent of an arm64 lifted white-box template.
func extractArm64AESKey(a *arm64Template) (*aesCBCKey, error) {
	frame := a.frame
	base := a.bases.sp
	ptrOff := func(slot uint32, need uint64) (uint64, bool) {
		if uint64(slot)+8 > uint64(len(frame)) {
			return 0, false
		}
		ptr := binary.LittleEndian.Uint64(frame[slot : slot+8])
		if ptr < base {
			return 0, false
		}
		off := ptr - base
		if off+need > uint64(len(frame)) {
			return 0, false
		}
		return off, true
	}

	tInOff, ok := ptrOff(0x2418, 256)
	if !ok {
		return nil, fmt.Errorf("%w: arm64 invalid input table pointer at slot 0x2418", ErrAESExtractFailed)
	}
	tOutOff, ok := ptrOff(0x2410, 256)
	if !ok {
		return nil, fmt.Errorf("%w: arm64 invalid output table pointer at slot 0x2410", ErrAESExtractFailed)
	}
	L, Linv, ok := buildLinearMaps(frame[tInOff:tInOff+256], frame[tOutOff:tOutOff+256])
	if !ok {
		return nil, fmt.Errorf("%w: arm64 input/output tables are not a GF(2)-linear bijection", ErrAESExtractFailed)
	}

	// Discover the input mask cin for each of the four Round-1 Td tables
	// (Td0=0x26f0, Td1=0x2730, Td2=0x26f8, Td3=0x2710).
	tdSlots := [4]uint32{0x26f0, 0x2730, 0x26f8, 0x2710}
	var cins [4]byte
	var tdWords [256]uint32
	for t, slot := range tdSlots {
		off, ok := ptrOff(slot, 1024)
		if !ok || off%4 != 0 {
			return nil, fmt.Errorf("%w: arm64 invalid Td%d table pointer at slot 0x%x", ErrAESExtractFailed, t, slot)
		}
		for i := range 256 {
			tdWords[i] = binary.LittleEndian.Uint32(frame[off+uint64(i)*4:])
		}
		cin, ok := findTdCin(tdWords[:], &L, &Linv)
		if !ok {
			return nil, fmt.Errorf("%w: arm64 Td%d input mask not found", ErrAESExtractFailed, t)
		}
		cins[t] = cin
	}

	// Run 3 blocks of verifyInput (block 0 is all zeros) through arm64Block,
	// capturing block 0's 16 Round-1 Td lookup indices simultaneously.
	want := verifyInput
	scratch := framePool.Get().(*scratchFrame)
	defer framePool.Put(scratch)
	copy(scratch.frame, a.frame)
	m := arm64Mem{
		frame:     scratch.frame,
		ctx:       a.ctx,
		blk:       want[:],
		spBase:    a.bases.sp,
		frameBase: a.bases.sp,
		ctxBase:   a.bases.ctx,
		blkBase:   a.bases.blk,
		x:         a.x,
		captureR1: true,
	}
	arm64Block(&m)
	r1Idx := m.r1Idx
	m.captureR1 = false
	arm64Block(&m)
	arm64Block(&m)

	var k10 [16]byte
	for i := range 16 {
		k10[i] = Linv[r1Idx[i]^cins[i&3]]
	}
	key := invertAES128KeySchedule(k10)

	// Recover IV from block 0: IV = AES_Dec(key, ct0) ^ pt0.
	blk, err := aes.NewCipher(key[:])
	if err != nil {
		return nil, fmt.Errorf("%w: arm64 init AES cipher: %v", ErrAESExtractFailed, err)
	}
	var dec0, iv [16]byte
	blk.Decrypt(dec0[:], verifyInput[:16])
	for i := range 16 {
		iv[i] = dec0[i] ^ want[i]
	}

	aesKey, err := newAESCBCKey(key, iv)
	if err != nil {
		return nil, fmt.Errorf("%w: arm64 init AES key: %v", ErrAESExtractFailed, err)
	}

	// Self-verify all 3 blocks (48 bytes; blocks 1–2 verify 256 independent bits
	// of key + CBC chaining without reusing IV derivation).
	got := verifyInput
	aesKey.decryptSample(got[:])
	if got != want {
		return nil, fmt.Errorf("%w: arm64 3-block plaintext mismatch against white-box", ErrAESVerifyFailed)
	}
	return aesKey, nil
}

// tryParseCanonicalCompactAESCBC parses the canonical zero-whitespace
// {"arch":"aes128cbc","key":"<b64>","iv":"<b64>"} format without encoding/json
// reflection overhead. Any non-canonical JSON returns (nil, false) and falls
// back to json.Unmarshal.
func tryParseCanonicalCompactAESCBC(body []byte) (*aesCBCKey, bool) {
	const prefix = `{"arch":"aes128cbc","key":"`
	const mid = `","iv":"`
	const suffix = `"}`
	if len(body) < len(prefix)+22+len(mid)+22+len(suffix) || len(body) > len(prefix)+24+len(mid)+24+len(suffix) {
		return nil, false
	}
	if string(body[:len(prefix)]) != prefix || string(body[len(body)-len(suffix):]) != suffix {
		return nil, false
	}
	rest := body[len(prefix) : len(body)-len(suffix)]
	// Locate `","iv":"` after the 22..24 byte key base64.
	sep := -1
	for i := 22; i <= 24 && i+len(mid) <= len(rest); i++ {
		if string(rest[i:i+len(mid)]) == mid {
			sep = i
			break
		}
	}
	if sep < 0 {
		return nil, false
	}
	keyB64 := rest[:sep]
	ivB64 := rest[sep+len(mid):]
	for len(keyB64) > 0 && keyB64[len(keyB64)-1] == '=' {
		keyB64 = keyB64[:len(keyB64)-1]
	}
	for len(ivB64) > 0 && ivB64[len(ivB64)-1] == '=' {
		ivB64 = ivB64[:len(ivB64)-1]
	}
	if len(keyB64) != 22 || len(ivB64) != 22 {
		return nil, false
	}
	var key, iv [16]byte
	if n, err := base64.RawStdEncoding.Decode(key[:], keyB64); err != nil || n != 16 {
		return nil, false
	}
	if n, err := base64.RawStdEncoding.Decode(iv[:], ivB64); err != nil || n != 16 {
		return nil, false
	}
	k, err := newAESCBCKey(key, iv)
	if err != nil {
		return nil, false
	}
	return k, true
}

var (
	// ErrAESExtractFailed reports that ParseTemplate could not extract an
	// equivalent AES-128-CBC key and IV from a FairPlay white-box template.
	ErrAESExtractFailed = errors.New("fairplay: AES-128-CBC key extraction failed")

	// ErrAESVerifyFailed reports that an extracted AES-128-CBC key and IV
	// failed 3-block self-verification against the white-box template.
	ErrAESVerifyFailed = errors.New("fairplay: AES-128-CBC self-verification failed")

	// errInvalidCompactKey is returned for malformed arch="aes128cbc" templates.
	errInvalidCompactKey = errors.New("aes128cbc template requires key and iv fields")
)
