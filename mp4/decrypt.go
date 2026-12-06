package mp4

import (
	"bufio"
	"bytes"
	"context"
	"crypto/aes"
	"crypto/cipher"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"math"
	"runtime"
	"sync"
	"time"

	mp4ff "github.com/Eyevinn/mp4ff/mp4"
)

// ErrPlausibilityFailed is returned by [DecryptStream] when decrypted samples
// fail [StreamOptions.Check] even after requesting a fresh key.
var ErrPlausibilityFailed = errors.New("mp4: decrypted samples failed plausibility check")

// Pooled bufio readers/writers and payload buffers avoid per-stream heap churn.
const (
	streamBufSize               = 256 << 10
	maxPooledSlabBytes          = 4 << 20
	maxPooledBackupSlabBytes    = 256 << 10
	maxMetaBoxBytes             = 16 << 20
	defaultMaxFragmentMdatBytes = 512 << 20
)

var (
	bufioReaderPool = sync.Pool{
		New: func() any { return bufio.NewReaderSize(nil, streamBufSize) },
	}
	bufioWriterPool = sync.Pool{
		New: func() any { return bufio.NewWriterSize(nil, streamBufSize) },
	}
	payloadSlabPool = sync.Pool{}
	backupSlabPool  = sync.Pool{}
)

func acquirePayloadSlab() []byte {
	if p, ok := payloadSlabPool.Get().(*[]byte); ok {
		return (*p)[:0]
	}
	return nil
}

func releasePayloadSlab(b []byte) {
	if cap(b) > 0 && cap(b) <= maxPooledSlabBytes {
		b = b[:0]
		payloadSlabPool.Put(&b)
	}
}

func growPayloadSlab(buf []byte, payload uint64) []byte {
	need := int(payload)
	if cap(buf) >= need {
		return buf[:need]
	}
	// Allocate with 25% headroom so VBR ALAC fragments that fluctuate slightly
	// in byte size reuse the same backing array for the entire track.
	newCap := need + need/4
	if newCap < streamBufSize {
		newCap = streamBufSize
	}
	if need <= maxPooledSlabBytes && newCap > maxPooledSlabBytes {
		newCap = maxPooledSlabBytes
	}
	return make([]byte, need, newCap)
}

func acquireBackupSlab(size int) []byte {
	if p, ok := backupSlabPool.Get().(*[]byte); ok {
		b := *p
		if cap(b) >= size {
			return b[:size]
		}
	}
	allocCap := max(size, 64<<10)
	return make([]byte, size, allocCap)
}

func releaseBackupSlab(b []byte) {
	if cap(b) > 0 && cap(b) <= maxPooledBackupSlabBytes {
		b = b[:0]
		backupSlabPool.Put(&b)
	}
}

func acquireBufioReader(r io.Reader) (*bufio.Reader, func()) {
	if br, ok := r.(*bufio.Reader); ok && br.Size() >= 64<<10 {
		return br, func() {}
	}
	br := bufioReaderPool.Get().(*bufio.Reader)
	br.Reset(r)
	return br, func() {
		br.Reset(nil)
		bufioReaderPool.Put(br)
	}
}

func acquireBufioWriter(w io.Writer) (*bufio.Writer, func()) {
	bw := bufioWriterPool.Get().(*bufio.Writer)
	bw.Reset(w)
	return bw, func() {
		bw.Reset(nil)
		bufioWriterPool.Put(bw)
	}
}

// fastPathDecrypter is optionally implemented by hardware-accelerated
// SampleDecrypters (such as AES-NI/VAES/ARMv8-Crypto FairPlay and CENC).
// For fast decrypters, small batches run inline without goroutine fan-out.
type fastPathDecrypter interface {
	FastPath() bool
}

const fastParallelMinBytes = 1 << 20

// SampleEncryption carries the per-sample encryption parameters from a
// fragment's senc box (or tenc constant IV fallback). FairPlay CBCS decrypters
// ignore it; Widevine CENC decrypters use IV and SubSamples.
type SampleEncryption struct {
	IV         []byte
	SubSamples []mp4ff.SubSamplePattern
}

// SampleDecrypter decrypts a single MP4 media sample in place.
// Implementations must be safe for concurrent use by multiple goroutines.
type SampleDecrypter interface {
	DecryptSample(sample []byte, enc SampleEncryption) error
}

// SampleDecrypterFunc adapts a function into a [SampleDecrypter].
type SampleDecrypterFunc func(sample []byte, enc SampleEncryption) error

// DecryptSample calls f(sample, enc).
func (f SampleDecrypterFunc) DecryptSample(sample []byte, enc SampleEncryption) error {
	return f(sample, enc)
}

// KeySource resolves the [SampleDecrypter] for a 1-based MP4 sample
// description index. When fresh is true, the previously returned decrypter
// produced implausible output and the caller should bypass/invalidate any
// cached key and fetch a fresh one.
type KeySource func(descIndex int, fresh bool) (SampleDecrypter, error)

// CENCDecrypter decrypts ISO/IEC 23001-7 CENC (AES-CTR) samples in place
// using only Go's standard crypto packages, supporting both full-sample and
// subsample encryption with 8-byte or 16-byte IVs.
type CENCDecrypter struct {
	block     cipher.Block
	defaultIV []byte
}

// FastPath reports that CENCDecrypter uses hardware-accelerated AES-CTR.
func (d *CENCDecrypter) FastPath() bool { return true }

// NewCENCDecrypter creates a CENC AES-CTR [SampleDecrypter] for key (typically
// a 16-byte Widevine content key).
func NewCENCDecrypter(key []byte) (*CENCDecrypter, error) {
	block, err := aes.NewCipher(key)
	if err != nil {
		return nil, fmt.Errorf("mp4: cenc key: %w", err)
	}
	return &CENCDecrypter{block: block}, nil
}

