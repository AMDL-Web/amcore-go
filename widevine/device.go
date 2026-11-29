package widevine

import (
	"bytes"
	"crypto/rsa"
	"crypto/x509"
	"encoding/base64"
	"encoding/binary"
	"errors"
	"fmt"
	"strings"
	"sync"
)

// SystemID is the 16-byte Widevine DRM system UUID
// (edef8ba9-79d6-4ace-a3c8-27dcd51d21ed).
var SystemID = [16]byte{
	0xed, 0xef, 0x8b, 0xa9, 0x79, 0xd6, 0x4a, 0xce,
	0xa3, 0xc8, 0x27, 0xdc, 0xd5, 0x1d, 0x21, 0xed,
}

// SystemIDString is the hyphenated string form of [SystemID].
const SystemIDString = "edef8ba9-79d6-4ace-a3c8-27dcd51d21ed"

// Device holds a parsed Widevine Device (.wvd v2): its RSA private key and
// serialized ClientIdentification message. A Device is immutable and safe for
// concurrent use.
type Device struct {
	DeviceType    uint8
	SecurityLevel uint8
	Flags         uint8

	key      *rsa.PrivateKey
	clientID []byte
}

var (
	defaultOnce   sync.Once
	defaultDevice *Device
	defaultErr    error
)

// DefaultDevice returns the embedded Widevine L3 test device, parsed once per
// process.
func DefaultDevice() (*Device, error) {
	defaultOnce.Do(func() { defaultDevice, defaultErr = ParseWVDBase64(wvd) })
	return defaultDevice, defaultErr
}

// ParseWVDBase64 decodes a base64-encoded Widevine Device (.wvd v2) blob.
func ParseWVDBase64(b64 string) (*Device, error) {
	raw, err := base64.StdEncoding.DecodeString(strings.TrimSpace(b64))
	if err != nil {
		return nil, fmt.Errorf("widevine: decode base64 device: %w", err)
	}
	return ParseWVD(raw)
}

// ParseWVD parses a binary Widevine Device (.wvd) version 2 file:
//
//	bytes 0..2: "WVD" magic
//	byte  3:    version (2)
//	bytes 4..6: device type, security level, flags
//	bytes 7..8: uint16be private_key_len, followed by PKCS#1/PKCS#8 DER key
//	next 2:     uint16be client_id_len, followed by ClientIdentification protobuf
func ParseWVD(raw []byte) (*Device, error) {
	bad := errors.New("widevine: invalid WVD v2 device")
	if len(raw) < 9 || raw[0] != 'W' || raw[1] != 'V' || raw[2] != 'D' || raw[3] != 2 {
		return nil, bad
	}
	at := 7
	keyLen := int(binary.BigEndian.Uint16(raw[at : at+2]))
	at += 2
	if keyLen == 0 || at+keyLen+2 > len(raw) {
		return nil, bad
	}
	key, err := parseRSAPrivateKey(raw[at : at+keyLen])
	if err != nil {
		return nil, fmt.Errorf("widevine: parse device private key: %w", err)
	}
	at += keyLen
	idLen := int(binary.BigEndian.Uint16(raw[at : at+2]))
	at += 2
	if idLen == 0 || at+idLen > len(raw) {
		return nil, bad
	}
	return &Device{
		DeviceType:    raw[4],
		SecurityLevel: raw[5],
		Flags:         raw[6],
		key:           key,
		clientID:      bytes.Clone(raw[at : at+idLen]),
	}, nil
}

func parseRSAPrivateKey(der []byte) (*rsa.PrivateKey, error) {
	if key, err := x509.ParsePKCS1PrivateKey(der); err == nil {
		return key, nil
	}
	parsed, err := x509.ParsePKCS8PrivateKey(der)
	if err != nil {
		return nil, err
	}
	key, ok := parsed.(*rsa.PrivateKey)
	if !ok {
		return nil, errors.New("not an RSA private key")
	}
	return key, nil
}
