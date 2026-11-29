package widevine

import (
	"bytes"
	"crypto"
	"crypto/aes"
	"crypto/cipher"
	"crypto/hmac"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha1"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"testing"
)

func randomBytes(t *testing.T, n int) []byte {
	t.Helper()
	b := make([]byte, n)
	if _, err := rand.Read(b); err != nil {
		t.Fatal(err)
	}
	return b
}

func TestAESCBC(t *testing.T) {
	key, iv := randomBytes(t, 16), randomBytes(t, 16)
	for _, length := range []int{1, 15, 16, 17, 100} {
		plain := randomBytes(t, length)
		pad := aes.BlockSize - length%aes.BlockSize
		padded := append(bytes.Clone(plain), bytes.Repeat([]byte{byte(pad)}, pad)...)
		block, _ := aes.NewCipher(key)
		encrypted := make([]byte, len(padded))
		cipher.NewCBCEncrypter(block, iv).CryptBlocks(encrypted, padded)
		got, err := aesCBCDecrypt(key, iv, encrypted)
		if err != nil || !bytes.Equal(got, plain) {
			t.Fatalf("length %d: got %x, %v, want %x", length, got, err, plain)
		}
	}

	// Reject malformed PKCS#7 padding (trailing byte says 4, preceding byte differs).
	block, _ := aes.NewCipher(key)
	badPlain := bytes.Repeat([]byte{0x01}, 16)
	badPlain[15] = 4
	badEnc := make([]byte, 16)
	cipher.NewCBCEncrypter(block, iv).CryptBlocks(badEnc, badPlain)
	if _, err := aesCBCDecrypt(key, iv, badEnc); err == nil {
		t.Fatal("accepted invalid PKCS#7 padding")
	}
}

func TestAESCMAC(t *testing.T) {
	// RFC 4493 examples.
	key, _ := hex.DecodeString("2b7e151628aed2a6abf7158809cf4f3c")
	msg, _ := hex.DecodeString("6bc1bee22e409f96e93d7e117393172aae2d8a571e03ac9c9eb76fac45af8e5130c81c46a35ce411e5fbc1191a0a52eff69f2445df4f9b17ad2b417be66c3710")
	want := map[int]string{
		0:  "bb1d6929e95937287fa37d129b756746",
		16: "070a16b46b4d4144f79bdd9dd04a287c",
		40: "dfa66747de9ae63030ca32611497c827",
		64: "51f0bebf7e3b9d92fc49741779363cfe",
	}
	for length, mac := range want {
		got, err := aesCMAC(key, msg[:length])
		if err != nil || hex.EncodeToString(got) != mac {
			t.Fatalf("length %d: got %x, %v, want %s", length, got, err, mac)
		}
	}
}

func readFields(t *testing.T, b []byte) map[int][]any {
	t.Helper()
	out := map[int][]any{}
	at := 0
	varint := func() uint64 {
		var r uint64
		for s := uint(0); ; s += 7 {
			x := b[at]
			at++
			r |= uint64(x&0x7f) << s
			if x&0x80 == 0 {
				return r
			}
		}
	}
	for at < len(b) {
		tag := varint()
		if tag&7 == 0 {
			out[int(tag>>3)] = append(out[int(tag>>3)], varint())
		} else {
			n := int(varint())
			out[int(tag>>3)] = append(out[int(tag>>3)], b[at:at+n])
			at += n
		}
	}
	return out
}

func lengthField(f int, v []byte) []byte {
	out := []byte{byte(f<<3 | 2)}
	n := len(v)
	for {
		b := byte(n & 0x7f)
		n >>= 7
		if n != 0 {
			out = append(out, b|0x80)
			continue
		}
		out = append(out, b)
		break
	}
	return append(out, v...)
}

func small(f int, v byte) []byte { return []byte{byte(f << 3), v} }

func concat(parts ...[]byte) []byte { return bytes.Join(parts, nil) }