// NewCENCDecrypterWithDefaultIV creates a CENC AES-CTR [SampleDecrypter] that
// falls back to defaultIV when a sample has no per-sample IV in senc.
func NewCENCDecrypterWithDefaultIV(key, defaultIV []byte) (*CENCDecrypter, error) {
	if len(defaultIV) > aes.BlockSize {
		return nil, fmt.Errorf("mp4: cenc default IV too long (%d bytes)", len(defaultIV))
	}
	d, err := NewCENCDecrypter(key)
	if err != nil {
		return nil, err
	}
	if len(defaultIV) > 0 {
		d.defaultIV = bytes.Clone(defaultIV)
	}
	return d, nil
}

// DecryptSample decrypts sample in place using AES-CTR with enc.IV (or the
// configured default IV) and optional subsample clear/protected ranges.
func (d *CENCDecrypter) DecryptSample(sample []byte, enc SampleEncryption) error {
	ivSrc := enc.IV
	if len(ivSrc) == 0 {
		ivSrc = d.defaultIV
	}
	if len(ivSrc) == 0 {
		return errors.New("mp4: cenc sample missing IV")
	}
	if len(ivSrc) > aes.BlockSize {
		return fmt.Errorf("mp4: cenc IV too long (%d bytes)", len(ivSrc))
	}
	var iv [aes.BlockSize]byte
	copy(iv[:], ivSrc)
	stream := cipher.NewCTR(d.block, iv[:])
	if len(enc.SubSamples) == 0 {
		stream.XORKeyStream(sample, sample)
		return nil
	}
	at := 0
	for _, sub := range enc.SubSamples {
		at += int(sub.BytesOfClearData)
		end := at + int(sub.BytesOfProtectedData)
		if at < 0 || end < at || end > len(sample) {
			return fmt.Errorf("mp4: cenc subsample exceeds sample length (%d > %d)", end, len(sample))
		}
		if end > at {
			stream.XORKeyStream(sample[at:end], sample[at:end])
		}
		at = end
	}
	return nil
}

// FairPlayDecrypter adapts a FairPlay sample decrypter (such as
// *fairplay.Template or wrapper.SampleDecrypter) to [SampleDecrypter].
type FairPlayDecrypter struct {
	dec      interface{ DecryptSample([]byte) }
	fastPath bool
}

// FastPath reports whether the wrapped FairPlay decrypter runs on the verified
// hardware AES-128-CBC fast path.
func (d *FairPlayDecrypter) FastPath() bool { return d.fastPath }

// NewFairPlayDecrypter wraps dec as a [SampleDecrypter].
func NewFairPlayDecrypter(dec interface{ DecryptSample([]byte) }) (*FairPlayDecrypter, error) {
	if dec == nil {
		return nil, errors.New("mp4: nil FairPlay decrypter")
	}
	fp := false
	if f, ok := dec.(fastPathDecrypter); ok {
		fp = f.FastPath()
	}
	return &FairPlayDecrypter{dec: dec, fastPath: fp}, nil
}

// DecryptSample decrypts sample in place using the FairPlay template.
func (d *FairPlayDecrypter) DecryptSample(sample []byte, _ SampleEncryption) error {
	d.dec.DecryptSample(sample)
	return nil
}

// OutputMode selects how [DecryptStream] emits decrypted MP4 fragments.
type OutputMode int

const (
	// OutputPassthrough preserves the input fragment boundaries, stripping
	// encryption boxes (senc/saiz/saio/pssh) and adjusting trun.data_offset.
	// Ideal for piping straight into ffmpeg for progressive M4A remuxing.
	OutputPassthrough OutputMode = iota
	// OutputRefragment splits incoming fragments into fixed-duration chunks
	// (default 1s) as samples stream from mdat, flushing each chunk immediately
	// for low-latency playback and seeking.
	OutputRefragment
)

// StreamOptions controls [DecryptStream] behavior.
type StreamOptions struct {
	// Mode selects OutputPassthrough (default) or OutputRefragment.
	Mode OutputMode
	// FragmentDuration sets the target chunk duration in OutputRefragment mode.
	// Values <= 0 default to 1 second.
	FragmentDuration time.Duration
	// DurationSeconds, when > 0, patches mdhd/mvhd/tkhd durations in the init
	// segment.
	DurationSeconds float64
	// PrimingSamples, when > 0, adds an edts/elst box skipping leading priming
	// samples (e.g. [AACPrimingSamples]).
	PrimingSamples uint64
	// Check, when non-nil, verifies the first decrypted batch for each sample
	// description index. If Check returns false, DecryptStream restores the
	// ciphertext, calls keyOf(descIndex, true), re-decrypts, and fails with
	// [ErrPlausibilityFailed] if Check still returns false.
	Check func(samples [][]byte) bool
	// OnFlush is invoked after writing the init segment and after each output
	// fragment (useful for http.Flusher in streaming proxies).
	OnFlush func()
	// OnProgress is invoked with the cumulative input byte offset consumed so
	// far after each processed input fragment.
	OnProgress func(consumed uint64)
	// Workers bounds parallel sample decryption per batch. Values <= 0 default
	// to min(runtime.NumCPU(), 4).
	Workers int
}

