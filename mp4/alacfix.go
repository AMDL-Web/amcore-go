package mp4

import (
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"math/bits"
	"os"
	"unsafe"
)

// quickReadWindow bounds how much of an MP4 file [ScanALACPackets] buffers at
// once so full-track ALAC scans never load an entire track into RAM.
const quickReadWindow = 1 << 20

// ALACParams holds the ALAC Magic Cookie parameters required to parse ALAC
// bitstreams and locate each packet's body end bit.
type ALACParams struct {
	MaxSamplesPerFrame uint32
	SampleSize         uint8
	RiceHistoryMult    uint8
	RiceInitialHistory uint8
	RiceLimit          uint8
	Channels           uint8
}

// SampleLocation identifies a single MP4 media sample's byte offset and size.
type SampleLocation struct {
	Offset int64
	Size   int
}

// BoxRange describes the byte boundaries of a top-level MP4 box: Start is the
// box header offset, Body is the payload start offset, and End is the
// exclusive end offset.
type BoxRange struct {
	Start int64
	Body  int64
	End   int64
}

// SoundTrackInfo describes one audio track discovered in an MP4 moov box.
type SoundTrackInfo struct {
	Format  string
	ALAC    *ALACParams
	Samples []SampleLocation
}

// MP4Layout summarizes the top-level moov/mdat layout and audio tracks of an
// MP4/M4A container.
type MP4Layout struct {
	Moov   BoxRange
	Mdats  []BoxRange
	Tracks []SoundTrackInfo
}

// InspectMP4Layout parses top-level boxes and every audio track's sample table
// (and ALAC magic cookie when present) from r of total byte length size.
func InspectMP4Layout(r io.ReaderAt, size int64) (MP4Layout, error) {
	moov, mdats, err := topLevelBoxes(r, size)
	if err != nil {
		return MP4Layout{}, err
	}
	moovBytes := make([]byte, moov.end-moov.start)
	if _, err := r.ReadAt(moovBytes, moov.start); err != nil {
		return MP4Layout{}, fmt.Errorf("mp4: read moov box: %w", err)
	}
	tracks, err := findSoundTracks(moovBytes)
	if err != nil {
		return MP4Layout{}, err
	}
	out := MP4Layout{
		Moov:  BoxRange{Start: moov.start, Body: moov.body, End: moov.end},
		Mdats: make([]BoxRange, len(mdats)),
	}
	for i, m := range mdats {
		out.Mdats[i] = BoxRange{Start: m.start, Body: m.body, End: m.end}
	}
	for _, tr := range tracks {
		locs, err := readSampleLocations(moovBytes, tr.stbl)
		if err != nil {
			return MP4Layout{}, fmt.Errorf("mp4: %s sample table: %w", tr.format, err)
		}
		info := SoundTrackInfo{Format: tr.format, Samples: locs}
		if tr.format == "alac" {
			params, err := extractALACParams(moovBytes, tr.entry)
			if err != nil {
				return MP4Layout{}, err
			}
			info.ALAC = &params
		}
		out.Tracks = append(out.Tracks, info)
	}
	return out, nil
}

// ALACPacketInspection describes the parsed bitstream status of a single ALAC
// packet. It distinguishes ordinary compressed frames from uncompressed escape
// frames (notCompressed=1), which are susceptible to Apple Music's server-side
// 4-byte tail overwrite bug where the last 23 bits of PCM audio plus the 3-bit
// TYPE_END and 6 zero pad bits are clobbered by heap metadata.
type ALACPacketInspection struct {
	// BodyEndBit is the bit offset immediately after the last channel element,
	// or -1 if the packet does not parse as valid ALAC.
	BodyEndBit int
	// IsEscape reports whether any channel element in the packet uses ALAC's
	// uncompressed PCM escape mode (notCompressed=1).
	IsEscape bool
	// HasEndTag reports whether a 3-bit TYPE_END (0b111) element starts at
	// BodyEndBit.
	HasEndTag bool
	// TrailingPadBits is the number of bits remaining after TYPE_END
	// (len(packet)*8 - (BodyEndBit + 3)), or -1 if BodyEndBit < 0 or fewer than
	// 3 bits remain.
	TrailingPadBits int
	// CleanPadding reports whether TrailingPadBits is within [0, 8] and every
	// trailing pad bit after TYPE_END is zero.
	CleanPadding bool
}

// Valid reports whether the packet parsed cleanly as ALAC.
func (s ALACPacketInspection) Valid() bool { return s.BodyEndBit >= 0 }

// DamagedEscape reports whether this is an uncompressed escape frame whose
// tail does not match canonical ALAC encoding (TYPE_END 0b111 followed solely
// by zero padding bits). This catches both missing END tags and "invisible"
// corruption where overwritten tail bytes happen to leave 0b111 in the END
// slot with non-zero trailing pad bits — frames that FFmpeg decodes silently
// even though their final PCM sample was overwritten upstream.
func (s ALACPacketInspection) DamagedEscape() bool {
	return s.BodyEndBit >= 0 && s.IsEscape && (!s.HasEndTag || !s.CleanPadding)
}

// InvisibleDamagedEscape reports whether this is a damaged escape frame whose
// TYPE_END bits still happen to read 0b111 (passing FFmpeg and naive END-tag
// checks) while its trailing pad bits are non-zero.
func (s ALACPacketInspection) InvisibleDamagedEscape() bool {
	return s.DamagedEscape() && s.HasEndTag
}

// NeedsRepair reports whether patching TYPE_END and zeroing trailing pad bits
// in place can normalize the packet: either TYPE_END is missing (any packet
// with at least 3 trailing bits; note that restoring TYPE_END does not remove
// excess trailing bytes past the 8-bit ceiling checked by [CleanTerminator])
// or an uncompressed escape frame within the 8-bit padding ceiling has dirty
// trailing pad bits.
func (s ALACPacketInspection) NeedsRepair() bool {
	if s.BodyEndBit < 0 || s.TrailingPadBits < 0 {
		return false
	}
	if !s.HasEndTag {
		return true
	}
	return s.IsEscape && !s.CleanPadding && s.TrailingPadBits <= 8
}

// CleanTerminator reports whether the packet closes with a valid TYPE_END
// element within 8 trailing pad bits (and, for escape frames, all-zero
// trailing padding).
func (s ALACPacketInspection) CleanTerminator() bool {
	if s.BodyEndBit < 0 || !s.HasEndTag || s.TrailingPadBits < 0 || s.TrailingPadBits > 8 {
		return false
	}
	if s.IsEscape {
		return s.CleanPadding
	}
	return true
}

