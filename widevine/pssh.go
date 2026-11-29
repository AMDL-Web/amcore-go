package widevine

import (
	"bytes"
	"encoding/binary"
	"errors"
	"fmt"
)

// BuildPSSHBox constructs a version-0 ISO BMFF Widevine "pssh" box whose
// WidevinePsshData payload lists kids.
func BuildPSSHBox(kids ...[]byte) []byte {
	fs := make([]field, 0, len(kids))
	for _, kid := range kids {
		if len(kid) > 16 {
			kid = kid[len(kid)-16:]
		}
		fs = append(fs, field{2, kid})
	}
	data := encode(fs...)
	box := make([]byte, 32+len(data))
	binary.BigEndian.PutUint32(box[0:4], uint32(len(box)))
	copy(box[4:8], "pssh")
	// bytes 8..11: version=0, flags=0
	copy(box[12:28], SystemID[:])
	binary.BigEndian.PutUint32(box[28:32], uint32(len(data)))
	copy(box[32:], data)
	return box
}

// ParsePSSH extracts the raw WidevinePsshData protobuf bytes from initData.
//
// initData may be either:
//   - a full ISO BMFF "pssh" box (version 0 or version 1) with Widevine's
//     [SystemID], or
//   - raw WidevinePsshData protobuf bytes directly.
//
// For a version-1 "pssh" box with an empty data payload and one or more KIDs,
// ParsePSSH synthesizes a WidevinePsshData message carrying those KIDs.
func ParsePSSH(initData []byte) ([]byte, error) {
	if len(initData) == 0 {
		return nil, errors.New("widevine: empty PSSH data")
	}
	if len(initData) >= 8 && string(initData[4:8]) == "pssh" {
		return parsePSSHBox(initData)
	}
	if _, err := decode(initData); err != nil {
		return nil, fmt.Errorf("widevine: invalid raw PSSH data: %w", err)
	}
	return bytes.Clone(initData), nil
}

func parsePSSHBox(box []byte) ([]byte, error) {
	if len(box) < 32 {
		return nil, errors.New("widevine: PSSH box too short")
	}
	size := int(binary.BigEndian.Uint32(box[0:4]))
	if size == 0 {
		size = len(box)
	}
	if size < 32 || size > len(box) {
		return nil, fmt.Errorf("widevine: invalid PSSH box size %d (have %d)", size, len(box))
	}
	box = box[:size]
	version := box[8]
	if !bytes.Equal(box[12:28], SystemID[:]) {
		return nil, fmt.Errorf("widevine: PSSH system ID %x is not Widevine", box[12:28])
	}
	at := 28
	var v1Kids [][]byte
	if version == 1 {
		if at+4 > len(box) {
			return nil, errors.New("widevine: truncated v1 PSSH KID count")
		}
		kidCount := int(binary.BigEndian.Uint32(box[at : at+4]))
		at += 4
		if at+kidCount*16 > len(box) {
			return nil, errors.New("widevine: truncated v1 PSSH KID list")
		}
		for i := 0; i < kidCount; i++ {
			v1Kids = append(v1Kids, box[at:at+16])
			at += 16
		}
	} else if version != 0 {
		return nil, fmt.Errorf("widevine: unsupported PSSH version %d", version)
	}
	if at+4 > len(box) {
		return nil, errors.New("widevine: truncated PSSH data length")
	}
	dataLen := int(binary.BigEndian.Uint32(box[at : at+4]))
	at += 4
	if at+dataLen > len(box) {
		return nil, errors.New("widevine: truncated PSSH payload")
	}
	if dataLen > 0 {
		payload := box[at : at+dataLen]
		if _, err := decode(payload); err != nil {
			return nil, fmt.Errorf("widevine: invalid PSSH payload: %w", err)
		}
		return bytes.Clone(payload), nil
	}
	if len(v1Kids) > 0 {
		fs := make([]field, 0, len(v1Kids))
		for _, kid := range v1Kids {
			fs = append(fs, field{2, kid})
		}
		return encode(fs...), nil
	}
	return nil, errors.New("widevine: PSSH box has no data or KIDs")
}