// DecryptStream reads an encrypted fragmented MP4 from r and writes a clean,
// decrypted fragmented MP4 to w one fragment (or re-fragmented chunk) at a
// time without buffering the whole track in memory. Both FairPlay CBCS and
// Widevine CENC (AES-128-CTR with subsamples) are supported.
func DecryptStream(ctx context.Context, r io.Reader, w io.Writer, keyOf KeySource, opts StreamOptions) error {
	if ctx == nil {
		ctx = context.Background()
	}
	if keyOf == nil {
		return errors.New("mp4: nil KeySource")
	}
	br, releaseReader := acquireBufioReader(r)
	defer releaseReader()

	init, offset, err := ReadInitSegment(br, 0)
	if err != nil {
		return fmt.Errorf("mp4: read init segment: %w", err)
	}
	if init == nil || init.Moov == nil {
		return errors.New("mp4: no moov box in init segment")
	}

	// Capture trex and encryption defaults BEFORE PrepareInit collapses
	// sample entries and strips sinf/tenc.
	encInfo := InspectInitEncryption(init)
	trex := trackTrex(init.Moov, encInfo.TrackID)

	if _, err := PrepareInit(init, InitOptions{
		DurationSeconds: opts.DurationSeconds,
		PrimingSamples:  opts.PrimingSamples,
	}); err != nil {
		return err
	}

	state := &streamDecryptState{
		keyOf:   keyOf,
		check:   opts.Check,
		workers: opts.Workers,
		decs:    make(map[int]SampleDecrypter, 2),
		checked: make(map[int]bool, 2),
	}

	switch opts.Mode {
	case OutputPassthrough:
		return decryptStreamPassthrough(ctx, br, w, init, offset, trex, encInfo, state, opts)
	case OutputRefragment:
		if len(init.Moov.Traks) != 1 {
			return fmt.Errorf("mp4: refragment mode requires 1 track, got %d", len(init.Moov.Traks))
		}
		return decryptStreamRefragment(ctx, br, w, init, offset, trex, encInfo, state, opts)
	default:
		return fmt.Errorf("mp4: unknown OutputMode %d", opts.Mode)
	}
}

type streamDecryptState struct {
	keyOf   KeySource
	check   func([][]byte) bool
	workers int
	decs    map[int]SampleDecrypter
	checked map[int]bool
}

func (s *streamDecryptState) decrypterFor(desc int) (SampleDecrypter, error) {
	if dec, ok := s.decs[desc]; ok {
		return dec, nil
	}
	dec, err := s.keyOf(desc, false)
	if err != nil {
		return nil, err
	}
	if dec == nil {
		return nil, fmt.Errorf("mp4: nil decrypter for sample description %d", desc)
	}
	s.decs[desc] = dec
	return dec, nil
}

func (s *streamDecryptState) decryptBatch(desc int, samples [][]byte, encs []SampleEncryption) error {
	dec, err := s.decrypterFor(desc)
	if err != nil {
		return err
	}
	if s.check == nil || s.checked[desc] {
		return DecryptSamples(dec, samples, encs, s.workers)
	}
	// Back up ciphertext into a single contiguous slice instead of N small clones.
	total := 0
	for _, d := range samples {
		total += len(d)
	}
	backupSlab := make([]byte, total)
	pos := 0
	for _, d := range samples {
		copy(backupSlab[pos:], d)
		pos += len(d)
	}
	if err := DecryptSamples(dec, samples, encs, s.workers); err != nil {
		return err
	}
	if !s.check(samples) {
		fresh, err := s.keyOf(desc, true)
		if err != nil {
			return err
		}
		if fresh == nil {
			return fmt.Errorf("mp4: nil refreshed decrypter for sample description %d", desc)
		}
		pos = 0
		for i := range samples {
			copy(samples[i], backupSlab[pos:pos+len(samples[i])])
			pos += len(samples[i])
		}
		if err := DecryptSamples(fresh, samples, encs, s.workers); err != nil {
			return err
		}
		if !s.check(samples) {
			return fmt.Errorf("%w (sample description %d)", ErrPlausibilityFailed, desc)
		}
		s.decs[desc] = fresh
	}
	s.checked[desc] = true
	return nil
}

// decryptPlausiblePrefix resolves the SampleDecrypter for desc and, on the
// first encrypted fragment for desc when s.check is non-nil, decrypts and
// verifies only the minimal leading sample prefix inspected by
// [PlausibleSamples] (retrying once via keyOf(desc, true) on failure).
// It returns the verified decrypter and the number of leading samples already
// decrypted so callers can fuse decryption of the remaining samples with
// downstream codec verification in one pass.
func (s *streamDecryptState) decryptPlausiblePrefix(desc int, samples [][]byte, encs []SampleEncryption) (SampleDecrypter, int, error) {
	dec, err := s.decrypterFor(desc)
	if err != nil {
		return nil, 0, err
	}
	if s.check == nil || s.checked[desc] || len(samples) == 0 {
		return dec, 0, nil
	}

	prefixEnd := plausiblePrefixEnd(samples)
	prefixSamples := samples[:prefixEnd]
	var prefixEncs []SampleEncryption
	if len(encs) > 0 {
		prefixEncs = encs[:prefixEnd]
	}

	total := 0
	for _, d := range prefixSamples {
		total += len(d)
	}
	backupSlab := acquireBackupSlab(total)
	defer releaseBackupSlab(backupSlab)
	pos := 0
	for _, d := range prefixSamples {
		copy(backupSlab[pos:], d)
		pos += len(d)
	}

	if err := DecryptSamples(dec, prefixSamples, prefixEncs, 1); err != nil {
		return nil, 0, err
	}
	if !s.check(prefixSamples) {
		fresh, err := s.keyOf(desc, true)
		if err != nil {
			return nil, 0, err
		}
		if fresh == nil {
			return nil, 0, fmt.Errorf("mp4: nil refreshed decrypter for sample description %d", desc)
		}
		pos = 0
		for i := range prefixSamples {
			copy(prefixSamples[i], backupSlab[pos:pos+len(prefixSamples[i])])
			pos += len(prefixSamples[i])
		}
		if err := DecryptSamples(fresh, prefixSamples, prefixEncs, 1); err != nil {
			return nil, 0, err
		}
		if !s.check(prefixSamples) {
			return nil, 0, fmt.Errorf("%w (sample description %d)", ErrPlausibilityFailed, desc)
		}
		s.decs[desc] = fresh
		dec = fresh
	}
	s.checked[desc] = true
	return dec, prefixEnd, nil
}