// ALACRepairReport summarizes the ALAC packets inspected and patched by
// [RepairALAC].
//
// Patching TYPE_END and zeroing trailing pad bits restores decodability for
// strict decoders (such as FFmpeg and foobar2000), not the original PCM
// samples. On Apple Music's affected escape frames, the last 4 bytes
// (containing 23 bits of the final sample plus END/padding) were overwritten
// server-side before distribution and cannot be recovered from the delivered
// file.
type ALACRepairReport struct {
	// PatchedPackets is the total number of packets whose terminator or
	// trailing pad bits were rewritten.
	PatchedPackets int
	// DamagedEscapeFrames is the number of uncompressed escape frames that
	// exhibited tail corruption (missing TYPE_END or non-zero trailing padding).
	DamagedEscapeFrames int
	// InvisibleDamagedFrames is the subset of DamagedEscapeFrames whose
	// overwritten tail still left 0b111 in the TYPE_END slot with non-zero pad
	// bits.
	InvisibleDamagedFrames int
	// ConcealedEscapeFrames is the number of damaged uncompressed escape frames
	// whose overwritten final sample was smoothed via [ConcealALACEscapePacket]
	// (only populated when [ALACRepairOptions.ConcealEscapeSamples] is enabled).
	ConcealedEscapeFrames int
	// DamagedFrameIndices holds the 1-based packet indices of damaged escape
	// frames (or patched non-escape frames), in ascending order.
	DamagedFrameIndices []int
	// TotalPackets is the total number of ALAC packets inspected.
	TotalPackets int
	// SamplesPerFrame is MaxSamplesPerFrame from the ALAC magic cookie
	// (typically 4096), used with sample rate to estimate timestamps.
	SamplesPerFrame uint32
}

// InspectALACPacket parses packet according to params and classifies its
// bitstream terminator and escape-frame tail health with zero allocations.
func InspectALACPacket(packet []byte, params ALACParams) ALACPacketInspection {
	return inspectALACPacket(packet, &params)
}

// PatchALACPacketTerminator writes the 3-bit TYPE_END (0b111) element at
// bodyEndBit in packet and zeroes every trailing pad bit. It returns false if
// bodyEndBit is negative or fewer than 3 bits remain in packet.
//
// Patching TYPE_END restores decodability for strict decoders, not the
// original PCM samples when Apple's server-side escape-frame bug overwrote the
// final 4 bytes upstream.
func PatchALACPacketTerminator(packet []byte, bodyEndBit int) bool {
	return patchALACTerminator(packet, 0, len(packet), bodyEndBit)
}

// FindALACBodyEndBit parses packet according to params and returns the bit
// offset immediately after the last channel element, or -1 if packet does not
// parse as valid ALAC.
func FindALACBodyEndBit(packet []byte, params ALACParams) int {
	bodyEnd, _ := findALACBodyEnd(packet, &params)
	return bodyEnd
}

// HasALACEndTag reports whether an ALAC TYPE_END element (0b111) starts at
// bodyEndBit in packet.
func HasALACEndTag(packet []byte, bodyEndBit int) bool {
	return alacEndTagAt(packet, bodyEndBit)
}

type alacBitReader struct {
	buf []byte
	pos int
}

var errALACBitEOF = errors.New("mp4: alac bit reader EOF")

func newALACBitReader(buf []byte) *alacBitReader {
	return &alacBitReader{buf: buf}
}

func (r *alacBitReader) left() int {
	return len(r.buf)*8 - r.pos
}

// window returns the next bits left-aligned in a uint64 (at least 57 bits
// valid); bits past the end of buf read as zero.
func (r *alacBitReader) window() uint64 {
	i := r.pos >> 3
	var v uint64
	if i+8 <= len(r.buf) {
		v = binary.BigEndian.Uint64(r.buf[i:])
	} else {
		for j := 0; j < 8; j++ {
			v <<= 8
			if i+j < len(r.buf) {
				v |= uint64(r.buf[i+j])
			}
		}
	}
	return v << uint(r.pos&7)
}

func (r *alacBitReader) read(n int) (uint32, error) {
	out, err := r.show(n)
	if err == nil {
		r.pos += n
	}
	return out, err
}

func (r *alacBitReader) show(n int) (uint32, error) {
	if n == 0 {
		return 0, nil
	}
	if n < 0 || n > 32 || r.pos+n > len(r.buf)*8 {
		return 0, errALACBitEOF
	}
	return uint32(r.window() >> uint(64-n)), nil
}

func (r *alacBitReader) skip(n int) error {
	if n < 0 || r.pos+n > len(r.buf)*8 {
		return errALACBitEOF
	}
	r.pos += n
	return nil
}

func (r *alacBitReader) readSigned(n int) (int32, error) {
	out, err := r.read(n)
	if err != nil {
		return 0, err
	}
	if out&(1<<uint(n-1)) != 0 {
		return int32(out) - int32(1<<uint(n)), nil
	}
	return int32(out), nil
}

type mp4Atom struct {
	bodyOff int
	endOff  int
}

type alacTrackData struct {
	params ALACParams
	locs   []SampleLocation
}

// ALACRepairOptions configures [RepairALACWithOptions].
type ALACRepairOptions struct {
	// ConcealEscapeSamples enables perceptually lossless (lossy) two-sided AR24
	// single-sample error concealment via [ConcealALACEscapePacket] on damaged
	// uncompressed escape frames before normalizing TYPE_END and zero padding.
	// Leave false (default) to patch terminators only without altering PCM bits.
	ConcealEscapeSamples bool
}

// RepairALAC inspects every ALAC audio track in song (a complete flattened
// MP4/M4A), patches any packet lacking a trailing TYPE_END (0b111) element or
// any uncompressed escape frame with non-zero trailing pad bits, and returns a
// repaired copy along with a detailed [ALACRepairReport]. Non-ALAC MP4s are
// returned unchanged with an empty report.
//
// Patching restores decodability for strict decoders, not the original PCM
// samples on upstream-damaged Apple Music escape frames.
func RepairALAC(song []byte) ([]byte, ALACRepairReport, error) {
	return RepairALACWithOptions(song, ALACRepairOptions{})
}

// RepairALACWithOptions behaves like [RepairALAC] while honoring opts (such as
// opt-in single-sample error concealment on damaged escape frames).
func RepairALACWithOptions(song []byte, opts ALACRepairOptions) ([]byte, ALACRepairReport, error) {
	tracks, err := findALACRepairTracks(song)
	if err != nil {
		return nil, ALACRepairReport{}, err
	}
	if len(tracks) == 0 {
		return append([]byte(nil), song...), ALACRepairReport{}, nil
	}

	repaired := append([]byte(nil), song...)
	var report ALACRepairReport
	for _, track := range tracks {
		if report.SamplesPerFrame == 0 {
			report.SamplesPerFrame = track.params.MaxSamplesPerFrame
		}
		packetBase := report.TotalPackets
		report.TotalPackets += len(track.locs)
		for i, loc := range track.locs {
			if loc.Size <= 0 || loc.Offset < 0 || loc.Offset+int64(loc.Size) > int64(len(repaired)) {
				continue
			}
			packet := repaired[loc.Offset : loc.Offset+int64(loc.Size)]
			st := inspectALACPacket(packet, &track.params)
			if !st.Valid() {
				continue
			}
			damagedEscape := st.DamagedEscape()
			if damagedEscape {
				report.DamagedEscapeFrames++
				if st.InvisibleDamagedEscape() {
					report.InvisibleDamagedFrames++
				}
			}
			patched := false
			if damagedEscape && opts.ConcealEscapeSamples {
				var nextPkt []byte
				if i+1 < len(track.locs) {
					nloc := track.locs[i+1]
					if nloc.Size > 0 && nloc.Offset >= 0 && nloc.Offset+int64(nloc.Size) <= int64(len(repaired)) {
						nextPkt = repaired[nloc.Offset : nloc.Offset+int64(nloc.Size)]
					}
				}
				if ConcealALACEscapePacket(packet, nextPkt, track.params) {
					report.ConcealedEscapeFrames++
					report.PatchedPackets++
					patched = true
				}
			}
			if !patched && st.NeedsRepair() {
				if patchALACTerminator(repaired, loc.Offset, loc.Size, st.BodyEndBit) {
					report.PatchedPackets++
					patched = true
				}
			}
			if damagedEscape || patched {
				report.DamagedFrameIndices = append(report.DamagedFrameIndices, packetBase+i+1)
			}
		}
	}
	return repaired, report, nil
}

