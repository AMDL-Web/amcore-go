package mp4

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"math"

	mp4ff "github.com/Eyevinn/mp4ff/mp4"
)

// AACPrimingSamples is Apple's standard AAC encoder priming delay in samples.
// Playlists report total duration including priming; players that honor an
// edit list (edts/elst) skip these leading samples for gapless playback.
const AACPrimingSamples uint64 = 2112

// InitEncryption summarizes the encryption metadata and track defaults found
// in an init segment prior to stripping encryption boxes.
type InitEncryption struct {
	TrackID                uint32
	Timescale              uint32
	Codec                  string
	Scheme                 string
	DefaultKID             []byte
	DefaultPerSampleIVSize byte
	DefaultConstantIV      []byte
	DefaultCryptByteBlock  byte
	DefaultSkipByteBlock   byte
	DefaultSampleDescIndex int
}

// InitOptions configures optional header patching performed by [PrepareInit].
type InitOptions struct {
	// DurationSeconds, when > 0, patches mdhd, mvhd, and tkhd durations so
	// streaming players know the track length up front.
	DurationSeconds float64
	// PrimingSamples, when > 0, inserts (or replaces) an edts/elst box on the
	// first track skipping the leading encoder priming samples (e.g.
	// [AACPrimingSamples] for AAC).
	PrimingSamples uint64
}

// ReadInitSegment reads top-level MP4 boxes through the moov box that
// completes an initialization segment, tracking the running byte offset so
// subsequent fragment boxes carry accurate absolute offsets.
func ReadInitSegment(r io.Reader, offset uint64) (*mp4ff.InitSegment, uint64, error) {
	init := mp4ff.NewMP4Init()
	for {
		box, err := mp4ff.DecodeBox(offset, r)
		if err != nil {
			return nil, offset, err
		}
		boxType := box.Type()
		if init.Ftyp == nil && boxType != "ftyp" {
			return nil, offset, fmt.Errorf("mp4: unexpected box type %s, expected ftyp", boxType)
		}
		init.AddChild(box)
		offset += box.Size()
		if boxType == "moov" {
			return init, offset, nil
		}
	}
}

// ReadNextFragment reads the next moof+mdat fragment from r starting at byte
// offset. At clean end-of-stream it returns (nil, offset, nil).
func ReadNextFragment(r io.Reader, offset uint64) (*mp4ff.Fragment, uint64, error) {
	frag := mp4ff.NewFragment()
	for {
		box, err := mp4ff.DecodeBox(offset, r)
		if errors.Is(err, io.EOF) {
			return nil, offset, nil
		}
		if err != nil {
			return nil, offset, err
		}
		boxType := box.Type()
		offset += box.Size()
		switch boxType {
		case "moof", "emsg", "prft":
			frag.AddChild(box)
		case "mdat":
			frag.AddChild(box)
			if frag.Moof == nil {
				return nil, offset, fmt.Errorf("mp4: mdat box without preceding moof (ends @ offset %d)", offset)
			}
			return frag, offset, nil
		default:
			// Ignore non-fragment top-level boxes (e.g. sidx, free, styp).
		}
	}
}

