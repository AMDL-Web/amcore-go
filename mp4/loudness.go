package mp4

import (
	"encoding/binary"
	"fmt"
	"io"
	"math"
)

// SoundCheckTargetLKFS is Apple Music's Sound Check target loudness (-16 LKFS,
// ITU-R BS.1770) used since Apple's 2022 LUFS transition.
const SoundCheckTargetLKFS = -16.0

// MaxHeaderBytes caps the amount of header data [ReadHeader] will read before
// seeing moov. Apple Music init segments are typically ~1–4 KiB.
const MaxHeaderBytes = 64 << 10

// programLoudness is MPEG-D DRC (ISO/IEC 23003-4) method_definition 1.
const programLoudness = 1

// Loudness holds ISO/IEC 14496-12 loudness metadata (moov/trak/udta/ludt) for
// a track (tlou) and optionally its album (alou).
type Loudness struct {
	// LKFS is the integrated program loudness in ITU-R BS.1770 LKFS; 0 when
	// absent.
	LKFS float64 `json:"lkfs,omitempty"`
	// Peak is the linear true peak (or sample peak if true peak is absent),
	// where 1.0 is digital full scale (0 dBFS); 0 when absent.
	Peak float64 `json:"peak,omitempty"`
	// Album is the album-level loudness and peak from alou. When returned by
	// [ReadLoudness], Album is always non-nil (and zero-valued if alou was
	// absent) so callers can distinguish "read, none present" from "not yet
	// inspected".
	Album *Loudness `json:"album,omitempty"`
}

// SoundCheckGain returns the gain in dB required to normalize the track to
// [SoundCheckTargetLKFS] (-16 LKFS), or 0 if LKFS is unset.
func (l Loudness) SoundCheckGain() float64 {
	return l.SoundCheckGainFor(SoundCheckTargetLKFS)
}

// AlbumSoundCheckGain returns the gain in dB required to normalize the album
// to [SoundCheckTargetLKFS] (-16 LKFS), or 0 if album loudness is unset.
func (l Loudness) AlbumSoundCheckGain() float64 {
	if l.Album == nil {
		return 0
	}
	return l.Album.SoundCheckGainFor(SoundCheckTargetLKFS)
}

// SoundCheckGainFor returns the gain in dB required to normalize the track to
// targetLKFS, or 0 if LKFS is unset.
func (l Loudness) SoundCheckGainFor(targetLKFS float64) float64 {
	if l.LKFS == 0 {
		return 0
	}
	return targetLKFS - l.LKFS
}

// ReadHeader reads top-level MP4 boxes from r up through the end of the moov
// box, bounded by [MaxHeaderBytes]. The returned bytes can be passed directly
// to [ReadLoudness].
func ReadHeader(r io.Reader) ([]byte, error) {
	var head []byte
	for {
		var hdr [8]byte
		if _, err := io.ReadFull(r, hdr[:]); err != nil {
			return head, err
		}
		size := binary.BigEndian.Uint32(hdr[:])
		if size < 8 || len(head)+int(size) > MaxHeaderBytes {
			return head, fmt.Errorf("mp4: unexpected %q box of %d bytes in header", hdr[4:], size)
		}
		box := make([]byte, size)
		copy(box, hdr[:])
		if _, err := io.ReadFull(r, box[8:]); err != nil {
			return head, err
		}
		head = append(head, box...)
		if string(hdr[4:]) == "moov" {
			return head, nil
		}
	}
}

// ReadLoudness extracts the first track's loudness (tlou) and album loudness
// (alou) from raw MP4 header bytes containing ftyp/moov (moov/trak/udta/ludt).
// ok is false when track loudness is absent; Album is always non-nil so
// callers know the header was inspected.
func ReadLoudness(head []byte) (l Loudness, ok bool) {
	l.Album = &Loudness{}
	b := head
	for _, typ := range []string{"moov", "trak", "udta", "ludt"} {
		if b, ok = childBox(b, typ); !ok {
			return l, false
		}
	}
	if alou, found := childBox(b, "alou"); found {
		*l.Album, _ = ParseLoudnessBox(alou)
	}
	tlou, found := childBox(b, "tlou")
	if !found {
		return l, false
	}
	track, ok := ParseLoudnessBox(tlou)
	l.LKFS, l.Peak = track.LKFS, track.Peak
	return l, ok
}

// ParseLoudnessBox parses the payload of an ISO/IEC 14496-12 LoudnessBaseBox
// (tlou or alou) and returns the baseline loudness measurement set (no EQ,
// downmix, or DRC applied).
func ParseLoudnessBox(b []byte) (Loudness, bool) {
	if len(b) < 4 {
		return Loudness{}, false
	}
	version := b[0]
	b = b[4:]
	sets := 1
	if version >= 1 {
		if len(b) < 1 {
			return Loudness{}, false
		}
		sets = int(b[0] & 0x3f)
		b = b[1:]
	}
	for range sets {
		eq := 0
		if version >= 1 {
			if len(b) < 1 {
				return Loudness{}, false
			}
			eq = int(b[0] & 0x3f)
			b = b[1:]
		}
		if len(b) < 7 {
			return Loudness{}, false
		}
		ids := binary.BigEndian.Uint16(b)
		downmix, drc := (ids>>6)&0x7f, ids&0x3f
		peaks := uint32(b[2])<<16 | uint32(b[3])<<8 | uint32(b[4])
		samplePeak, truePeak := peaks>>12, peaks&0xfff
		count := int(b[6])
		b = b[7:]
		if len(b) < 3*count {
			return Loudness{}, false
		}
		var l Loudness
		for i := range count {
			if m := b[3*i:]; m[0] == programLoudness {
				l.LKFS = -57.75 + 0.25*float64(m[1])
			}
		}
		b = b[3*count:]
		if eq != 0 || downmix != 0 || drc != 0 {
			continue
		}
		// Peak levels are encoded as 12-bit unsigned values counting down from
		// +20 dBFS in 1/32 dB steps (0 means unspecified).
		switch {
		case truePeak != 0:
			l.Peak = math.Pow(10, (20-float64(truePeak)/32)/20)
		case samplePeak != 0:
			l.Peak = math.Pow(10, (20-float64(samplePeak)/32)/20)
		}
		return l, l.LKFS != 0 || l.Peak != 0
	}
	return Loudness{}, false
}

// childBox returns the body of the first box with 4CC typ inside boxes.
func childBox(boxes []byte, typ string) ([]byte, bool) {
	for len(boxes) >= 8 {
		size := binary.BigEndian.Uint32(boxes)
		hdr := 8
		var boxSize uint64
		switch size {
		case 0:
			boxSize = uint64(len(boxes))
		case 1:
			if len(boxes) < 16 {
				return nil, false
			}
			boxSize = binary.BigEndian.Uint64(boxes[8:16])
			hdr = 16
		default:
			boxSize = uint64(size)
		}
		if boxSize < uint64(hdr) || boxSize > uint64(len(boxes)) {
			return nil, false
		}
		if string(boxes[4:8]) == typ {
			return boxes[hdr:boxSize], true
		}
		boxes = boxes[boxSize:]
	}
	return nil, false
}