// RepairALACTerminators inspects every ALAC audio track in song (a complete
// flattened MP4/M4A) and patches any ALAC packet lacking a trailing TYPE_END
// (0b111) element or escape frame with non-zero trailing pad bits, zeroing
// remaining pad bits. It returns a repaired copy of song and the number of
// patched packets. Non-ALAC MP4s are returned unchanged with patched == 0.
//
// Prefer [RepairALAC] when callers also need damaged escape-frame counts and
// packet indices.
func RepairALACTerminators(song []byte) ([]byte, int, error) {
	repaired, report, err := RepairALAC(song)
	if err != nil {
		return nil, 0, err
	}
	return repaired, report.PatchedPackets, nil
}

// ScanALACPackets reads every ALAC packet listed in locs from r using a
// sliding 1 MiB buffer and verifies that each packet parses cleanly and closes
// with a TYPE_END (tag 7) element followed by at most 8 padding bits.
func ScanALACPackets(ctx context.Context, r io.ReaderAt, fileSize int64, params ALACParams, locs []SampleLocation) error {
	if ctx == nil {
		ctx = context.Background()
	}
	window := &sampleWindow{r: r, size: fileSize}
	return scanALACPacketsWindow(ctx, window, &params, locs)
}

// VerifyMP4Layout performs a pure-Go structural and ALAC integrity check on
// an MP4/M4A accessible via r of total byte length size:
//
//   - Walks top-level boxes and ensures none are truncated or stray.
//   - Parses every audio track's sample table (stsz/stsc/stco|co64) and
//     verifies every listed sample lies within an mdat box.
//   - For ALAC tracks, scans every ALAC packet via [ScanALACPackets] to ensure
//     it parses and terminates with a clean END element.
func VerifyMP4Layout(ctx context.Context, r io.ReaderAt, size int64) error {
	if ctx == nil {
		ctx = context.Background()
	}
	moov, mdats, err := topLevelBoxes(r, size)
	if err != nil {
		return err
	}
	moovBytes := make([]byte, moov.end-moov.start)
	if _, err := r.ReadAt(moovBytes, moov.start); err != nil {
		return fmt.Errorf("mp4: read moov box: %w", err)
	}
	tracks, err := findSoundTracks(moovBytes)
	if err != nil {
		return err
	}
	if len(tracks) == 0 {
		return errors.New("mp4: no audio track")
	}
	window := &sampleWindow{r: r, size: size}
	for _, track := range tracks {
		locs, err := readSampleLocations(moovBytes, track.stbl)
		if err != nil {
			return fmt.Errorf("mp4: %s sample table: %w", track.format, err)
		}
		listed, err := stszSampleCount(moovBytes, track.stbl)
		if err != nil {
			return fmt.Errorf("mp4: %s sample table: %w", track.format, err)
		}
		if listed == 0 || len(locs) != listed {
			return fmt.Errorf("mp4: %s sample table lists %d samples but its chunks place %d", track.format, listed, len(locs))
		}
		for i, loc := range locs {
			if !insideBox(mdats, loc) {
				return fmt.Errorf("mp4: %s sample %d of %d (offset %d, %d bytes) lies outside the media data; the file is truncated or mis-offset",
					track.format, i+1, len(locs), loc.Offset, loc.Size)
			}
		}
		if track.format != "alac" {
			continue
		}
		params, err := extractALACParams(moovBytes, track.entry)
		if err != nil {
			return err
		}
		if err := scanALACPacketsWindow(ctx, window, &params, locs); err != nil {
			return err
		}
	}
	return nil
}