// decodeSmallBox reads and decodes a non-mdat box whose header hdr has already
// been read from br, reusing *scratch across boxes. Boxes larger than
// maxMetaBoxBytes are rejected to guard against malformed headers.
func decodeSmallBox(br *bufio.Reader, hdr mp4ff.BoxHeader, offset uint64, scratch *[]byte) (mp4ff.Box, error) {
	if hdr.Size < uint64(hdr.Hdrlen) {
		return nil, fmt.Errorf("mp4: invalid box %s size %d", hdr.Name, hdr.Size)
	}
	if hdr.Size > maxMetaBoxBytes {
		return nil, fmt.Errorf("mp4: box %s size %d exceeds limit %d", hdr.Name, hdr.Size, maxMetaBoxBytes)
	}
	need := int(hdr.Size)
	buf := *scratch
	if cap(buf) < need {
		buf = make([]byte, need)
		*scratch = buf
	} else {
		buf = buf[:need]
	}
	writeBoxHeader(buf, hdr)
	if _, err := io.ReadFull(br, buf[hdr.Hdrlen:need]); err != nil {
		return nil, err
	}
	return mp4ff.DecodeBox(offset, bytes.NewReader(buf))
}

func decryptStreamPassthrough(
	ctx context.Context,
	br *bufio.Reader,
	w io.Writer,
	init *mp4ff.InitSegment,
	offset uint64,
	trex *mp4ff.TrexBox,
	encInfo InitEncryption,
	state *streamDecryptState,
	opts StreamOptions,
) error {
	bw, releaseWriter := acquireBufioWriter(w)
	defer releaseWriter()

	if err := init.Encode(bw); err != nil {
		return fmt.Errorf("mp4: encode init segment: %w", err)
	}
	if opts.OnFlush != nil {
		if err := bw.Flush(); err != nil {
			return err
		}
		opts.OnFlush()
	}

	var (
		fragCount  int
		moof       *mp4ff.MoofBox
		moofOffset uint64
		moofSize   uint64
		extraBoxes []mp4ff.Box
		boxScratch []byte
		mdatBuf    = acquirePayloadSlab()
		sampleData [][]byte
		encsBuf    []SampleEncryption
		hdrBuf     [16]byte
	)
	defer func() { releasePayloadSlab(mdatBuf) }()

	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		hdr, err := mp4ff.DecodeHeader(br)
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return fmt.Errorf("mp4: read fragment: %w", err)
		}
		if hdr.Size < uint64(hdr.Hdrlen) {
			return fmt.Errorf("mp4: invalid box %s size %d", hdr.Name, hdr.Size)
		}
		payload := hdr.Size - uint64(hdr.Hdrlen)
		switch hdr.Name {
		case "moof":
			box, err := decodeSmallBox(br, hdr, offset, &boxScratch)
			if err != nil {
				return fmt.Errorf("mp4: read fragment: %w", err)
			}
			m, ok := box.(*mp4ff.MoofBox)
			if !ok {
				return fmt.Errorf("mp4: expected moof, got %T", box)
			}
			moof = m
			moofOffset = offset
			moofSize = hdr.Size
			offset += hdr.Size
		case "emsg", "prft":
			box, err := decodeSmallBox(br, hdr, offset, &boxScratch)
			if err != nil {
				return fmt.Errorf("mp4: read fragment: %w", err)
			}
			extraBoxes = append(extraBoxes, box)
			offset += hdr.Size
		case "mdat":
			mdatOffset := offset
			offset += hdr.Size
			if moof == nil {
				return fmt.Errorf("mp4: mdat box without preceding moof (ends @ offset %d)", offset)
			}
			mdatBuf = growPayloadSlab(mdatBuf, payload)
			if _, err := io.ReadFull(br, mdatBuf); err != nil {
				return fmt.Errorf("mp4: read fragment: %w", err)
			}
			if err := parseMoofSenc(moof, encInfo); err != nil {
				return err
			}

			desc := encInfo.DefaultSampleDescIndex
			if len(moof.Trafs) > 0 && moof.Trafs[0].Tfhd != nil && moof.Trafs[0].Tfhd.HasSampleDescriptionIndex() {
				desc = int(moof.Trafs[0].Tfhd.SampleDescriptionIndex)
			}

			fastOK := false
			if len(moof.Trafs) == 1 && mdatOffset == moofOffset+moofSize {
				traf := moof.Trafs[0]
				if traf.Tfhd != nil && !traf.Tfhd.HasBaseDataOffset() && traf.Tfhd.DefaultBaseIfMoof() {
					sampleData, fastOK = sliceFragmentSamples(traf, trex, moofSize+uint64(hdr.Hdrlen), mdatBuf, sampleData[:0])
				}
			}

			if fastOK {
				encs, encrypted, err := extractFragmentEncryption(moof, len(sampleData), encInfo, encsBuf[:0])
				if err != nil {
					return fmt.Errorf("mp4: fragment %d encryption metadata: %w", fragCount, err)
				}
				encsBuf = encs
				if encrypted {
					if err := state.decryptBatch(desc, sampleData, encs); err != nil {
						return err
					}
				}
				if err := stripMoofEncryption(fragCount, moof); err != nil {
					return err
				}
				for _, b := range extraBoxes {
					if err := b.Encode(bw); err != nil {
						return fmt.Errorf("mp4: encode fragment %d: %w", fragCount, err)
					}
				}
				if err := moof.Encode(bw); err != nil {
					return fmt.Errorf("mp4: encode fragment %d: %w", fragCount, err)
				}
				writeBoxHeader(hdrBuf[:], hdr)
				if _, err := bw.Write(hdrBuf[:hdr.Hdrlen]); err != nil {
					return fmt.Errorf("mp4: encode fragment %d: %w", fragCount, err)
				}
				if _, err := bw.Write(mdatBuf); err != nil {
					return fmt.Errorf("mp4: encode fragment %d: %w", fragCount, err)
				}
			} else {
				// Fallback for multi-track or explicit base_data_offset fragments.
				frag := mp4ff.NewFragment()
				for _, b := range extraBoxes {
					frag.AddChild(b)
				}
				frag.AddChild(moof)
				mdat := &mp4ff.MdatBox{StartPos: mdatOffset, Data: mdatBuf}
				frag.AddChild(mdat)
				full, err := frag.GetFullSamples(trex)
				if err != nil {
					return fmt.Errorf("mp4: get fragment samples: %w", err)
				}
				sampleData = sampleData[:0]
				for i := range full {
					sampleData = append(sampleData, full[i].Data)
				}
				encs, encrypted, err := extractFragmentEncryption(moof, len(sampleData), encInfo, encsBuf[:0])
				if err != nil {
					return fmt.Errorf("mp4: fragment %d encryption metadata: %w", fragCount, err)
				}
				encsBuf = encs
				if encrypted {
					if err := state.decryptBatch(desc, sampleData, encs); err != nil {
						return err
					}
				}
				if err := EncodeDecryptedFragment(bw, fragCount, frag, sampleData); err != nil {
					return err
				}
			}

			moof = nil
			extraBoxes = extraBoxes[:0]
			if opts.OnFlush != nil {
				if err := bw.Flush(); err != nil {
					return err
				}
				opts.OnFlush()
			}
			fragCount++
			if opts.OnProgress != nil {
				opts.OnProgress(offset)
			}
		default:
			if payload > math.MaxInt64 {
				return fmt.Errorf("mp4: invalid box %s payload size %d", hdr.Name, payload)
			}
			if _, err := io.CopyN(io.Discard, br, int64(payload)); err != nil {
				return fmt.Errorf("mp4: read fragment: %w", err)
			}
			offset += hdr.Size
		}
	}
	if fragCount == 0 {
		return errors.New("mp4: no fragments extracted from media")
	}
	return bw.Flush()
}

