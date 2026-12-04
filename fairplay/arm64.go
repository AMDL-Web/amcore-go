package fairplay

// arm64 templates.
//
// wrapper-lite captures its template from x86-64 machine state, and the arm64
// build of the same white box keeps its intermediate state in a different frame
// layout, so arm64 cannot produce an x86 template. What the macOS backend can
// capture is the arm64 state itself, and arm64rounds.go holds a Go transcription
// of the round chain it feeds: lifted instruction by instruction from the path a
// real decrypt runs, which is the same path for every block and every sample.
//
// An arm64 template is therefore the white-box table, the frame image at the
// capture site, the registers there, and the base addresses those registers were
// observed against. Decryption is plain Go.

import (
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"sync"
)

const (
	arm64CtxSize   = 0x8000
	arm64FrameSize = 0x20000
)

type arm64Template struct {
	ctx   []byte
	frame []byte
	x     [31]uint64
	bases struct{ sp, ctx, blk uint64 }
}

// arm64Mem is what one lifted block runs against: the template's frame (copied,
// since the block writes to it), the shared table, the block buffer, and the
// registers carried from block to block.
type arm64Mem struct {
	frame                               []byte
	ctx                                 []byte
	blk                                 []byte
	spBase, frameBase, ctxBase, blkBase uint64
	x                                   [31]uint64
	captureR1                           bool
	r1Idx                               [16]byte
}

// parseArm64Template reads the arm64 template shape the macOS backend serves from
// /key: {"arch":"arm64","ctx":…,"frame":…,"x":[…31],"spBase":…,"ctxBase":…,
// "blkBase":…}. ctx and frame are unpadded base64; the registers and bases are
// hex strings, as wrapper-lite writes them.
func parseArm64Template(body []byte) (*arm64Template, error) {
	var raw struct {
		Ctx     *string  `json:"ctx"`
		Frame   *string  `json:"frame"`
		X       []string `json:"x"`
		SpBase  *string  `json:"spBase"`
		CtxBase *string  `json:"ctxBase"`
		BlkBase *string  `json:"blkBase"`
	}
	if err := json.Unmarshal(body, &raw); err != nil {
		return nil, fmt.Errorf("parse arm64 key template: %w", err)
	}
	return parseArm64TemplateFields(raw.Ctx, raw.Frame, raw.X, raw.SpBase, raw.CtxBase, raw.BlkBase)
}

func parseArm64TemplateFields(ctxField, frameField *string, xFields []string, spBase, ctxBase, blkBase *string) (*arm64Template, error) {
	if ctxField == nil || frameField == nil {
		return nil, errors.New("arm64 key template has no ctx or frame")
	}
	if len(xFields) != 31 {
		return nil, fmt.Errorf("arm64 key template has %d registers, want 31", len(xFields))
	}
	ctx, err := decodeBase64(*ctxField)
	if err != nil {
		return nil, fmt.Errorf("decode arm64 key template ctx: %w", err)
	}
	if len(ctx) < arm64CtxSize {
		return nil, fmt.Errorf("arm64 key template ctx is %d bytes, want at least %d", len(ctx), arm64CtxSize)
	}
	frame, err := decodeBase64(*frameField)
	if err != nil {
		return nil, fmt.Errorf("decode arm64 key template frame: %w", err)
	}
	if len(frame) < arm64FrameSize {
		return nil, fmt.Errorf("arm64 key template frame is %d bytes, want at least %d", len(frame), arm64FrameSize)
	}
	t := &arm64Template{ctx: ctx[:arm64CtxSize], frame: frame[:arm64FrameSize]}
	for i, s := range xFields {
		v, err := parseRegister64(s)
		if err != nil {
			return nil, fmt.Errorf("arm64 key template x%d: %w", i, err)
		}
		t.x[i] = v
	}
	for _, r := range []struct {
		name string
		val  *string
		dst  *uint64
	}{{"spBase", spBase, &t.bases.sp}, {"ctxBase", ctxBase, &t.bases.ctx}, {"blkBase", blkBase, &t.bases.blk}} {
		if r.val == nil {
			continue
		}
		v, err := strconv.ParseUint(strings.TrimPrefix(strings.TrimSpace(*r.val), "0x"), 16, 64)
		if err != nil {
			return nil, fmt.Errorf("arm64 key template %s: %w", r.name, err)
		}
		*r.dst = v
	}
	return t, nil
}

// scratchFrame is one frame image the lifted chain can work on. The chain writes
// to its frame, so each sample needs one of its own; buffers are pooled, and a
// buffer only needs a full copy the first time a template uses it — afterwards
// restoring the slots the block writes is enough.
type scratchFrame struct {
	frame []byte
	owner *arm64Template
}

var framePool = sync.Pool{New: func() any { return &scratchFrame{frame: make([]byte, arm64FrameSize)} }}

// decryptSampleArm64 runs sample's whole blocks through the lifted chain. Each
// call starts from the template's frame and registers; the block buffer is the
// sample itself, which the chain rewrites in place.
func (t *Template) decryptSampleArm64(sample []byte) {
	n := len(sample) / 16
	if n == 0 {
		return
	}
	a := t.arm64
	scratch := framePool.Get().(*scratchFrame)
	frame := scratch.frame
	if scratch.owner != a {
		copy(frame, a.frame)
		scratch.owner = a
	} else {
		for _, off := range arm64FrameWritten {
			copy(frame[off:off+8], a.frame[off:off+8])
		}
	}
	m := arm64Mem{
		frame:     frame,
		ctx:       a.ctx,
		blk:       sample[:n*16],
		spBase:    a.bases.sp,
		frameBase: a.bases.sp,
		ctxBase:   a.bases.ctx,
		blkBase:   a.bases.blk,
		x:         a.x,
	}
	for i := 0; i < n; i++ {
		arm64Block(&m)
	}
	framePool.Put(scratch)
}

// parseRegister64 reads a hex register or address; the arm64 state holds full
// 64-bit pointers, unlike the x86 template's low-32-bit entries.
func parseRegister64(s string) (uint64, error) {
	return strconv.ParseUint(strings.TrimPrefix(strings.TrimSpace(s), "0x"), 16, 64)
}
