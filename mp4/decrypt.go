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
	dec interface{ DecryptSample([]byte) }
}

// NewFairPlayDecrypter wraps dec as a [SampleDecrypter].
func NewFairPlayDecrypter(dec interface{ DecryptSample([]byte) }) (*FairPlayDecrypter, error) {
	if dec == nil {
		return nil, errors.New("mp4: nil FairPlay decrypter")
	}
	return &FairPlayDecrypter{dec: dec}, nil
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
	br := bufio.NewReaderSize(r, 1<<20)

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
		decs:    make(map[int]SampleDecrypter),
		checked: make(map[int]bool),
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
	backup := make([][]byte, len(samples))
	for i, d := range samples {
		backup[i] = bytes.Clone(d)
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
		for i := range samples {
			copy(samples[i], backup[i])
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
	bw := bufio.NewWriterSize(w, 1<<20)
	if err := init.Encode(bw); err != nil {
		return fmt.Errorf("mp4: encode init segment: %w", err)
	}
	if opts.OnFlush != nil {
		if err := bw.Flush(); err != nil {
			return err
		}
		opts.OnFlush()
	}

	fragCount := 0
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		frag, nextOffset, err := ReadNextFragment(br, offset)
		if err != nil {
			return fmt.Errorf("mp4: read fragment: %w", err)
		}
		offset = nextOffset
		if frag == nil {
			break
		}
		if err := parseMoofSenc(frag.Moof, encInfo); err != nil {
			return err
		}
		full, err := frag.GetFullSamples(trex)
		if err != nil {
			return fmt.Errorf("mp4: get fragment samples: %w", err)
		}

		desc := encInfo.DefaultSampleDescIndex
		if len(frag.Moof.Trafs) > 0 && frag.Moof.Trafs[0].Tfhd != nil && frag.Moof.Trafs[0].Tfhd.HasSampleDescriptionIndex() {
			desc = int(frag.Moof.Trafs[0].Tfhd.SampleDescriptionIndex)
		}

		sampleData := make([][]byte, len(full))
		for i := range full {
			sampleData[i] = full[i].Data
		}
		encs, encrypted, err := extractFragmentEncryption(frag.Moof, len(full), encInfo)
		if err != nil {
			return fmt.Errorf("mp4: fragment %d encryption metadata: %w", fragCount, err)
		}
		if encrypted {
			if err := state.decryptBatch(desc, sampleData, encs); err != nil {
				return err
			}
		}
		if err := EncodeDecryptedFragment(bw, fragCount, frag, sampleData); err != nil {
			return err
		}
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
	}
	if fragCount == 0 {
		return errors.New("mp4: no fragments extracted from media")
	}
	return bw.Flush()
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
	if err := init.Encode(w); err != nil {
		return fmt.Errorf("mp4: encode init segment: %w", err)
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
		w:       w,
		flush:   opts.OnFlush,
		trackID: encInfo.TrackID,
		every:   every,
		state:   state,
		encInfo: encInfo,
	}

	var moof *mp4ff.MoofBox
	var moofSize uint64
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		hdr, err := mp4ff.DecodeHeader(br)
		if errors.Is(err, io.EOF) {
			if out.seq == 0 {
				return errors.New("mp4: media has no samples")
			}
			return nil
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
			box, err := mp4ff.DecodeBox(0, io.MultiReader(bytes.NewReader(boxHeaderBytes(hdr)), io.LimitReader(br, int64(payload))))
			if err != nil {
				return fmt.Errorf("mp4: decode moof: %w", err)
			}
			moof, moofSize = box.(*mp4ff.MoofBox), hdr.Size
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

type refragmenter struct {
	ctx     context.Context
	w       io.Writer
	flush   func()
	trackID uint32
	every   uint64
	seq     uint32
	state   *streamDecryptState
	encInfo InitEncryption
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
	var batch []mp4ff.FullSample
	var encs []SampleEncryption
	var batchDur uint64
	sampleIdx := 0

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
			data := make([]byte, s.Size)
			if _, err := io.ReadFull(r, data); err != nil {
				return err
			}
			at += uint64(s.Size)
			batch = append(batch, mp4ff.FullSample{Sample: s, DecodeTime: t, Data: data})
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
				encs = append(encs, e)
			} else if useDefaultIV {
				encs = append(encs, SampleEncryption{IV: f.encInfo.DefaultConstantIV})
			}
			sampleIdx++
			t += uint64(s.Dur)
			batchDur += uint64(s.Dur)
			if batchDur >= f.every {
				if err := f.emit(desc, batch, encs, encrypted); err != nil {
					return err
				}
				batch, encs, batchDur = batch[:0], encs[:0], 0
			}
		}
	}
	if len(batch) > 0 {
		if err := f.emit(desc, batch, encs, encrypted); err != nil {
			return err
		}
	}
	_, err := io.CopyN(io.Discard, r, int64(payload-at))
	return err
}