// sliceFragmentSamples extracts in-place sample slices directly from mdatBuf
// for a single-track moof-relative fragment without allocating FullSamples.
// Returns (nil, false) when offsets cannot be sliced directly from mdatBuf.
func sliceFragmentSamples(traf *mp4ff.TrafBox, trex *mp4ff.TrexBox, start uint64, mdatBuf []byte, dst [][]byte) ([][]byte, bool) {
	payload := uint64(len(mdatBuf))
	var at uint64
	for _, trun := range traf.Truns {
		trun.AddSampleDefaultValues(traf.Tfhd, trex)
		if trun.HasDataOffset() {
			if trun.DataOffset < 0 {
				return nil, false
			}
			off := uint64(int64(trun.DataOffset))
			if off < start {
				return nil, false
			}
			at = off - start
		}
		for _, s := range trun.GetSamples() {
			end := at + uint64(s.Size)
			if end > payload {
				return nil, false
			}
			dst = append(dst, mdatBuf[at:end])
			at = end
		}
	}
	return dst, true
}

// stripMoofEncryption removes per-fragment encryption boxes (senc/saiz/saio)
// and pssh boxes from moof, normalizes tfhd.SampleDescriptionIndex to 1, and
// adjusts every trun.DataOffset by the removed bytes.
func stripMoofEncryption(fi int, moof *mp4ff.MoofBox) error {
	var bytesRemoved uint64
	for _, traf := range moof.Trafs {
		bytesRemoved += traf.RemoveEncryptionBoxes()
		if traf.Tfhd != nil && traf.Tfhd.HasSampleDescriptionIndex() {
			traf.Tfhd.SampleDescriptionIndex = 1
		}
	}
	_, psshRemoved := moof.RemovePsshs()
	bytesRemoved += psshRemoved
	if bytesRemoved > math.MaxInt32 {
		return fmt.Errorf("mp4: fragment %d removed too many bytes for trun.data_offset adjustment: %d", fi, bytesRemoved)
	}
	removed := int32(bytesRemoved)
	for _, traf := range moof.Trafs {
		for _, trun := range traf.Truns {
			if trun.HasDataOffset() {
				trun.DataOffset -= removed
			}
		}
	}
	return nil
}

func decryptStreamRefragment(
	ctx context.Context,
	br *bufio.Reader,
	w io.Writer,
	init *mp4ff.InitSegment,
	offset uint64,
	trex *mp4ff.TrexBox,
	encInfo InitEncryption,
	state *streamDecryptState,
	opts StreamOptions,
) error {
	bw, releaseWriter := acquireBufioWriter(w)
	defer releaseWriter()

	if err := init.Encode(bw); err != nil {
		return fmt.Errorf("mp4: encode init segment: %w", err)
	}
	if err := bw.Flush(); err != nil {
		return err
	}
	if opts.OnFlush != nil {
		opts.OnFlush()
	}

	fragDur := opts.FragmentDuration
	if fragDur <= 0 {
		fragDur = time.Second
	}
	timescale := uint64(max(encInfo.Timescale, 1))
	every := uint64(math.Round(fragDur.Seconds() * float64(timescale)))
	if every == 0 {
		every = 1
	}

	out := &refragmenter{
		ctx:     ctx,
		bw:      bw,
		flush:   opts.OnFlush,
		trackID: encInfo.TrackID,
		every:   every,
		state:   state,
		encInfo: encInfo,
		slab:    acquirePayloadSlab(),
	}
	defer func() { releasePayloadSlab(out.slab) }()

	var (
		moof       *mp4ff.MoofBox
		moofSize   uint64
		boxScratch []byte
	)
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		hdr, err := mp4ff.DecodeHeader(br)
		if errors.Is(err, io.EOF) {
			if out.seq == 0 {
				return errors.New("mp4: media has no samples")
			}
			return bw.Flush()
		}
		if err != nil {
			return err
		}
		if hdr.Size < uint64(hdr.Hdrlen) {
			return fmt.Errorf("mp4: invalid box %s size %d", hdr.Name, hdr.Size)
		}
		payload := hdr.Size - uint64(hdr.Hdrlen)
		switch hdr.Name {
		case "moof":
			box, err := decodeSmallBox(br, hdr, offset, &boxScratch)
			if err != nil {
				return fmt.Errorf("mp4: decode moof: %w", err)
			}
			m, ok := box.(*mp4ff.MoofBox)
			if !ok {
				return fmt.Errorf("mp4: expected moof, got %T", box)
			}
			moof, moofSize = m, hdr.Size
			if err := parseMoofSenc(moof, encInfo); err != nil {
				return err
			}
			offset += hdr.Size
		case "mdat":
			if moof == nil {
				return errors.New("mp4: mdat box without preceding moof")
			}
			if err := out.mdat(br, moof, moofSize, hdr, trex); err != nil {
				return err
			}
			moof = nil
			offset += hdr.Size
			if opts.OnProgress != nil {
				opts.OnProgress(offset)
			}
		default:
			if _, err := io.CopyN(io.Discard, br, int64(payload)); err != nil {
				return err
			}
			offset += hdr.Size
		}
	}
}

