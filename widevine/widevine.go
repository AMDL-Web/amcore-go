package widevine

import (
	"crypto"
	"crypto/hmac"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha1"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"fmt"
	mathrand "math/rand/v2"
	"strings"
	"time"
)

// Widevine License_KeyContainer_KeyType enum values.
const (
	KeyTypeSigning         = 1
	KeyTypeContent         = 2
	KeyTypeKeyControl      = 3
	KeyTypeOperatorSession = 4
	KeyTypeEntitlement     = 5
	KeyTypeOEMContent      = 6
)

// Widevine LicenseType enum values for license requests.
const (
	LicenseStreaming = 1
	LicenseOffline   = 2
	LicenseAutomatic = 3
)

// Key is one decrypted key from a Widevine license response.
type Key struct {
	KID  []byte
	Type int
	IV   []byte
	Key  []byte
}

// Session holds a signed license request and the state required to verify and
// decrypt the license response that answers it.
type Session struct {
	// Challenge is the serialized SignedMessage (LICENSE_REQUEST) to send to
	// the license server (typically base64-encoded).
	Challenge []byte

	device  *Device
	request []byte
}

// NewSession creates a streaming license request for a single key ID using
// [DefaultDevice]. If kid is longer than 16 bytes, its last 16 bytes are used.
func NewSession(kid []byte) (*Session, error) {
	dev, err := DefaultDevice()
	if err != nil {
		return nil, err
	}
	return dev.NewSession(kid)
}

// NewSessionFromPSSH creates a streaming license request from initData (a full
// ISO BMFF "pssh" box or raw WidevinePsshData protobuf) using [DefaultDevice].
func NewSessionFromPSSH(initData []byte) (*Session, error) {
	dev, err := DefaultDevice()
	if err != nil {
		return nil, err
	}
	return dev.NewSessionFromPSSH(initData)
}

// NewSession creates a streaming license request for a single key ID using d.
// If kid is longer than 16 bytes, its last 16 bytes are used.
func (d *Device) NewSession(kid []byte) (*Session, error) {
	if len(kid) == 0 {
		return nil, errors.New("widevine: empty key ID")
	}
	if len(kid) > 16 {
		kid = kid[len(kid)-16:]
	}
	return d.NewSessionWithType(encode(field{2, kid}), LicenseStreaming)
}

// NewSessionFromPSSH creates a streaming license request from initData (a full
// ISO BMFF "pssh" box or raw WidevinePsshData protobuf) using d.
func (d *Device) NewSessionFromPSSH(initData []byte) (*Session, error) {
	psshData, err := ParsePSSH(initData)
	if err != nil {
		return nil, err
	}
	return d.NewSessionWithType(psshData, LicenseStreaming)
}

// NewSessionWithType creates a license request of licenseType (e.g.
// [LicenseStreaming] or [LicenseAutomatic]) for raw WidevinePsshData bytes.
func (d *Device) NewSessionWithType(psshData []byte, licenseType int) (*Session, error) {
	if d == nil || d.key == nil {
		return nil, errors.New("widevine: nil device")
	}
	if len(psshData) == 0 {
		return nil, errors.New("widevine: empty PSSH data")
	}
	if licenseType <= 0 {
		licenseType = LicenseStreaming
	}
	now := time.Now()
	requestID := make([]byte, 16)
	if _, err := rand.Read(requestID[:4]); err != nil {
		return nil, err
	}
	binary.LittleEndian.PutUint64(requestID[8:], uint64(now.UnixMilli()))

	// ContentIdentification.WidevinePsshData: pssh_data, license_type, request_id.
	widevinePssh := encode(
		field{1, psshData},
		field{2, licenseType},
		field{3, strings.ToUpper(hex.EncodeToString(requestID))},
	)
	contentID := encode(field{1, widevinePssh})
	request := encode(
		field{1, d.clientID},
		field{2, contentID},
		field{3, 1}, // NEW
		field{4, int(now.Unix())},
		field{6, 21}, // VERSION_2_1
		field{7, int(mathrand.Uint32N(0xffffffff))},
	)
	// RSASSA-PSS with SHA-1, MGF1, and a 20-byte salt.
	hashed := sha1.Sum(request)
	signature, err := rsa.SignPSS(rand.Reader, d.key, crypto.SHA1, hashed[:], &rsa.PSSOptions{SaltLength: 20})
	if err != nil {
		return nil, fmt.Errorf("widevine: sign challenge: %w", err)
	}
	return &Session{
		Challenge: encode(
			field{1, 1}, // LICENSE_REQUEST
			field{2, request},
			field{3, signature},
		),
		device:  d,
		request: request,
	}, nil
}