// VerifyMP4FileLayout opens path and runs [VerifyMP4Layout].
func VerifyMP4FileLayout(ctx context.Context, path string) error {
	f, err := os.Open(path)
	if err != nil {
		return err
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil {
		return err
	}
	return VerifyMP4Layout(ctx, f, info.Size())
}

func scanALACPacketsWindow(ctx context.Context, window *sampleWindow, params *ALACParams, locs []SampleLocation) error {
	unterminated, firstUnterminated := 0, 0
	for i, loc := range locs {
		if i%256 == 0 {
			if err := ctx.Err(); err != nil {
				return err
			}
		}
		packet, err := window.read(loc)
		if err != nil {
			return fmt.Errorf("mp4: read ALAC packet %d of %d: %w", i+1, len(locs), err)
		}
		st := inspectALACPacket(packet, params)
		if !st.Valid() {
			return fmt.Errorf("mp4: ALAC packet %d of %d does not parse", i+1, len(locs))
		}
		if st.CleanTerminator() {
			continue
		}
		if unterminated == 0 {
			firstUnterminated = i + 1
		}
		unterminated++
	}
	if unterminated > 0 {
		return fmt.Errorf("mp4: %d ALAC packets of %d lack a clean END element (first: packet %d)", unterminated, len(locs), firstUnterminated)
	}
	return nil
}

func inspectALACPacket(packet []byte, params *ALACParams) ALACPacketInspection {
	bodyEnd, isEscape := findALACBodyEnd(packet, params)
	if bodyEnd < 0 {
		return ALACPacketInspection{BodyEndBit: -1, TrailingPadBits: -1}
	}
	totalBits := len(packet) * 8
	padBits := -1
	hasEnd := false
	cleanPad := false
	if bodyEnd+3 <= totalBits {
		padBits = totalBits - (bodyEnd + 3)
		hasEnd = alacEndTagAt(packet, bodyEnd)
		if padBits <= 8 {
			cleanPad = alacPaddingZero(packet, bodyEnd+3)
		}
	}
	return ALACPacketInspection{
		BodyEndBit:      bodyEnd,
		IsEscape:        isEscape,
		HasEndTag:       hasEnd,
		TrailingPadBits: padBits,
		CleanPadding:    cleanPad,
	}
}

func alacPaddingZero(packet []byte, padStart int) bool {
	totalBits := len(packet) * 8
	if padStart < 0 || padStart > totalBits {
		return false
	}
	byteIdx := padStart >> 3
	if bitInByte := padStart & 7; bitInByte != 0 {
		mask := byte(0xff >> uint(bitInByte))
		if packet[byteIdx]&mask != 0 {
			return false
		}
		byteIdx++
	}
	for i := byteIdx; i < len(packet); i++ {
		if packet[i] != 0 {
			return false
		}
	}
	return true
}

func alacEndTagAt(packet []byte, bodyEnd int) bool {
	totalBits := len(packet) * 8
	if bodyEnd < 0 || bodyEnd+3 > totalBits {
		return false
	}
	byteIdx := bodyEnd >> 3
	v := uint16(packet[byteIdx]) << 8
	if byteIdx+1 < len(packet) {
		v |= uint16(packet[byteIdx+1])
	}
	return ((v << uint(bodyEnd&7)) >> 13) == 7
}

func findALACBodyEndBit(packet []byte, params *ALACParams) int {
	bodyEnd, _ := findALACBodyEnd(packet, params)
	return bodyEnd
}

func findALACBodyEnd(packet []byte, params *ALACParams) (int, bool) {
	if params.RiceLimit < 1 || params.RiceLimit > 32 {
		return findALACBodyEndSlow(packet, params)
	}
	br := fastALACBitReader{
		buf:       packet,
		totalBits: len(packet) * 8,
	}
	channelsUsed := 0
	lastEnd := -1
	isEscape := false
	for br.left() >= 3 {
		channels, isEnd, elemEscape, err := scanALACElementFast(&br, params)
		if err != nil {
			return -1, false
		}
		if isEnd {
			return br.pos, isEscape
		}
		isEscape = isEscape || elemEscape
		lastEnd = br.pos
		channelsUsed += channels
		if channelsUsed >= int(params.Channels) {
			return lastEnd, isEscape
		}
	}
	return lastEnd, isEscape
}

type fastALACBitReader struct {
	buf       []byte
	totalBits int
	pos       int
}

func (r *fastALACBitReader) left() int {
	return r.totalBits - r.pos
}

func (r *fastALACBitReader) read(n int) (uint32, error) {
	if n == 0 {
		return 0, nil
	}
	if n < 0 || n > 32 || r.pos+n > r.totalBits {
		return 0, errALACBitEOF
	}
	i := r.pos >> 3
	var v uint64
	if i+8 <= len(r.buf) {
		v = binary.BigEndian.Uint64(r.buf[i:])
	} else {
		rem := len(r.buf) - i
		for j := 0; j < rem; j++ {
			v |= uint64(r.buf[i+j]) << uint(56-j*8)
		}
	}
	out := uint32((v << (uint(r.pos&7) & 63)) >> (uint(64-n) & 63))
	r.pos += n
	return out, nil
}

func (r *fastALACBitReader) skip(n int) error {
	if n < 0 || r.pos+n > r.totalBits {
		return errALACBitEOF
	}
	r.pos += n
	return nil
}

func scanALACElementFast(reader *fastALACBitReader, params *ALACParams) (int, bool, bool, error) {
	elem, err := reader.read(3)
	if err != nil {
		return 0, false, false, err
	}
	if elem == 7 {
		return 0, true, false, nil
	}
	if elem > 1 && elem != 3 {
		return 0, false, false, fmt.Errorf("mp4: unsupported ALAC element tag %d", elem)
	}

	channels := 1
	if elem == 1 {
		channels = 2
	}
	if err := reader.skip(16); err != nil {
		return 0, false, false, err
	}
	headerFlags, err := reader.read(4)
	if err != nil {
		return 0, false, false, err
	}
	hasSize := (headerFlags >> 3) & 1
	extraBits := int((headerFlags>>1)&3) << 3
	notCompressed := headerFlags & 1

	bps := int(params.SampleSize) - extraBits + channels - 1
	if bps < 1 || bps > 32 {
		return 0, false, false, fmt.Errorf("mp4: bad ALAC bits-per-sample %d", bps)
	}
	outputSamples := params.MaxSamplesPerFrame
	if hasSize != 0 {
		outputSamples, err = reader.read(32)
		if err != nil {
			return 0, false, false, err
		}
	}
	if outputSamples == 0 || outputSamples > params.MaxSamplesPerFrame {
		return 0, false, false, fmt.Errorf("mp4: bad ALAC output samples %d", outputSamples)
	}

	if notCompressed != 0 {
		need64 := int64(outputSamples) * int64(channels) * int64(params.SampleSize)
		if need64 < 0 || need64 > int64(reader.left()) {
			return 0, false, true, errALACBitEOF
		}
		return channels, false, true, reader.skip(int(need64))
	}

	if err := reader.skip(16); err != nil {
		return 0, false, false, err
	}
	var riceHistoryMultipliers [2]uint32
	for ch := 0; ch < channels; ch++ {
		hdr, err := reader.read(16)
		if err != nil {
			return 0, false, false, err
		}
		lpcQuant := (hdr >> 8) & 0x0f
		riceMult := (hdr >> 5) & 0x07
		lpcOrder := hdr & 0x1f
		if lpcQuant == 0 || lpcOrder >= params.MaxSamplesPerFrame {
			return 0, false, false, errors.New("mp4: bad ALAC LPC header")
		}
		if err := reader.skip(int(lpcOrder) * 16); err != nil {
			return 0, false, false, err
		}
		riceHistoryMultipliers[ch] = riceMult
	}
	if extraBits != 0 {
		need64 := int64(outputSamples) * int64(channels) * int64(extraBits)
		if need64 < 0 || need64 > int64(reader.left()) {
			return 0, false, false, errALACBitEOF
		}
		if err := reader.skip(int(need64)); err != nil {
			return 0, false, false, err
		}
	}
	for ch := 0; ch < channels; ch++ {
		riceMult := (riceHistoryMultipliers[ch] * uint32(params.RiceHistoryMult)) / 4
		nextPos, err := skipALACRiceFast(reader.buf, reader.pos, reader.totalBits, int(outputSamples), bps, riceMult, params)
		if err != nil {
			return 0, false, false, err
		}
		reader.pos = nextPos
	}
	return channels, false, false, nil
}

// skipALACRiceHotPureGo is the pure-Go fallback (and reference oracle) for
// skipALACRiceHot. It is kept noinline with minimal live registers so Go's
// register allocator keeps loop state in GPRs. Caller guarantees
// signModifier == 0, fastBitLimit == (len(buf)-8)*8 >= 0, 1 <= limit < 32, and
// 1 <= bps <= 32, so every iteration has at least 57 readable bits (enough for
// the worst-case 9+32=41 bit escape scalar) without per-sample slice bounds
// checks.
//
//go:noinline
func skipALACRiceHotPureGo(
	basePtr unsafe.Pointer,
	pos, fastBitLimit, rem, bps, limit int,
	history, riceMult uint32,
) (outPos, outRem int, outHistory uint32, zeroRun bool) {
	for rem > 0 && pos <= fastBitLimit {
		w := binary.BigEndian.Uint64((*(*[8]byte)(unsafe.Add(basePtr, uintptr(pos>>3))))[:]) << (uint(pos) & 7)

		k := bits.Len32((history>>9)+3) - 1
		if k > limit {
			k = limit
		}
		decay := history - ((history * riceMult) >> 9)
		ones := bits.LeadingZeros64(^w)

		var x uint32
		if ones > 8 {
			x = uint32((w << 9) >> (uint(64-bps) & 63))
			pos += 9 + bps
		} else {
			prefix := ones + 1
			// Also exact for k == 1: suffix is 0 or 1 so suffix > 1 is false,
			// x = (ones<<1)-ones = ones, and pos += prefix + 1 - 1 = prefix.
			suffix := uint32((w << (uint(prefix) & 63)) >> (uint(64-k) & 63))
			x = (uint32(ones) << (uint(k) & 31)) - uint32(ones)
			if suffix > 1 {
				x += suffix - 1
				pos += prefix + k
			} else {
				pos += prefix + k - 1
			}
		}

		if x > 0xffff {
			history = 0xffff
		} else {
			history = decay + x*riceMult
		}
		if history < 128 && rem > 1 {
			return pos, rem, history, true
		}
		rem--
	}
	return pos, rem, history, false
}

func skipALACRiceFast(buf []byte, pos, totalBits, samples, bps int, riceHistoryMultiplier uint32, params *ALACParams) (int, error) {
	history := uint32(params.RiceInitialHistory)
	signModifier := uint32(0)
	limit := int(params.RiceLimit)
	fastBitLimit := (len(buf) - 8) * 8

	i := 0
	if fastBitLimit >= 0 && limit < 32 {
		basePtr := unsafe.Pointer(unsafe.SliceData(buf))
		for i < samples && pos <= fastBitLimit {
			var zeroRun bool
			if signModifier != 0 {
				// Peel the single sample with signModifier == 1 immediately
				// following a zero-run so skipALACRiceHot never carries it.
				k := bits.Len32((history>>9)+3) - 1
				if k > limit {
					k = limit
				}
				x, nextPos, err := decodeALACScalarExact(buf, pos, totalBits, k, bps)
				if err != nil {
					return 0, err
				}
				pos = nextPos
				x += signModifier
				signModifier = 0
				if x > 0xffff {
					history = 0xffff
				} else {
					history = history + x*riceHistoryMultiplier - ((history * riceHistoryMultiplier) >> 9)
				}
				zeroRun = history < 128 && i+1 < samples
				if !zeroRun {
					i++
					continue
				}
			} else {
				var rem int
				pos, rem, history, zeroRun = skipALACRiceHot(
					basePtr, pos, fastBitLimit, samples-i, bps, limit,
					history, riceHistoryMultiplier,
				)
				i = samples - rem
				if !zeroRun {
					break
				}
			}
			// Zero-run handling (history < 128 && i+1 < samples).
			var hLog int
			if history != 0 {
				hLog = bits.Len32(history) - 1
			}
			k2 := 7 - hLog + int((history+16)>>6)
			if k2 > limit {
				k2 = limit
			}
			blockSize, nextPos, err := decodeALACScalarExact(buf, pos, totalBits, k2, 16)
			if err != nil {
				return 0, err
			}
			pos = nextPos
			if blockSize > 0 {
				if int(blockSize) >= samples-i {
					blockSize = uint32(samples - i - 1)
				}
				i += int(blockSize)
			}
			if blockSize <= 0xffff {
				signModifier = 1
			}
			history = 0
			i++
		}
	}

	for i < samples {
		k := bits.Len32((history>>9)+3) - 1
		if k > limit {
			k = limit
		}
		x, nextPos, err := decodeALACScalarExact(buf, pos, totalBits, k, bps)
		if err != nil {
			return 0, err
		}
		pos = nextPos
		x += signModifier
		signModifier = 0
		if x > 0xffff {
			history = 0xffff
		} else {
			history = history + x*riceHistoryMultiplier - ((history * riceHistoryMultiplier) >> 9)
		}
		if history < 128 && i+1 < samples {
			var hLog int
			if history != 0 {
				hLog = bits.Len32(history) - 1
			}
			k2 := 7 - hLog + int((history+16)>>6)
			if k2 > limit {
				k2 = limit
			}
			blockSize, nextPos, err := decodeALACScalarExact(buf, pos, totalBits, k2, 16)
			if err != nil {
				return 0, err
			}
			pos = nextPos
			if blockSize > 0 {
				if int(blockSize) >= samples-i {
					blockSize = uint32(samples - i - 1)
				}
				i += int(blockSize)
			}
			if blockSize <= 0xffff {
				signModifier = 1
			}
			history = 0
		}
		i++
	}
	return pos, nil
}

func decodeALACScalarExact(buf []byte, pos, totalBits, k, bps int) (uint32, int, error) {
	left := totalBits - pos
	byteIdx := pos >> 3
	var v uint64
	if byteIdx+8 <= len(buf) {
		v = binary.BigEndian.Uint64(buf[byteIdx:])
	} else {
		rem := len(buf) - byteIdx
		for j := 0; j < rem; j++ {
			v |= uint64(buf[byteIdx+j]) << uint(56-j*8)
		}
	}
	w := v << (uint(pos) & 7)
	ones := bits.LeadingZeros64(^w)
	if ones > 8 {
		if left < 9+bps {
			return 0, pos, errALACBitEOF
		}
		p2 := pos + 9
		i2 := p2 >> 3
		var v2 uint64
		if i2+8 <= len(buf) {
			v2 = binary.BigEndian.Uint64(buf[i2:])
		} else {
			rem := len(buf) - i2
			for j := 0; j < rem; j++ {
				v2 |= uint64(buf[i2+j]) << uint(56-j*8)
			}
		}
		val := uint32((v2 << (uint(p2) & 7)) >> (uint(64-bps) & 63))
		return val, p2 + bps, nil
	}
	prefix := ones + 1
	if prefix > left {
		return 0, pos, errALACBitEOF
	}
	x := uint32(ones)
	if k == 1 {
		return x, pos + prefix, nil
	}
	if k < 1 || k > 32 || prefix+k > left {
		return 0, pos, errALACBitEOF
	}
	suffix := uint32((w << (uint(prefix) & 63)) >> (uint(64-k) & 63))
	x = (x << (uint(k) & 31)) - x
	if suffix > 1 {
		x += suffix - 1
		return x, pos + prefix + k, nil
	}
	return x, pos + prefix + k - 1, nil
}

func findALACBodyEndBitSlow(packet []byte, params *ALACParams) int {
	bodyEnd, _ := findALACBodyEndSlow(packet, params)
	return bodyEnd
}

func findALACBodyEndSlow(packet []byte, params *ALACParams) (int, bool) {
	reader := newALACBitReader(packet)
	channelsUsed := 0
	lastEnd := -1
	isEscape := false
	for reader.left() >= 3 {
		channels, isEnd, elemEscape, err := scanALACElement(reader, params)
		if err != nil {
			return -1, false
		}
		if isEnd {
			return reader.pos, isEscape
		}
		isEscape = isEscape || elemEscape
		lastEnd = reader.pos
		channelsUsed += channels
		if channelsUsed >= int(params.Channels) {
			return lastEnd, isEscape
		}
	}
	return lastEnd, isEscape
}

func scanALACElement(reader *alacBitReader, params *ALACParams) (int, bool, bool, error) {
	elem, err := reader.read(3)
	if err != nil {
		return 0, false, false, err
	}
	if elem == 7 {
		return 0, true, false, nil
	}
	if elem > 1 && elem != 3 {
		return 0, false, false, fmt.Errorf("mp4: unsupported ALAC element tag %d", elem)
	}

	channels := 1
	if elem == 1 {
		channels = 2
	}
	if err := reader.skip(16); err != nil {
		return 0, false, false, err
	}
	hasSize, err := reader.read(1)
	if err != nil {
		return 0, false, false, err
	}
	extraBitsRaw, err := reader.read(2)
	if err != nil {
		return 0, false, false, err
	}
	extraBits := int(extraBitsRaw) << 3
	bps := int(params.SampleSize) - extraBits + channels - 1
	if bps < 1 || bps > 32 {
		return 0, false, false, fmt.Errorf("mp4: bad ALAC bits-per-sample %d", bps)
	}
	notCompressed, err := reader.read(1)
	if err != nil {
		return 0, false, false, err
	}
	outputSamples := params.MaxSamplesPerFrame
	if hasSize != 0 {
		outputSamples, err = reader.read(32)
		if err != nil {
			return 0, false, false, err
		}
	}
	if outputSamples == 0 || outputSamples > params.MaxSamplesPerFrame {
		return 0, false, false, fmt.Errorf("mp4: bad ALAC output samples %d", outputSamples)
	}

	if notCompressed != 0 {
		need := int(outputSamples) * channels * int(params.SampleSize)
		if reader.left() < need {
			return 0, false, true, errALACBitEOF
		}
		return channels, false, true, reader.skip(need)
	}

	if _, err := reader.read(8); err != nil {
		return 0, false, false, err
	}
	if _, err := reader.read(8); err != nil {
		return 0, false, false, err
	}
	var riceHistoryMultipliers [2]uint32
	for channel := 0; channel < channels; channel++ {
		if _, err := reader.read(4); err != nil {
			return 0, false, false, err
		}
		lpcQuant, err := reader.read(4)
		if err != nil {
			return 0, false, false, err
		}
		riceHistoryMultiplier, err := reader.read(3)
		if err != nil {
			return 0, false, false, err
		}
		lpcOrder, err := reader.read(5)
		if err != nil {
			return 0, false, false, err
		}
		if lpcQuant == 0 || lpcOrder >= params.MaxSamplesPerFrame {
			return 0, false, false, errors.New("mp4: bad ALAC LPC header")
		}
		for i := uint32(0); i < lpcOrder; i++ {
			if _, err := reader.readSigned(16); err != nil {
				return 0, false, false, err
			}
		}
		riceHistoryMultipliers[channel] = riceHistoryMultiplier
	}
	if extraBits != 0 {
		need := int(outputSamples) * channels * extraBits
		if reader.left() < need {
			return 0, false, false, errALACBitEOF
		}
		if err := reader.skip(need); err != nil {
			return 0, false, false, err
		}
	}
	for channel := 0; channel < channels; channel++ {
		riceHistoryMultiplier := (riceHistoryMultipliers[channel] * uint32(params.RiceHistoryMult)) / 4
		if err := skipALACRice(reader, int(outputSamples), bps, riceHistoryMultiplier, params); err != nil {
			return 0, false, false, err
		}
	}
	return channels, false, false, nil
}

func skipALACRice(reader *alacBitReader, samples, bps int, riceHistoryMultiplier uint32, params *ALACParams) error {
	history := uint32(params.RiceInitialHistory)
	signModifier := uint32(0)
	limit := int(params.RiceLimit)
	maxIterations := samples*4 + 100
	iterations := 0
	for i := 0; i < samples; {
		iterations++
		if iterations > maxIterations {
			return errors.New("mp4: ALAC rice runaway")
		}
		k := alacLog2((history >> 9) + 3)
		if k > limit {
			k = limit
		}
		x, err := decodeALACScalar(reader, k, bps)
		if err != nil {
			return err
		}
		x += signModifier
		signModifier = 0
		if x > 0xffff {
			history = 0xffff
		} else {
			history = history + x*riceHistoryMultiplier - ((history * riceHistoryMultiplier) >> 9)
		}
		if history < 128 && i+1 < samples {
			k2 := 7 - alacLog2(history) + int((history+16)>>6)
			if k2 > limit {
				k2 = limit
			}
			blockSize, err := decodeALACScalar(reader, k2, 16)
			if err != nil {
				return err
			}
			if blockSize > 0 {
				if int(blockSize) >= samples-i {
					blockSize = uint32(samples - i - 1)
				}
				i += int(blockSize)
			}
			if blockSize <= 0xffff {
				signModifier = 1
			}
			history = 0
		}
		i++
	}
	return nil
}

func decodeALACScalar(reader *alacBitReader, k int, bps int) (uint32, error) {
	w := reader.window()
	left := reader.left()
	ones := bits.LeadingZeros64(^w)
	if ones > 8 {
		if left < 9 {
			return 0, errALACBitEOF
		}
		reader.pos += 9
		return reader.read(bps)
	}
	prefix := ones + 1
	if prefix > left {
		return 0, errALACBitEOF
	}
	x := uint32(ones)
	if k == 1 {
		reader.pos += prefix
		return x, nil
	}
	if k < 1 || k > 32 || prefix+k > left {
		return 0, errALACBitEOF
	}
	suffix := uint32((w << uint(prefix)) >> uint(64-k))
	x = (x << uint(k)) - x
	if suffix > 1 {
		x += suffix - 1
		reader.pos += prefix + k
	} else {
		reader.pos += prefix + k - 1
	}
	return x, nil
}

func alacLog2(x uint32) int {
	if x == 0 {
		return 0
	}
	return bits.Len32(x) - 1
}

func patchALACTerminator(data []byte, offset int64, size int, bodyEndBit int) bool {
	totalBits := size * 8
	if bodyEndBit < 0 || bodyEndBit+3 > totalBits {
		return false
	}
	for i := 0; i < 3; i++ {
		bitPosition := bodyEndBit + i
		byteIndex := offset + int64(bitPosition/8)
		data[byteIndex] |= 1 << uint(7-(bitPosition&7))
	}
	padStart := bodyEndBit + 3
	byteIndex := offset + int64(padStart/8)
	bitInByte := padStart & 7
	if bitInByte != 0 {
		data[byteIndex] &= byte(0xff << uint(8-bitInByte))
		byteIndex++
	}
	for i := byteIndex; i < offset+int64(size); i++ {
		data[i] = 0
	}
	return true
}

func findALACRepairTracks(data []byte) ([]alacTrackData, error) {
	sound, err := findSoundTracks(data)
	if err != nil {
		return nil, err
	}
	var tracks []alacTrackData
	for _, track := range sound {
		if track.format != "alac" {
			continue
		}
		params, err := extractALACParams(data, track.entry)
		if err != nil {
			return nil, err
		}
		locs, err := readSampleLocations(data, track.stbl)
		if err != nil {
			return nil, err
		}
		tracks = append(tracks, alacTrackData{params: params, locs: locs})
	}
	return tracks, nil
}

type soundTrack struct {
	format string
	stbl   mp4Atom
	entry  mp4Atom
}

func findSoundTracks(data []byte) ([]soundTrack, error) {
	moov, ok := findMP4Child(data, 0, len(data), "moov")
	if !ok {
		return nil, errors.New("mp4: no moov atom")
	}
	var tracks []soundTrack
	for _, trak := range findMP4Children(data, moov.bodyOff, moov.endOff, "trak") {
		mdia, ok := findMP4Child(data, trak.bodyOff, trak.endOff, "mdia")
		if !ok {
			continue
		}
		hdlr, ok := findMP4Child(data, mdia.bodyOff, mdia.endOff, "hdlr")
		if !ok || hdlr.endOff-hdlr.bodyOff < 12 || string(data[hdlr.bodyOff+8:hdlr.bodyOff+12]) != "soun" {
			continue
		}
		minf, ok := findMP4Child(data, mdia.bodyOff, mdia.endOff, "minf")
		if !ok {
			continue
		}
		stbl, ok := findMP4Child(data, minf.bodyOff, minf.endOff, "stbl")
		if !ok {
			continue
		}
		stsd, ok := findMP4Child(data, stbl.bodyOff, stbl.endOff, "stsd")
		if !ok || stsd.endOff-stsd.bodyOff < 16 {
			continue
		}
		entryCount := binary.BigEndian.Uint32(data[stsd.bodyOff+4 : stsd.bodyOff+8])
		if entryCount == 0 {
			continue
		}
		entryStart := stsd.bodyOff + 8
		entrySize := int(binary.BigEndian.Uint32(data[entryStart : entryStart+4]))
		if entrySize < 8 || entryStart+entrySize > stsd.endOff {
			continue
		}
		tracks = append(tracks, soundTrack{
			format: string(data[entryStart+4 : entryStart+8]),
			stbl:   stbl,
			entry:  mp4Atom{bodyOff: entryStart + 8, endOff: entryStart + entrySize},
		})
	}
	return tracks, nil
}

func extractALACParams(data []byte, sampleEntry mp4Atom) (ALACParams, error) {
	childStart := sampleEntry.bodyOff + 28
	if childStart > sampleEntry.endOff {
		return ALACParams{}, errors.New("mp4: ALAC sample entry too short")
	}
	if cfg, ok := findMP4Child(data, childStart, sampleEntry.endOff, "alac"); ok {
		return parseALACCookie(data, cfg)
	}
	if wave, ok := findMP4Child(data, childStart, sampleEntry.endOff, "wave"); ok {
		if cfg, ok := findMP4Child(data, wave.bodyOff, wave.endOff, "alac"); ok {
			return parseALACCookie(data, cfg)
		}
	}
	return ALACParams{}, errors.New("mp4: missing ALAC config atom")
}

func parseALACCookie(data []byte, cfg mp4Atom) (ALACParams, error) {
	if cfg.endOff-cfg.bodyOff < 24 {
		return ALACParams{}, errors.New("mp4: ALAC config atom too short")
	}
	cookie := data[cfg.bodyOff:cfg.endOff]
	params := ALACParams{
		MaxSamplesPerFrame: binary.BigEndian.Uint32(cookie[4:8]),
		SampleSize:         cookie[9],
		RiceHistoryMult:    cookie[10],
		RiceInitialHistory: cookie[11],
		RiceLimit:          cookie[12],
		Channels:           cookie[13],
	}
	if params.MaxSamplesPerFrame == 0 || params.SampleSize == 0 || params.Channels == 0 {
		return ALACParams{}, errors.New("mp4: invalid ALAC config atom")
	}
	return params, nil
}

func readSampleLocations(data []byte, stbl mp4Atom) ([]SampleLocation, error) {
	stsz, ok := findMP4Child(data, stbl.bodyOff, stbl.endOff, "stsz")
	if !ok {
		return nil, errors.New("stsz atom missing")
	}
	stsc, ok := findMP4Child(data, stbl.bodyOff, stbl.endOff, "stsc")
	if !ok {
		return nil, errors.New("stsc atom missing")
	}
	stco, ok := findMP4Child(data, stbl.bodyOff, stbl.endOff, "stco")
	is64 := false
	if !ok {
		stco, ok = findMP4Child(data, stbl.bodyOff, stbl.endOff, "co64")
		if !ok {
			return nil, errors.New("stco/co64 atom missing")
		}
		is64 = true
	}

	if stsz.endOff-stsz.bodyOff < 12 {
		return nil, errors.New("stsz atom too short")
	}
	defaultSize := binary.BigEndian.Uint32(data[stsz.bodyOff+4 : stsz.bodyOff+8])
	sampleCount := int(binary.BigEndian.Uint32(data[stsz.bodyOff+8 : stsz.bodyOff+12]))
	sizes := make([]uint32, sampleCount)
	if defaultSize == 0 {
		if stsz.endOff-stsz.bodyOff < 12+sampleCount*4 {
			return nil, errors.New("stsz sample table truncated")
		}
		for i := 0; i < sampleCount; i++ {
			sizes[i] = binary.BigEndian.Uint32(data[stsz.bodyOff+12+i*4 : stsz.bodyOff+16+i*4])
		}
	} else {
		for i := range sizes {
			sizes[i] = defaultSize
		}
	}

	if stco.endOff-stco.bodyOff < 8 {
		return nil, errors.New("chunk offset atom too short")
	}
	chunkCount := int(binary.BigEndian.Uint32(data[stco.bodyOff+4 : stco.bodyOff+8]))
	chunkOffsets := make([]int64, chunkCount)
	pos := stco.bodyOff + 8
	entrySize := 4
	if is64 {
		entrySize = 8
	}
	if stco.endOff-pos < chunkCount*entrySize {
		return nil, errors.New("chunk offset table truncated")
	}
	for i := 0; i < chunkCount; i++ {
		if is64 {
			chunkOffsets[i] = int64(binary.BigEndian.Uint64(data[pos : pos+8]))
		} else {
			chunkOffsets[i] = int64(binary.BigEndian.Uint32(data[pos : pos+4]))
		}
		pos += entrySize
	}

	if stsc.endOff-stsc.bodyOff < 8 {
		return nil, errors.New("stsc atom too short")
	}
	runCount := int(binary.BigEndian.Uint32(data[stsc.bodyOff+4 : stsc.bodyOff+8]))
	if stsc.endOff-stsc.bodyOff < 8+runCount*12 {
		return nil, errors.New("stsc table truncated")
	}
	type stscRun struct {
		firstChunk      uint32
		samplesPerChunk uint32
	}
	runs := make([]stscRun, runCount)
	pos = stsc.bodyOff + 8
	for i := 0; i < runCount; i++ {
		runs[i] = stscRun{
			firstChunk:      binary.BigEndian.Uint32(data[pos : pos+4]),
			samplesPerChunk: binary.BigEndian.Uint32(data[pos+4 : pos+8]),
		}
		pos += 12
	}

	samplesPerChunk := make([]uint32, len(chunkOffsets))
	for i, run := range runs {
		nextFirstChunk := uint32(len(chunkOffsets)) + 1
		if i+1 < len(runs) {
			nextFirstChunk = runs[i+1].firstChunk
		}
		for chunk := run.firstChunk; chunk < nextFirstChunk && int(chunk-1) < len(samplesPerChunk); chunk++ {
			if chunk > 0 {
				samplesPerChunk[chunk-1] = run.samplesPerChunk
			}
		}
	}
	if len(runs) > 0 {
		for i := range samplesPerChunk {
			if samplesPerChunk[i] == 0 {
				samplesPerChunk[i] = runs[len(runs)-1].samplesPerChunk
			}
		}
	}

	locs := make([]SampleLocation, 0, len(sizes))
	sampleIndex := 0
	for chunkIndex, chunkOffset := range chunkOffsets {
		currentOffset := chunkOffset
		for i := 0; i < int(samplesPerChunk[chunkIndex]) && sampleIndex < len(sizes); i++ {
			size := int(sizes[sampleIndex])
			locs = append(locs, SampleLocation{Offset: currentOffset, Size: size})
			currentOffset += int64(size)
			sampleIndex++
		}
		if sampleIndex >= len(sizes) {
			break
		}
	}
	return locs, nil
}

type boxRange struct {
	start, body, end int64
}

func topLevelBoxes(r io.ReaderAt, size int64) (boxRange, []boxRange, error) {
	var moov boxRange
	foundMoov := false
	var mdats []boxRange
	var header [16]byte
	for pos := int64(0); pos < size; {
		if size-pos < 8 {
			return moov, nil, fmt.Errorf("mp4: %d stray bytes at end of file", size-pos)
		}
		if _, err := r.ReadAt(header[:8], pos); err != nil {
			return moov, nil, fmt.Errorf("mp4: read box header at %d: %w", pos, err)
		}
		boxSize := int64(binary.BigEndian.Uint32(header[:4]))
		typ := string(header[4:8])
		headerSize := int64(8)
		switch boxSize {
		case 1:
			if size-pos < 16 {
				return moov, nil, fmt.Errorf("mp4: box %q at %d is cut short", typ, pos)
			}
			if _, err := r.ReadAt(header[8:16], pos+8); err != nil {
				return moov, nil, fmt.Errorf("mp4: read box header at %d: %w", pos, err)
			}
			large := binary.BigEndian.Uint64(header[8:16])
			if large > uint64(size) {
				return moov, nil, fmt.Errorf("mp4: box %q at %d runs past the end of the file", typ, pos)
			}
			boxSize, headerSize = int64(large), 16
		case 0:
			boxSize = size - pos
		}
		if boxSize < headerSize {
			return moov, nil, fmt.Errorf("mp4: box %q at %d has invalid size %d", typ, pos, boxSize)
		}
		if boxSize > size-pos {
			return moov, nil, fmt.Errorf("mp4: box %q at %d runs past the end of the file", typ, pos)
		}
		box := boxRange{start: pos, body: pos + headerSize, end: pos + boxSize}
		switch typ {
		case "moov":
			moov, foundMoov = box, true
		case "mdat":
			mdats = append(mdats, box)
		}
		pos += boxSize
	}
	if !foundMoov {
		return moov, nil, errors.New("mp4: no moov box")
	}
	return moov, mdats, nil
}

func insideBox(boxes []boxRange, loc SampleLocation) bool {
	end := loc.Offset + int64(loc.Size)
	for _, box := range boxes {
		if loc.Offset >= box.body && end <= box.end {
			return true
		}
	}
	return false
}

func stszSampleCount(data []byte, stbl mp4Atom) (int, error) {
	stsz, ok := findMP4Child(data, stbl.bodyOff, stbl.endOff, "stsz")
	if !ok || stsz.endOff-stsz.bodyOff < 12 {
		return 0, errors.New("stsz atom missing or too short")
	}
	return int(binary.BigEndian.Uint32(data[stsz.bodyOff+8 : stsz.bodyOff+12])), nil
}

type sampleWindow struct {
	r     io.ReaderAt
	size  int64
	buf   []byte
	start int64
}

func (w *sampleWindow) read(loc SampleLocation) ([]byte, error) {
	end := loc.Offset + int64(loc.Size)
	if loc.Offset >= w.start && end <= w.start+int64(len(w.buf)) {
		return w.buf[loc.Offset-w.start : end-w.start], nil
	}
	length := int64(max(quickReadWindow, loc.Size))
	length = min(length, w.size-loc.Offset)
	if length < int64(loc.Size) {
		return nil, io.ErrUnexpectedEOF
	}
	if int64(cap(w.buf)) < length {
		w.buf = make([]byte, length)
	}
	w.buf = w.buf[:length]
	if _, err := w.r.ReadAt(w.buf, loc.Offset); err != nil {
		w.buf = w.buf[:0]
		return nil, err
	}
	w.start = loc.Offset
	return w.buf[:loc.Size], nil
}

func findMP4Child(data []byte, start, end int, typ string) (mp4Atom, bool) {
	children := findMP4Children(data, start, end, typ)
	if len(children) == 0 {
		return mp4Atom{}, false
	}
	return children[0], true
}

func findMP4Children(data []byte, start, end int, typ string) []mp4Atom {
	if start < 0 || end > len(data) || start > end {
		return nil
	}
	var out []mp4Atom
	for pos := start; pos <= end-8; {
		size := int(binary.BigEndian.Uint32(data[pos : pos+4]))
		headerSize := 8
		if size == 1 {
			if pos+16 > end {
				return out
			}
			size64 := binary.BigEndian.Uint64(data[pos+8 : pos+16])
			if size64 > uint64(int(^uint(0)>>1)) {
				return out
			}
			size = int(size64)
			headerSize = 16
		} else if size == 0 {
			size = end - pos
		}
		if size < headerSize || pos+size > end {
			return out
		}
		if string(data[pos+4:pos+8]) == typ {
			out = append(out, mp4Atom{bodyOff: pos + headerSize, endOff: pos + size})
		}
		pos += size
	}
	return out
}