// InspectInitEncryption inspects init without mutating it and returns the
// first track's codec, encryption scheme, tenc defaults, and pre-collapse
// default sample description index.
func InspectInitEncryption(init *mp4ff.InitSegment) InitEncryption {
	info := InitEncryption{DefaultSampleDescIndex: 1}
	if init == nil || init.Moov == nil || len(init.Moov.Traks) == 0 {
		return info
	}
	trak := init.Moov.Traks[0]
	if trak.Tkhd != nil {
		info.TrackID = trak.Tkhd.TrackID
	}
	if trak.Mdia != nil && trak.Mdia.Mdhd != nil {
		info.Timescale = trak.Mdia.Mdhd.Timescale
	}
	if trex := trackTrex(init.Moov, info.TrackID); trex != nil && trex.DefaultSampleDescriptionIndex > 0 {
		info.DefaultSampleDescIndex = int(trex.DefaultSampleDescriptionIndex)
	}
	if sinf := init.Moov.GetSinf(info.TrackID); sinf != nil {
		if sinf.Frma != nil {
			info.Codec = sinf.Frma.DataFormat
		}
		if sinf.Schm != nil {
			info.Scheme = sinf.Schm.SchemeType
		}
		if sinf.Schi != nil && sinf.Schi.Tenc != nil {
			tenc := sinf.Schi.Tenc
			if len(tenc.DefaultKID) > 0 {
				info.DefaultKID = bytes.Clone(tenc.DefaultKID)
			}
			info.DefaultPerSampleIVSize = tenc.DefaultPerSampleIVSize
			if len(tenc.DefaultConstantIV) > 0 {
				info.DefaultConstantIV = bytes.Clone(tenc.DefaultConstantIV)
			}
			info.DefaultCryptByteBlock = tenc.DefaultCryptByteBlock
			info.DefaultSkipByteBlock = tenc.DefaultSkipByteBlock
		}
	}
	if info.Codec == "" && trak.Mdia != nil && trak.Mdia.Minf != nil && trak.Mdia.Minf.Stbl != nil && trak.Mdia.Minf.Stbl.Stsd != nil {
		if children := trak.Mdia.Minf.Stbl.Stsd.Children; len(children) > 0 {
			info.Codec = children[0].Type()
		}
	}
	return info
}

// PrepareInit rewrites init in place for plaintext output:
//
//  1. Captures pre-strip [InitEncryption] metadata (scheme, tenc KID/IV,
//     codec, and pre-collapse default sample description index).
//  2. Calls mp4ff.DecryptInit to convert encrypted sample entries (enca ->
//     alac/mp4a/ec-3/ac-3) and remove sinf/pssh boxes.
//  3. Strips encryption sample groups (seig/seam) while preserving other
//     sample groups (such as roll).
//  4. Collapses Apple's duplicate post-decryption sample entries down to one
//     and sets trex.DefaultSampleDescriptionIndex = 1.
//  5. Optionally patches track/movie duration and inserts an edts/elst
//     priming skip according to opts.
func PrepareInit(init *mp4ff.InitSegment, opts ...InitOptions) (InitEncryption, error) {
	if init == nil || init.Moov == nil {
		return InitEncryption{}, errors.New("mp4: init segment has no moov box")
	}
	info := InspectInitEncryption(init)

	if _, err := mp4ff.DecryptInit(init); err != nil {
		return info, fmt.Errorf("mp4: decrypt init: %w", err)
	}
	for _, trak := range init.Moov.Traks {
		if trak.Mdia != nil && trak.Mdia.Minf != nil && trak.Mdia.Minf.Stbl != nil {
			stbl := trak.Mdia.Minf.Stbl
			stbl.Children = FilterEncryptionSampleGroups(stbl.Children)
		}
	}
	CollapseSampleEntries(init)

	var opt InitOptions
	for _, o := range opts {
		if o.DurationSeconds > 0 {
			opt.DurationSeconds = o.DurationSeconds
		}
		if o.PrimingSamples > 0 {
			opt.PrimingSamples = o.PrimingSamples
		}
	}
	if len(init.Moov.Traks) > 0 {
		trak := init.Moov.Traks[0]
		if opt.DurationSeconds > 0 {
			if trak.Mdia != nil && trak.Mdia.Mdhd != nil {
				trak.Mdia.Mdhd.Duration = uint64(math.Round(opt.DurationSeconds * float64(trak.Mdia.Mdhd.Timescale)))
			}
			if mvhd := init.Moov.Mvhd; mvhd != nil {
				mvhdDur := uint64(math.Round(opt.DurationSeconds * float64(mvhd.Timescale)))
				mvhd.Duration = mvhdDur
				if trak.Tkhd != nil {
					trak.Tkhd.Duration = mvhdDur
				}
			}
		}
		if opt.PrimingSamples > 0 {
			SkipPriming(init, trak, opt.PrimingSamples)
		}
	}
	return info, nil
}

