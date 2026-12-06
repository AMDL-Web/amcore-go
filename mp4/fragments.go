package mp4

import (
	"context"
	"errors"
	"fmt"
	"io"
	"math"
	"slices"

	mp4ff "github.com/Eyevinn/mp4ff/mp4"
)

// SampleMeta holds per-sample timing metadata extracted from a fragment's trun
// box with tfhd and trex defaults already applied.
type SampleMeta struct {
	Duration              uint32
	CompositionTimeOffset int32
}

// FragmentInput describes one encrypted (or clear) media fragment delivered to
// [FragmentOptions.OnFragment]. All byte slices alias pooled fragment storage
// owned by [DecryptFragments] and are valid only for the duration of the
// callback.
//
// When Encrypted is true, [DecryptFragments] has already resolved Decrypter and
// verified the leading samples Samples[:DecryptFrom] against the plausibility
// checker returned by [FragmentOptions.OnInit] (invalidating and refreshing
// stale keys via KeySource automatically on failure). Callers may either call
// [DecryptSamples] on Samples[DecryptFrom:] or fuse per-sample decryption with
// codec verification in a single cache-hot pass over Samples.
type FragmentInput struct {
	// Index is the 0-based fragment sequence index in the input stream.
	Index int
	// Traf is the fragment's single track fragment box (always non-nil).
	Traf *mp4ff.TrafBox
	// MdatPayload is the raw mdat payload backing Samples.
	MdatPayload []byte
	// Samples aliases each sample's byte range inside MdatPayload.
	// When Encrypted is true, Samples[:DecryptFrom] are already decrypted and
	// Samples[DecryptFrom:] still hold ciphertext for in-place decryption.
	Samples [][]byte
	// Metas holds per-sample duration and composition time offset, aligned 1:1
	// with Samples.
	Metas []SampleMeta
	// Contiguous is true when all samples occupy a single contiguous range
	// MdatPayload[ContigStart:ContigEnd] with no gaps.
	Contiguous  bool
	ContigStart uint64
	ContigEnd   uint64
	// TotalSampleBytes is the sum of len(s) across Samples.
	TotalSampleBytes int

	// Encrypted reports whether this fragment's samples require decryption.
	Encrypted bool
	// Decrypter is the verified SampleDecrypter for this fragment (non-nil when
	// Encrypted is true and len(Samples) > 0).
	Decrypter SampleDecrypter
	// Encs holds per-sample encryption parameters (empty for CBCS full-sample
	// decryption).
	Encs []SampleEncryption
	// DecryptFrom is the first sample index still needing decryption
	// (0 once plausibility has been verified on an earlier fragment, prefixEnd
	// on the first verified fragment, or len(Samples) when clear).
	DecryptFrom int
}

// InitDecision returned by [FragmentOptions.OnInit] selects how
// [DecryptFragments] processes the remainder of the stream.
type InitDecision struct {
	// Passthrough, when non-nil, switches the stream transparently into
	// decrypted fMP4 passthrough mode (identical to [DecryptStream] with
	// [OutputPassthrough]), writing the prepared init segment and every
	// decrypted fragment to Passthrough (for example ffmpeg stdin when a
	// pure-Go progressive muxer cannot handle the container layout).
	// When Passthrough is set, OnFragment is not called.
	Passthrough io.Writer
	// Check verifies the leading sample prefix (up to
	// [DefaultPlausibleSampleCount] samples of length >=
	// [MinEncryptedSampleLen]) on the first encrypted fragment for each sample
	// description index. On failure, DecryptFragments restores the prefix
	// ciphertext, calls keyOf(desc, true), re-decrypts, and fails with
	// [ErrPlausibilityFailed] if Check still returns false.
	Check func(samples [][]byte) bool
}

// FragmentOptions controls [DecryptFragments].
type FragmentOptions struct {
	// DurationSeconds, when > 0, patches mdhd/mvhd/tkhd durations in the init
	// segment.
	DurationSeconds float64
	// PrimingSamples, when > 0, adds an edts/elst box skipping leading priming
	// samples (e.g. [AACPrimingSamples]).
	PrimingSamples uint64
	// MaxMdatBytes caps the maximum single fragment mdat payload size in direct
	// mode. Values <= 0 default to 512 MiB.
	MaxMdatBytes uint64
	// Workers bounds parallel sample decryption in passthrough fallback mode.
	Workers int
	// OnInit is called once after reading and preparing the init segment
	// (PrepareInit has already stripped sinf/tenc and collapsed sample entries).
	// If nil, DecryptFragments proceeds in direct fragment mode with no
	// plausibility check.
	OnInit func(init *mp4ff.InitSegment, enc InitEncryption) (InitDecision, error)
	// OnFragment is called once per fragment in direct mode (when OnInit did
	// not return a non-nil Passthrough writer).
	OnFragment func(ctx context.Context, frag *FragmentInput) error
	// OnProgress is invoked with the cumulative input byte offset after each
	// processed input fragment.
	OnProgress func(consumed uint64)
}