func (f *refragmenter) emit(desc int, samples []mp4ff.FullSample, encs []SampleEncryption, encrypted bool) error {
	if err := f.ctx.Err(); err != nil {
		return err
	}
	if encrypted {
		data := make([][]byte, len(samples))
		for i := range samples {
			data[i] = samples[i].Data
		}
		if err := f.state.decryptBatch(desc, data, encs); err != nil {
			return err
		}
	}
	f.seq++
	frag, err := mp4ff.CreateFragment(f.seq, f.trackID)
	if err != nil {
		return err
	}
	frag.AddFullSamples(samples)
	if err := frag.Encode(f.w); err != nil {
		return err
	}
	if f.flush != nil {
		f.flush()
	}
	return nil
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

	var bytesRemoved uint64
	for _, traf := range frag.Moof.Trafs {
		bytesRemoved += traf.RemoveEncryptionBoxes()
		if traf.Tfhd != nil && traf.Tfhd.HasSampleDescriptionIndex() {
			traf.Tfhd.SampleDescriptionIndex = 1
		}
	}
	_, psshRemoved := frag.Moof.RemovePsshs()
	bytesRemoved += psshRemoved
	if bytesRemoved > math.MaxInt32 {
		return fmt.Errorf("mp4: fragment %d removed too many bytes for trun.data_offset adjustment: %d", fi, bytesRemoved)
	}
	removed := int32(bytesRemoved)
	for _, traf := range frag.Moof.Trafs {
		for _, trun := range traf.Truns {
			if trun.HasDataOffset() {
				trun.DataOffset -= removed
			}
		}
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
	encAt := func(i int) SampleEncryption {
		if len(encs) == 0 {
			return SampleEncryption{}
		}
		return encs[i]
	}
	if workers <= 0 {
		workers = min(runtime.NumCPU(), 4)
	}
	if workers <= 1 || len(samples) < workers*4 {
		for i, s := range samples {
			if err := dec.DecryptSample(s, encAt(i)); err != nil {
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
			for i := worker; i < len(samples); i += workers {
				if err := dec.DecryptSample(samples[i], encAt(i)); err != nil && errs[worker] == nil {
					errs[worker] = err
				}
			}
		}(w)
	}
	wg.Wait()
	return errors.Join(errs...)
}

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

func extractFragmentEncryption(moof *mp4ff.MoofBox, sampleCount int, encInfo InitEncryption) ([]SampleEncryption, bool, error) {
	if moof == nil || sampleCount == 0 {
		return nil, false, nil
	}
	var encs []SampleEncryption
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
			encs = make([]SampleEncryption, sampleCount)
			for i := range encs {
				encs[i] = SampleEncryption{IV: encInfo.DefaultConstantIV}
			}
			return encs, true, nil
		}
		// Clear / unencrypted fragment in a mixed CENC stream: pass through untouched.
		return nil, false, nil
	}
	return nil, true, nil
}

func boxHeaderBytes(hdr mp4ff.BoxHeader) []byte {
	if hdr.Hdrlen == 16 {
		b := make([]byte, 16)
		binary.BigEndian.PutUint32(b, 1)
		copy(b[4:8], hdr.Name)
		binary.BigEndian.PutUint64(b[8:], hdr.Size)
		return b
	}
	b := make([]byte, 8)
	binary.BigEndian.PutUint32(b, uint32(hdr.Size))
	copy(b[4:8], hdr.Name)
	return b
}