type sampleSpan struct {
	sample     mp4ff.Sample
	decodeTime uint64
	off        int
	size       int
}

type refragmenter struct {
	ctx        context.Context
	bw         *bufio.Writer
	flush      func()
	trackID    uint32
	every      uint64
	seq        uint32
	state      *streamDecryptState
	encInfo    InitEncryption
	slab       []byte
	spans      []sampleSpan
	sampleData [][]byte
	encs       []SampleEncryption
	moofBuf    []byte
}

func (f *refragmenter) mdat(r io.Reader, moof *mp4ff.MoofBox, moofSize uint64, hdr mp4ff.BoxHeader, trex *mp4ff.TrexBox) error {
	if len(moof.Trafs) != 1 {
		return fmt.Errorf("mp4: fragment has %d tracks, want 1", len(moof.Trafs))
	}
	traf := moof.Traf
	if traf.Tfhd == nil || traf.Tfhd.HasBaseDataOffset() || !traf.Tfhd.DefaultBaseIfMoof() {
		return errors.New("mp4: fragment data offset is not moof-relative")
	}
	desc := f.encInfo.DefaultSampleDescIndex
	if traf.Tfhd.HasSampleDescriptionIndex() {
		desc = int(traf.Tfhd.SampleDescriptionIndex)
	}
	var senc *mp4ff.SencBox
	hasSenc := traf.Senc != nil && (f.encInfo.Scheme == "cenc" || len(traf.Senc.IVs) > 0)
	if hasSenc {
		senc = traf.Senc
		totalSamples := 0
		for _, trun := range traf.Truns {
			totalSamples += int(trun.SampleCount())
		}
		if len(senc.IVs) != totalSamples {
			return fmt.Errorf("mp4: senc has %d entries for %d samples", len(senc.IVs), totalSamples)
		}
	}
	useDefaultIV := !hasSenc && f.encInfo.Scheme == "cenc" && len(f.encInfo.DefaultConstantIV) > 0
	encrypted := f.encInfo.Scheme != "cenc" || hasSenc || useDefaultIV
	if encrypted {
		if _, err := f.state.decrypterFor(desc); err != nil {
			return err
		}
	}

	var t uint64
	if traf.Tfdt != nil {
		t = traf.Tfdt.BaseMediaDecodeTime()
	}
	payload := hdr.Size - uint64(hdr.Hdrlen)
	start := moofSize + uint64(hdr.Hdrlen)
	var at uint64
	var batchDur uint64
	sampleIdx := 0

	f.slab = f.slab[:0]
	f.spans = f.spans[:0]
	f.encs = f.encs[:0]

	for _, trun := range traf.Truns {
		trun.AddSampleDefaultValues(traf.Tfhd, trex)
		if trun.HasDataOffset() {
			if trun.DataOffset < 0 {
				return errors.New("mp4: negative trun data_offset")
			}
			off := uint64(int64(trun.DataOffset))
			if off < start+at {
				return errors.New("mp4: samples out of order in mdat")
			}
			if _, err := io.CopyN(io.Discard, r, int64(off-start-at)); err != nil {
				return err
			}
			at = off - start
		}
		for _, s := range trun.GetSamples() {
			if at+uint64(s.Size) > payload {
				return errors.New("mp4: sample runs past end of mdat")
			}
			sz := int(s.Size)
			spanOff := len(f.slab)
			need := spanOff + sz
			if cap(f.slab) < need {
				newCap := max(cap(f.slab)*2, need, 128<<10)
				grown := make([]byte, need, newCap)
				copy(grown, f.slab)
				f.slab = grown
			} else {
				f.slab = f.slab[:need]
			}
			if _, err := io.ReadFull(r, f.slab[spanOff:need]); err != nil {
				return err
			}
			at += uint64(s.Size)
			f.spans = append(f.spans, sampleSpan{sample: s, decodeTime: t, off: spanOff, size: sz})
			if senc != nil {
				if sampleIdx >= len(senc.IVs) {
					return errors.New("mp4: more samples than senc IV entries")
				}
				e := SampleEncryption{IV: senc.IVs[sampleIdx]}
				if len(e.IV) == 0 && len(f.encInfo.DefaultConstantIV) > 0 {
					e.IV = f.encInfo.DefaultConstantIV
				}
				if len(senc.SubSamples) > sampleIdx {
					e.SubSamples = senc.SubSamples[sampleIdx]
				}
				f.encs = append(f.encs, e)
			} else if useDefaultIV {
				f.encs = append(f.encs, SampleEncryption{IV: f.encInfo.DefaultConstantIV})
			}
			sampleIdx++
			t += uint64(s.Dur)
			batchDur += uint64(s.Dur)
			if batchDur >= f.every {
				if err := f.emit(desc, encrypted); err != nil {
					return err
				}
				f.slab, f.spans, f.encs, batchDur = f.slab[:0], f.spans[:0], f.encs[:0], 0
			}
		}
	}
	if len(f.spans) > 0 {
		if err := f.emit(desc, encrypted); err != nil {
			return err
		}
		f.slab, f.spans, f.encs = f.slab[:0], f.spans[:0], f.encs[:0]
	}
	_, err := io.CopyN(io.Discard, r, int64(payload-at))
	return err
}