// DecryptFragments reads an encrypted fragmented MP4 from r, prepares the init
// segment, consults opts.OnInit, and either streams decrypted fMP4 passthrough
// output (when InitDecision.Passthrough is non-nil) or delivers each fragment's
// sample slices, timing metadata, encryption parameters, and verified
// [SampleDecrypter] to opts.OnFragment without intermediate fMP4 re-encoding or
// re-decoding.
func DecryptFragments(ctx context.Context, r io.Reader, keyOf KeySource, opts FragmentOptions) error {
	if ctx == nil {
		ctx = context.Background()
	}
	if keyOf == nil {
		return errors.New("mp4: nil KeySource")
	}

	br, releaseReader := acquireBufioReader(r)
	defer releaseReader()

	initSeg, offset, err := ReadInitSegment(br, 0)
	if err != nil {
		return fmt.Errorf("mp4: read init segment: %w", err)
	}
	if initSeg == nil || initSeg.Moov == nil {
		return errors.New("mp4: no moov box in init segment")
	}

	// Capture trex and encryption defaults BEFORE PrepareInit collapses sample
	// entries and strips sinf/tenc.
	encInfo := InspectInitEncryption(initSeg)
	trex := trackTrex(initSeg.Moov, encInfo.TrackID)

	if _, err := PrepareInit(initSeg, InitOptions{
		DurationSeconds: opts.DurationSeconds,
		PrimingSamples:  opts.PrimingSamples,
	}); err != nil {
		return err
	}

	var decision InitDecision
	if opts.OnInit != nil {
		decision, err = opts.OnInit(initSeg, encInfo)
		if err != nil {
			return err
		}
	}

	state := &streamDecryptState{
		keyOf:   keyOf,
		check:   decision.Check,
		workers: opts.Workers,
		decs:    make(map[int]SampleDecrypter, 2),
		checked: make(map[int]bool, 2),
	}

	if decision.Passthrough != nil {
		return decryptStreamPassthrough(ctx, br, decision.Passthrough, initSeg, offset, trex, encInfo, state, StreamOptions{
			Mode:       OutputPassthrough,
			Check:      decision.Check,
			OnFlush:    func() {},
			OnProgress: opts.OnProgress,
			Workers:    opts.Workers,
		})
	}

	if opts.OnFragment == nil {
		return errors.New("mp4: nil OnFragment callback")
	}

	maxMdat := opts.MaxMdatBytes
	if maxMdat == 0 {
		maxMdat = defaultMaxFragmentMdatBytes
	}

	var (
		fragCount   int
		moof        *mp4ff.MoofBox
		moofOffset  uint64
		boxScratch  []byte
		mdatBuf     = acquirePayloadSlab()
		sampleData  [][]byte
		sampleMetas []SampleMeta
		encsBuf     []SampleEncryption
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
			offset += hdr.Size

		case "mdat":
			mdatOffset := offset
			offset += hdr.Size
			if moof == nil {
				return fmt.Errorf("mp4: mdat box without preceding moof (ends @ offset %d)", offset)
			}
			if payload > maxMdat {
				return fmt.Errorf("mp4: fragment mdat size %d exceeds limit %d", payload, maxMdat)
			}
			mdatBuf = growPayloadSlab(mdatBuf, payload)
			if _, err := io.ReadFull(br, mdatBuf); err != nil {
				return fmt.Errorf("mp4: read fragment: %w", err)
			}
			if err := parseMoofSenc(moof, encInfo); err != nil {
				return err
			}
			if len(moof.Trafs) != 1 || moof.Trafs[0].Tfhd == nil {
				return fmt.Errorf("mp4: unsupported moof track fragment count %d", len(moof.Trafs))
			}

			traf := moof.Trafs[0]
			desc := encInfo.DefaultSampleDescIndex
			if traf.Tfhd.HasSampleDescriptionIndex() {
				desc = int(traf.Tfhd.SampleDescriptionIndex)
			}

			var (
				contiguous       bool
				contigStart      uint64
				contigEnd        uint64
				totalSampleBytes int
			)
			sampleData, sampleMetas, contiguous, contigStart, contigEnd, totalSampleBytes, err = extractFragmentSamples(
				traf, trex, moofOffset, mdatOffset+uint64(hdr.Hdrlen), mdatBuf, sampleData[:0], sampleMetas[:0],
			)
			if err != nil {
				return err
			}

			encs, encrypted, err := extractFragmentEncryption(moof, len(sampleData), encInfo, encsBuf[:0])
			if err != nil {
				return fmt.Errorf("mp4: fragment %d encryption metadata: %w", fragCount, err)
			}
			encsBuf = encs

			var dec SampleDecrypter
			decryptFrom := len(sampleData)
			if encrypted && len(sampleData) > 0 {
				dec, decryptFrom, err = state.decryptPlausiblePrefix(desc, sampleData, encs)
				if err != nil {
					return err
				}
			}

			fragInput := FragmentInput{
				Index:            fragCount,
				Traf:             traf,
				MdatPayload:      mdatBuf,
				Samples:          sampleData,
				Metas:            sampleMetas,
				Contiguous:       contiguous,
				ContigStart:      contigStart,
				ContigEnd:        contigEnd,
				TotalSampleBytes: totalSampleBytes,
				Encrypted:        encrypted,
				Decrypter:        dec,
				Encs:             encs,
				DecryptFrom:      decryptFrom,
			}
			if err := opts.OnFragment(ctx, &fragInput); err != nil {
				return err
			}

			moof = nil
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
	if moof != nil {
		return errors.New("mp4: stream ended mid-fragment without mdat")
	}
	return nil
}

func extractFragmentSamples(
	traf *mp4ff.TrafBox,
	trex *mp4ff.TrexBox,
	moofOffset uint64,
	mdatDataStart uint64,
	mdatBuf []byte,
	dstSamples [][]byte,
	dstMetas []SampleMeta,
) (
	samples [][]byte,
	metas []SampleMeta,
	contiguous bool,
	contigStart uint64,
	contigEnd uint64,
	totalBytes int,
	err error,
) {
	tfhd := traf.Tfhd
	baseOff := int64(moofOffset)
	if tfhd.HasBaseDataOffset() {
		baseOff = int64(tfhd.BaseDataOffset)
	}
	payloadLen := uint64(len(mdatBuf))

	totalCount := 0
	for _, trun := range traf.Truns {
		totalCount += int(trun.SampleCount())
	}
	samples = slices.Grow(dstSamples[:0], totalCount)
	metas = slices.Grow(dstMetas[:0], totalCount)

	var curAbs int64
	hasCurAbs := false
	var prevEnd uint64
	contiguous = true
	sampleIdx := 0

	for i, trun := range traf.Truns {
		trun.AddSampleDefaultValues(tfhd, trex)
		if trun.HasDataOffset() {
			curAbs = baseOff + int64(trun.DataOffset)
			hasCurAbs = true
		} else if i == 0 {
			if tfhd.HasBaseDataOffset() {
				curAbs = baseOff
				hasCurAbs = true
			} else {
				hasCurAbs = false // mdat payload byte 0
			}
		}
		for _, smp := range trun.GetSamples() {
			var relOff uint64
			if !hasCurAbs {
				relOff = prevEnd
			} else {
				if curAbs < 0 || uint64(curAbs) < mdatDataStart {
					return nil, nil, false, 0, 0, 0,
						fmt.Errorf("mp4: sample %d offset %d precedes mdat payload %d", sampleIdx, curAbs, mdatDataStart)
				}
				relOff = uint64(curAbs) - mdatDataStart
				curAbs += int64(smp.Size)
			}
			if relOff < prevEnd {
				return nil, nil, false, 0, 0, 0,
					fmt.Errorf("mp4: overlapping or out-of-order sample %d in mdat", sampleIdx)
			}
			end := relOff + uint64(smp.Size)
			if end > payloadLen {
				return nil, nil, false, 0, 0, 0,
					fmt.Errorf("mp4: sample %d end %d exceeds mdat payload %d", sampleIdx, end, payloadLen)
			}
			if sampleIdx == 0 {
				contigStart = relOff
			} else if relOff != prevEnd {
				contiguous = false
			}
			if smp.Size == 0 {
				samples = append(samples, nil)
			} else {
				samples = append(samples, mdatBuf[relOff:end])
			}
			metas = append(metas, SampleMeta{Duration: smp.Dur, CompositionTimeOffset: smp.CompositionTimeOffset})
			totalBytes += int(smp.Size)
			prevEnd = end
			sampleIdx++
		}
	}
	contigEnd = prevEnd
	return samples, metas, contiguous, contigStart, contigEnd, totalBytes, nil
}