// makeSignedLicense synthesizes a spec-compliant Widevine SignedMessage
// (LICENSE) with RSA-OAEP session key, AES-CMAC encrypted keys, and HMAC-SHA256
// signature over the license body.
func makeSignedLicense(t *testing.T, pub *rsa.PublicKey, request []byte, entries []Key) []byte {
	t.Helper()
	sessionKey := randomBytes(t, 16)
	encKey, err := deriveEncKey(sessionKey, request)
	if err != nil {
		t.Fatal(err)
	}
	authKey, err := deriveAuthKey(sessionKey, request)
	if err != nil {
		t.Fatal(err)
	}

	block, err := aes.NewCipher(encKey)
	if err != nil {
		t.Fatal(err)
	}
	var bodyParts [][]byte
	for _, k := range entries {
		iv := k.IV
		if len(iv) == 0 {
			iv = randomBytes(t, 16)
		}
		pad := aes.BlockSize - len(k.Key)%aes.BlockSize
		padded := append(bytes.Clone(k.Key), bytes.Repeat([]byte{byte(pad)}, pad)...)
		enc := make([]byte, len(padded))
		cipher.NewCBCEncrypter(block, iv).CryptBlocks(enc, padded)
		kc := concat(
			lengthField(1, k.KID),
			lengthField(2, iv),
			lengthField(3, enc),
			small(4, byte(k.Type)),
		)
		bodyParts = append(bodyParts, lengthField(3, kc))
	}
	body := concat(bodyParts...)

	mac := hmac.New(sha256.New, authKey)
	mac.Write(body)
	sig := mac.Sum(nil)

	wrapped, err := rsa.EncryptOAEP(sha1.New(), rand.Reader, pub, sessionKey, nil)
	if err != nil {
		t.Fatal(err)
	}
	return concat(small(1, 2), lengthField(2, body), lengthField(3, sig), lengthField(4, wrapped))
}

func TestProtobufRoundTrip(t *testing.T) {
	msg := encode(field{1, 300}, field{2, []byte("abc")}, field{3, "xyz"}, field{2, []byte{}})
	got, err := decode(msg)
	if err != nil {
		t.Fatal(err)
	}
	if n, ok := got.numberOf(1); !ok || n != 300 {
		t.Fatalf("field 1: %d %v", n, ok)
	}
	if b, ok := got.bytesOf(3); !ok || string(b) != "xyz" {
		t.Fatalf("field 3: %q %v", b, ok)
	}
	if all := got.allBytesOf(2); len(all) != 2 || string(all[0]) != "abc" || len(all[1]) != 0 {
		t.Fatalf("field 2: %q", all)
	}
	if _, ok := got.bytesOf(1); ok {
		t.Fatal("a varint was read as bytes")
	}
	if _, err := decode(msg[:len(msg)-5]); err == nil {
		t.Fatal("a cut-off message decoded")
	}
}

func TestChallengeAndLicense(t *testing.T) {
	dev, err := DefaultDevice()
	if err != nil {
		t.Fatal(err)
	}
	public := &dev.key.PublicKey

	kid := randomBytes(t, 16)
	session, err := NewSession(kid)
	if err != nil {
		t.Fatal(err)
	}
	// The challenge is a SignedMessage: 1 type, 2 msg, 3 signature.
	signed := readFields(t, session.Challenge)
	if signed[1][0] != uint64(1) {
		t.Fatalf("type %v, want 1 (LICENSE_REQUEST)", signed[1][0])
	}
	request := signed[2][0].([]byte)
	hashed := sha1.Sum(request)
	if err := rsa.VerifyPSS(public, crypto.SHA1, hashed[:], signed[3][0].([]byte), &rsa.PSSOptions{SaltLength: 20}); err != nil {
		t.Fatalf("signature: %v", err)
	}
	req := readFields(t, request)
	if !bytes.Equal(req[1][0].([]byte), dev.clientID) || req[3][0] != uint64(1) || req[6][0] != uint64(21) {
		t.Fatalf("request fields: %v", req)
	}
	pssh := readFields(t, readFields(t, req[2][0].([]byte))[1][0].([]byte))
	if !bytes.Equal(readFields(t, pssh[1][0].([]byte))[2][0].([]byte), kid) || pssh[2][0] != uint64(LicenseStreaming) {
		t.Fatalf("pssh fields: %v", pssh)
	}
	if id := pssh[3][0].([]byte); len(id) != 32 || string(id) != string(bytes.ToUpper(id)) {
		t.Fatalf("request ID %q", id)
	}

	// Signed license with a signing key and a content key.
	signingKey, contentKey := randomBytes(t, 16), randomBytes(t, 16)
	license := makeSignedLicense(t, public, request, []Key{
		{KID: randomBytes(t, 16), Type: KeyTypeSigning, Key: signingKey},
		{KID: kid, Type: KeyTypeContent, Key: contentKey},
	})
	keys, err := session.Keys(license)
	if err != nil {
		t.Fatal(err)
	}
	if len(keys) != 2 || keys[1].Type != KeyTypeContent || !bytes.Equal(keys[1].Key, contentKey) || !bytes.Equal(keys[1].KID, kid) {
		t.Fatalf("keys: %+v", keys)
	}

	ck, err := session.ContentKeys(license)
	if err != nil {
		t.Fatal(err)
	}
	if len(ck) != 1 || !bytes.Equal(ck[0].Key, contentKey) {
		t.Fatalf("content keys: %+v", ck)
	}

	// Tampered signature must be rejected.
	tampered := bytes.Clone(license)
	// Flip a byte inside field 3 (signature).
	sf := readFields(t, license)
	badSig := bytes.Clone(sf[3][0].([]byte))
	badSig[0] ^= 0xff
	tampered = concat(small(1, 2), lengthField(2, sf[2][0].([]byte)), lengthField(3, badSig), lengthField(4, sf[4][0].([]byte)))
	if _, err := session.Keys(tampered); err == nil {
		t.Fatal("accepted license with invalid HMAC-SHA256 signature")
	}

	// Missing signature must be rejected.
	unsigned := concat(small(1, 2), lengthField(2, sf[2][0].([]byte)), lengthField(4, sf[4][0].([]byte)))
	if _, err := session.Keys(unsigned); err == nil {
		t.Fatal("accepted unsigned license")
	}

	// Wrong SignedMessage type and missing fields.
	if _, err := session.Keys(concat(small(1, 3), lengthField(2, nil), lengthField(3, badSig), lengthField(4, sf[4][0].([]byte)))); err == nil {
		t.Fatal("accepted non-license message")
	}
	if _, err := session.Keys(small(1, 2)); err == nil {
		t.Fatal("accepted empty license")
	}
}