func (f *refragmenter) emit(desc int, encrypted bool) error {
	if err := f.ctx.Err(); err != nil {
		return err
	}
	if encrypted {
		f.sampleData = f.sampleData[:0]
		for _, sp := range f.spans {
			f.sampleData = append(f.sampleData, f.slab[sp.off:sp.off+sp.size])
		}
		if err := f.state.decryptBatch(desc, f.sampleData, f.encs); err != nil {
			return err
		}
	}
	f.seq++
	if err := f.encodeChunk(); err != nil {
		return err
	}
	if f.flush != nil {
		if err := f.bw.Flush(); err != nil {
			return err
		}
		f.flush()
	}
	return nil
}

// encodeChunk writes one ISO BMFF moof+mdat fragment directly to f.bw without
// allocating intermediate mp4ff.Fragment trees or copying sample payloads.
func (f *refragmenter) encodeChunk() error {
	n := len(f.spans)
	hasCto := false
	negCto := false
	for i := range n {
		cto := f.spans[i].sample.CompositionTimeOffset
		if cto != 0 {
			hasCto = true
			if cto < 0 {
				negCto = true
			}
		}
	}

	const (
		mfhdSize = 16
		tfhdSize = 16
		tfdtSize = 20
	)
	entrySize := 12
	trunFlags := uint32(0x000001 | 0x000100 | 0x000200 | 0x000400) // data_offset | dur | size | flags
	if hasCto {
		entrySize = 16
		trunFlags |= 0x000800 // sample_composition_time_offset
	}
	trunSize := 20 + n*entrySize
	trafSize := 8 + tfhdSize + tfdtSize + trunSize
	moofSize := 8 + mfhdSize + trafSize

	mdatHdrLen := 8
	mdatTotal := uint64(8) + uint64(len(f.slab))
	if mdatTotal > math.MaxUint32 {
		mdatHdrLen = 16
		mdatTotal = uint64(16) + uint64(len(f.slab))
	}

	need := moofSize + mdatHdrLen
	if cap(f.moofBuf) < need {
		f.moofBuf = make([]byte, need)
	} else {
		f.moofBuf = f.moofBuf[:need]
	}
	b := f.moofBuf
	pos := 0

	// moof header
	binary.BigEndian.PutUint32(b[pos:], uint32(moofSize))
	copy(b[pos+4:], "moof")
	pos += 8

	// mfhd (16 bytes)
	binary.BigEndian.PutUint32(b[pos:], mfhdSize)
	copy(b[pos+4:], "mfhd")
	binary.BigEndian.PutUint32(b[pos+8:], 0)
	binary.BigEndian.PutUint32(b[pos+12:], f.seq)
	pos += mfhdSize

	// traf header
	binary.BigEndian.PutUint32(b[pos:], uint32(trafSize))
	copy(b[pos+4:], "traf")
	pos += 8

	// tfhd (16 bytes, flags = default-base-is-moof)
	binary.BigEndian.PutUint32(b[pos:], tfhdSize)
	copy(b[pos+4:], "tfhd")
	binary.BigEndian.PutUint32(b[pos+8:], 0x00020000)
	binary.BigEndian.PutUint32(b[pos+12:], f.trackID)
	pos += tfhdSize

	// tfdt (20 bytes, version 1, 64-bit baseMediaDecodeTime)
	binary.BigEndian.PutUint32(b[pos:], tfdtSize)
	copy(b[pos+4:], "tfdt")
	binary.BigEndian.PutUint32(b[pos+8:], 0x01000000)
	binary.BigEndian.PutUint64(b[pos+12:], f.spans[0].decodeTime)
	pos += tfdtSize

	// trun
	binary.BigEndian.PutUint32(b[pos:], uint32(trunSize))
	copy(b[pos+4:], "trun")
	verFlags := trunFlags
	if negCto {
		verFlags |= 0x01000000 // version 1 for signed cto
	}
	binary.BigEndian.PutUint32(b[pos+8:], verFlags)
	binary.BigEndian.PutUint32(b[pos+12:], uint32(n))
	binary.BigEndian.PutUint32(b[pos+16:], uint32(moofSize+mdatHdrLen))
	pos += 20
	for i := range n {
		s := f.spans[i].sample
		binary.BigEndian.PutUint32(b[pos:], s.Dur)
		binary.BigEndian.PutUint32(b[pos+4:], s.Size)
		binary.BigEndian.PutUint32(b[pos+8:], s.Flags)
		pos += 12
		if hasCto {
			binary.BigEndian.PutUint32(b[pos:], uint32(s.CompositionTimeOffset))
			pos += 4
		}
	}

	// mdat header
	if mdatHdrLen == 8 {
		binary.BigEndian.PutUint32(b[pos:], uint32(mdatTotal))
		copy(b[pos+4:], "mdat")
	} else {
		binary.BigEndian.PutUint32(b[pos:], 1)
		copy(b[pos+4:], "mdat")
		binary.BigEndian.PutUint64(b[pos+8:], mdatTotal)
	}

	if _, err := f.bw.Write(b); err != nil {
		return err
	}
	_, err := f.bw.Write(f.slab)
	return err
}