// FilterEncryptionSampleGroups removes sbgp/sgpd boxes that describe
// encryption key assignment (grouping type "seig" or "seam"), leaving other
// sample groups (such as "roll") untouched.
func FilterEncryptionSampleGroups(children []mp4ff.Box) []mp4ff.Box {
	out := make([]mp4ff.Box, 0, len(children))
	for _, child := range children {
		switch box := child.(type) {
		case *mp4ff.SbgpBox:
			if box.GroupingType == "seig" || box.GroupingType == "seam" {
				continue
			}
		case *mp4ff.SgpdBox:
			if box.GroupingType == "seig" || box.GroupingType == "seam" {
				continue
			}
		}
		out = append(out, child)
	}
	return out
}

// CollapseSampleEntries reduces sample description tables that hold multiple
// post-decryption entries down to the first entry and normalizes matching
// trex.DefaultSampleDescriptionIndex values to 1.
func CollapseSampleEntries(init *mp4ff.InitSegment) {
	if init == nil || init.Moov == nil {
		return
	}
	for _, trak := range init.Moov.Traks {
		if trak.Mdia == nil || trak.Mdia.Minf == nil || trak.Mdia.Minf.Stbl == nil {
			continue
		}
		stsd := trak.Mdia.Minf.Stbl.Stsd
		if stsd == nil || len(stsd.Children) <= 1 {
			continue
		}
		stsd.Children = stsd.Children[:1]
		stsd.SampleCount = 1
		if init.Moov.Mvex != nil && trak.Tkhd != nil {
			for _, trex := range init.Moov.Mvex.Trexs {
				if trex.TrackID == trak.Tkhd.TrackID {
					trex.DefaultSampleDescriptionIndex = 1
				}
			}
		}
	}
}

// SkipPriming writes an edit list (edts/elst) onto trak starting playback
// prime media-timescale units into the track so gapless players skip encoder
// priming delay. Any existing edts box on trak is replaced.
func SkipPriming(init *mp4ff.InitSegment, trak *mp4ff.TrakBox, prime uint64) {
	if init == nil || init.Moov == nil || trak == nil {
		return
	}
	var length uint64 // movie timescale
	if mvhd := init.Moov.Mvhd; mvhd != nil && trak.Mdia != nil && trak.Mdia.Mdhd != nil && trak.Mdia.Mdhd.Duration > prime {
		mdhd := trak.Mdia.Mdhd
		length = (mdhd.Duration - prime) * uint64(mvhd.Timescale) / uint64(max(mdhd.Timescale, 1))
	}
	elst := &mp4ff.ElstBox{
		Entries: []mp4ff.ElstEntry{{
			SegmentDuration:  length,
			MediaTime:        int64(prime),
			MediaRateInteger: 1,
		}},
	}
	edts := &mp4ff.EdtsBox{
		Elst:     []*mp4ff.ElstBox{elst},
		Children: []mp4ff.Box{elst},
	}
	children := make([]mp4ff.Box, 0, len(trak.Children)+1)
	inserted := false
	for _, c := range trak.Children {
		if _, old := c.(*mp4ff.EdtsBox); old {
			continue
		}
		children = append(children, c)
		if c == mp4ff.Box(trak.Tkhd) {
			children = append(children, edts)
			inserted = true
		}
	}
	if !inserted {
		children = append([]mp4ff.Box{edts}, children...)
	}
	trak.Children, trak.Edts = children, edts
}

// trackTrex returns the trex box for trackID from moov.mvex, falling back to
// the first trex when trackID is not explicitly matched, or nil when moov has
// no mvex/trex boxes.
func trackTrex(moov *mp4ff.MoovBox, trackID uint32) *mp4ff.TrexBox {
	if moov == nil || moov.Mvex == nil || len(moov.Mvex.Trexs) == 0 {
		return nil
	}
	for _, x := range moov.Mvex.Trexs {
		if x.TrackID == trackID {
			return x
		}
	}
	return moov.Mvex.Trexs[0]
}