func TestLongKeyIDKeepsItsLast16Bytes(t *testing.T) {
	kid := randomBytes(t, 32)
	session, err := NewSession(kid)
	if err != nil {
		t.Fatal(err)
	}
	request := readFields(t, session.Challenge)[2][0].([]byte)
	req := readFields(t, request)
	pssh := readFields(t, readFields(t, req[2][0].([]byte))[1][0].([]byte))
	if got := readFields(t, pssh[1][0].([]byte))[2][0].([]byte); !bytes.Equal(got, kid[16:]) {
		t.Fatalf("key ID %x, want %x", got, kid[16:])
	}
}

func TestPSSHAndLicenseTypes(t *testing.T) {
	kid := randomBytes(t, 16)
	v0Box := BuildPSSHBox(kid)
	session, err := NewSessionFromPSSH(v0Box)
	if err != nil {
		t.Fatal(err)
	}
	request := readFields(t, session.Challenge)[2][0].([]byte)
	req := readFields(t, request)
	pssh := readFields(t, readFields(t, req[2][0].([]byte))[1][0].([]byte))
	if got := readFields(t, pssh[1][0].([]byte))[2][0].([]byte); !bytes.Equal(got, kid) {
		t.Fatalf("v0 box KID %x, want %x", got, kid)
	}

	// Version-1 PSSH box with empty data payload and 1 KID.
	v1Box := make([]byte, 32+4+16)
	binary.BigEndian.PutUint32(v1Box[0:4], uint32(len(v1Box)))
	copy(v1Box[4:8], "pssh")
	v1Box[8] = 1
	copy(v1Box[12:28], SystemID[:])
	binary.BigEndian.PutUint32(v1Box[28:32], 1)
	copy(v1Box[32:48], kid)
	binary.BigEndian.PutUint32(v1Box[48:52], 0)
	v1Data, err := ParsePSSH(v1Box)
	if err != nil {
		t.Fatalf("ParsePSSH v1: %v", err)
	}
	dev, err := DefaultDevice()
	if err != nil {
		t.Fatal(err)
	}
	autoSess, err := dev.NewSessionWithType(v1Data, LicenseAutomatic)
	if err != nil {
		t.Fatal(err)
	}
	autoReq := readFields(t, readFields(t, autoSess.Challenge)[2][0].([]byte))
	autoPSSH := readFields(t, readFields(t, autoReq[2][0].([]byte))[1][0].([]byte))
	if autoPSSH[2][0] != uint64(LicenseAutomatic) {
		t.Fatalf("license type %v, want %d", autoPSSH[2][0], LicenseAutomatic)
	}

	// Wrong system ID rejected.
	badSys := bytes.Clone(v0Box)
	badSys[12] ^= 0xff
	if _, err := ParsePSSH(badSys); err == nil {
		t.Fatal("accepted PSSH with non-Widevine system ID")
	}
}

func TestParseWVDValidation(t *testing.T) {
	dev, err := ParseWVDBase64(wvd)
	if err != nil {
		t.Fatalf("ParseWVDBase64: %v", err)
	}
	if dev.SecurityLevel == 0 {
		t.Fatal("expected non-zero security level")
	}
	for _, bad := range [][]byte{
		nil,
		[]byte("WVD\x0100000"),
		[]byte("BAD\x0200000"),
		[]byte("WVD\x02\x00\x03\x00\x00\x04bad!"),
	} {
		if _, err := ParseWVD(bad); err == nil {
			t.Fatalf("ParseWVD(%q) succeeded, want error", bad)
		}
	}
}