// EncodeDecryptedFragment replaces frag's mdat payload with decrypted sample
// buffers, strips per-fragment encryption boxes (senc/saiz/saio) and pssh,
// normalizes tfhd.SampleDescriptionIndex to 1, adjusts trun.DataOffset by the
// removed bytes, and encodes frag to w.
func EncodeDecryptedFragment(w io.Writer, fi int, frag *mp4ff.Fragment, decrypted [][]byte) error {
	if frag == nil || frag.Mdat == nil || frag.Moof == nil {
		return fmt.Errorf("mp4: fragment %d missing moof or mdat box", fi)
	}
	frag.Mdat.Data = nil
	frag.Mdat.DataParts = decrypted

	if err := stripMoofEncryption(fi, frag.Moof); err != nil {
		return err
	}
	if err := frag.Encode(w); err != nil {
		return fmt.Errorf("mp4: encode fragment %d: %w", fi, err)
	}
	return nil
}

// DecryptSamples decrypts samples in place using dec, optionally parallelized
// across up to workers goroutines (defaults to min(runtime.NumCPU(), 4) when
// workers <= 0). encs, if non-empty, must have the same length as samples.
func DecryptSamples(dec SampleDecrypter, samples [][]byte, encs []SampleEncryption, workers int) error {
	if len(encs) > 0 && len(encs) != len(samples) {
		return fmt.Errorf("mp4: %d samples but %d senc entries", len(samples), len(encs))
	}
	if workers <= 0 {
		workers = min(runtime.NumCPU(), 4)
	}
	inline := workers <= 1 || len(samples) < workers*4
	if !inline {
		if fp, ok := dec.(fastPathDecrypter); ok && fp.FastPath() {
			total := 0
			for _, s := range samples {
				total += len(s)
			}
			if total < fastParallelMinBytes {
				inline = true
			}
		}
	}
	if inline {
		if len(encs) == 0 {
			var zero SampleEncryption
			for _, s := range samples {
				if err := dec.DecryptSample(s, zero); err != nil {
					return err
				}
			}
			return nil
		}
		for i, s := range samples {
			if err := dec.DecryptSample(s, encs[i]); err != nil {
				return err
			}
		}
		return nil
	}
	var wg sync.WaitGroup
	errs := make([]error, workers)
	for w := range workers {
		wg.Add(1)
		go func(worker int) {
			defer wg.Done()
			if len(encs) == 0 {
				var zero SampleEncryption
				for i := worker; i < len(samples); i += workers {
					if err := dec.DecryptSample(samples[i], zero); err != nil && errs[worker] == nil {
						errs[worker] = err
					}
				}
				return
			}
			for i := worker; i < len(samples); i += workers {
				if err := dec.DecryptSample(samples[i], encs[i]); err != nil && errs[worker] == nil {
					errs[worker] = err
				}
			}
		}(w)
	}
	wg.Wait()
	return errors.Join(errs...)
}

// parseMoofSenc parses unread senc boxes in moof using encInfo's default
// per-sample IV size.
func parseMoofSenc(moof *mp4ff.MoofBox, encInfo InitEncryption) error {
	if moof == nil || (encInfo.Scheme != "cenc" && encInfo.DefaultPerSampleIVSize == 0) {
		return nil
	}
	for _, traf := range moof.Trafs {
		if ok, parsed := traf.ContainsSencBox(); ok && !parsed {
			if err := traf.ParseReadSenc(encInfo.DefaultPerSampleIVSize, moof.StartPos); err != nil {
				return fmt.Errorf("mp4: parse senc: %w", err)
			}
		}
	}
	return nil
}

// extractFragmentEncryption extracts per-sample encryption parameters from moof
// into dst (reusing its backing array). The boolean return reports whether the
// fragment's samples are encrypted.
func extractFragmentEncryption(moof *mp4ff.MoofBox, sampleCount int, encInfo InitEncryption, dst []SampleEncryption) ([]SampleEncryption, bool, error) {
	if moof == nil || sampleCount == 0 {
		return nil, false, nil
	}
	encs := dst[:0]
	sawSenc := false
	for _, traf := range moof.Trafs {
		if traf.Senc == nil {
			continue
		}
		if len(traf.Senc.IVs) == 0 && encInfo.Scheme != "cenc" {
			continue
		}
		sawSenc = true
		for i, iv := range traf.Senc.IVs {
			e := SampleEncryption{IV: iv}
			if len(e.IV) == 0 && len(encInfo.DefaultConstantIV) > 0 {
				e.IV = encInfo.DefaultConstantIV
			}
			if len(traf.Senc.SubSamples) > i {
				e.SubSamples = traf.Senc.SubSamples[i]
			}
			encs = append(encs, e)
		}
	}
	if sawSenc {
		if len(encs) != sampleCount {
			return nil, false, fmt.Errorf("senc has %d entries for %d samples", len(encs), sampleCount)
		}
		return encs, true, nil
	}
	if encInfo.Scheme == "cenc" {
		if len(encInfo.DefaultConstantIV) > 0 {
			for range sampleCount {
				encs = append(encs, SampleEncryption{IV: encInfo.DefaultConstantIV})
			}
			return encs, true, nil
		}
		// Clear / unencrypted fragment in a mixed CENC stream: pass through untouched.
		return nil, false, nil
	}
	return nil, true, nil
}

// writeBoxHeader serializes a 32-bit or 64-bit ISO BMFF box header into dst
// (which must have length >= hdr.Hdrlen).
func writeBoxHeader(dst []byte, hdr mp4ff.BoxHeader) {
	if hdr.Hdrlen == 16 {
		binary.BigEndian.PutUint32(dst, 1)
		copy(dst[4:8], hdr.Name)
		binary.BigEndian.PutUint64(dst[8:], hdr.Size)
		return
	}
	binary.BigEndian.PutUint32(dst, uint32(hdr.Size))
	copy(dst[4:8], hdr.Name)
}