// Keys verifies and parses a Widevine SignedMessage (LICENSE) response and
// returns every key container it holds.
func (s *Session) Keys(license []byte) ([]Key, error) {
	msg, err := decode(license)
	if err != nil {
		return nil, err
	}
	if typ, _ := msg.numberOf(1); typ != 2 {
		return nil, errors.New("widevine: message is not a license")
	}
	body, okBody := msg.bytesOf(2)
	signature, okSig := msg.bytesOf(3)
	sessionKeyCipher, okKey := msg.bytesOf(4)
	if !okBody || !okKey {
		return nil, errors.New("widevine: license is missing body or session key")
	}
	if !okSig || len(signature) == 0 {
		return nil, errors.New("widevine: license is missing signature")
	}

	// Decrypt the 16-byte session key using RSAES-OAEP with SHA-1 and MGF1.
	sessionKey, err := rsa.DecryptOAEP(sha1.New(), nil, s.device.key, sessionKeyCipher, nil)
	if err != nil {
		return nil, fmt.Errorf("widevine: decrypt session key: %w", err)
	}
	if len(sessionKey) != 16 {
		return nil, fmt.Errorf("widevine: unexpected session key length %d", len(sessionKey))
	}

	// Derive the 32-byte server authentication key and verify HMAC-SHA256(body).
	authKey, err := deriveAuthKey(sessionKey, s.request)
	if err != nil {
		return nil, err
	}
	mac := hmac.New(sha256.New, authKey)
	mac.Write(body)
	if !hmac.Equal(signature, mac.Sum(nil)) {
		return nil, errors.New("widevine: invalid license signature")
	}

	// Derive the 16-byte content-key encryption key via AES-CMAC.
	encryptionKey, err := deriveEncKey(sessionKey, s.request)
	if err != nil {
		return nil, err
	}

	container, err := decode(body)
	if err != nil {
		return nil, err
	}
	var keys []Key
	for _, raw := range container.allBytesOf(3) {
		k, err := decode(raw)
		if err != nil {
			return nil, err
		}
		kid, _ := k.bytesOf(1)
		typ, _ := k.numberOf(4)
		iv, hasIV := k.bytesOf(2)
		encrypted, hasKey := k.bytesOf(3)
		key := Key{KID: kid, Type: int(typ), IV: iv, Key: []byte{}}
		if hasIV && hasKey {
			if key.Key, err = aesCBCDecrypt(encryptionKey, iv, encrypted); err != nil {
				return nil, err
			}
		}
		keys = append(keys, key)
	}
	return keys, nil
}

// ContentKeys verifies and parses license, returning only keys of type
// [KeyTypeContent]. Returns an error if no content keys are present.
func (s *Session) ContentKeys(license []byte) ([]Key, error) {
	all, err := s.Keys(license)
	if err != nil {
		return nil, err
	}
	var out []Key
	for _, k := range all {
		if k.Type == KeyTypeContent && len(k.Key) > 0 {
			out = append(out, k)
		}
	}
	if len(out) == 0 {
		return nil, errors.New("widevine: license contains no content keys")
	}
	return out, nil
}

func deriveEncKey(sessionKey, request []byte) ([]byte, error) {
	ctx := make([]byte, 0, 16+len(request))
	ctx = append(ctx, 1)
	ctx = append(ctx, "ENCRYPTION\x00"...)
	ctx = append(ctx, request...)
	ctx = binary.BigEndian.AppendUint32(ctx, 128)
	return aesCMAC(sessionKey, ctx)
}

func deriveAuthKey(sessionKey, request []byte) ([]byte, error) {
	ctx := make([]byte, 0, 20+len(request))
	ctx = append(ctx, 1)
	ctx = append(ctx, "AUTHENTICATION\x00"...)
	ctx = append(ctx, request...)
	ctx = binary.BigEndian.AppendUint32(ctx, 512)
	k1, err := aesCMAC(sessionKey, ctx)
	if err != nil {
		return nil, err
	}
	ctx[0] = 2
	k2, err := aesCMAC(sessionKey, ctx)
	if err != nil {
		return nil, err
	}
	return append(k1, k2...), nil
}
