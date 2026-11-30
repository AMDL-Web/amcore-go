package fairplay

import (
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"strings"
)

const (
	ctxSize = 0x8000
	// stateSize is the minimum decoded length of the state field. Slot values
	// sit at stateSize-offset, counted back from this boundary.
	stateSize = 0x2000
)

// ctxTable holds the template's ctx bytes twice: as bytes for ctxb and as
// little-endian words at every 4-aligned offset for t4, so a word read is one
// load instead of four byte loads.
type ctxTable struct {
	b [ctxSize]byte
	w [ctxWords]uint32
}

const ctxWords = ctxSize / 4

type r1Entry struct{ rdx, rcx, rax, r9, rbp uint32 }

// Template is a parsed white-box decryption template for one content key. It
// is never modified after ParseTemplate returns.
type Template struct {
	ctx    ctxTable
	stInit state
	r1     r1Entry
	// arm64 is set for a template captured from the arm64 runtime, whose frame
	// layout cannot be expressed as an x86 template; its rounds are lifted in
	// arm64rounds.go and its state is described by arm64.go.
	arm64 *arm64Template
}

// stSlots are the kdContext offsets the state field carries, copied from
// ST_SLOTS in Temari src/template.rs. Offsets at or above stSize are never read
// by the rounds and are skipped, as upstream does.
var stSlots = [...]uint16{
	0x30, 0x40, 0x48, 0x50, 0x58, 0x5a, 0x60, 0x68, 0x70, 0x72, 0x78, 0x80, 0x88, 0x90, 0x96,
	0x98, 0xa0, 0xb0, 0xc0, 0xc8, 0xd0, 0xd8, 0xe0, 0xe8, 0xf0, 0xf8, 0x100, 0x104, 0x108,
	0x112, 0x118, 0x120, 0x130, 0x144, 0x150, 0x152, 0x158, 0x160, 0x168, 0x170, 0x178,
	0x180, 0x188, 0x190, 0x192, 0x198, 0x1a0, 0x1a8, 0x1b0, 0x1b8, 0x1c0, 0x200, 0x208,
	0x210, 0x216, 0x218, 0x220, 0x224, 0x228, 0x230, 0x232, 0x238, 0x240, 0x248, 0x250,
	0x256, 0x258, 0x260, 0x264, 0x268, 0x270, 0x280, 0x288, 0x290, 0x298, 0x2a0, 0x2a8,
	0x2b0, 0x2b8, 0x2c0, 0x2c8, 0x2d0, 0x2d8, 0x2e0, 0x2e8, 0x2f0, 0x2f8, 0x300, 0x304,
	0x308, 0x310, 0x318, 0x320, 0x328, 0x330, 0x336, 0x338, 0x340, 0x344, 0x348, 0x350,
	0x352, 0x358, 0x360, 0x368, 0x370, 0x376, 0x378, 0x380, 0x384, 0x388, 0x390, 0x392,
	0x398, 0x3b0, 0x3b8, 0x3c0, 0x3c8, 0x3d0, 0x3e0, 0x3e8, 0x3f8, 0x400, 0x408, 0x410,
	0x416, 0x418, 0x420, 0x424, 0x428, 0x430, 0x432, 0x440, 0x448, 0x450, 0x460, 0x468,
	0x470, 0x478, 0x480, 0x488, 0x490, 0x4d8, 0x4e0, 0x4e8, 0x4f0, 0x4f8, 0x500, 0x508,
	0x510, 0x512, 0x518, 0x520, 0x528, 0x530, 0x536, 0x538, 0x540, 0x548, 0x550, 0x552,
	0x558, 0x560, 0x568, 0x570, 0x576, 0x578, 0x580, 0x584, 0x588, 0x590, 0x592, 0x598,
	0x5a0, 0x5a8, 0x5b0, 0x5b8, 0x5c0, 0x5c8, 0x5d8, 0x5e8, 0x5f0, 0x5f8, 0x600, 0x608,
	0x610, 0x616, 0x618, 0x620, 0x624, 0x628, 0x638, 0x640, 0x648, 0x656, 0x658, 0x660,
	0x664, 0x668, 0x670, 0x672, 0x678, 0x680, 0x688, 0x690, 0x696, 0x698, 0x6a8, 0x6b0,
	0x6b8, 0x6c0, 0x6c8, 0x6d8, 0x6e0, 0x6e8, 0x6f0, 0x6f8, 0x700, 0x708, 0x720, 0x728,
	0x736, 0x740, 0x752, 0x760, 0x768, 0x770, 0x778, 0x780, 0x792, 0x816, 0x824, 0x872,
	0x912, 0x944, 0x952, 0x960, 0x992, 0x1040, 0x1088, 0x1328, 0x1360, 0x1368, 0x1384,
	0x1408, 0x1416, 0x1424, 0x1432, 0x1440, 0x1448, 0x1456, 0x1480, 0x1512, 0x1528,
	0x1536, 0x1552, 0x1560, 0x1568, 0x1576, 0x1632, 0x1704, 0x1720, 0x1760,
}

// ParseTemplate parses one wrapper-lite /key response body (the data object:
// ctx, state, rcx, rax, rdx, r9, rbp) into an immutable template. As in
// Temari, ctx and state are required and a missing register reads as zero.
func ParseTemplate(body []byte) (*Template, error) {
	var arch struct {
		Arch string `json:"arch"`
	}
	if err := json.Unmarshal(body, &arch); err != nil {
		return nil, fmt.Errorf("parse key template: %w", err)
	}
	if arch.Arch == "arm64" {
		t, err := parseArm64Template(body)
		if err != nil {
			return nil, err
		}
		return &Template{arm64: t}, nil
	}
	var raw struct {
		Ctx   *string `json:"ctx"`
		State *string `json:"state"`
		Rcx   *string `json:"rcx"`
		Rax   *string `json:"rax"`
		Rdx   *string `json:"rdx"`
		R9    *string `json:"r9"`
		Rbp   *string `json:"rbp"`
	}
	if err := json.Unmarshal(body, &raw); err != nil {
		return nil, fmt.Errorf("parse key template: %w", err)
	}
	if raw.Ctx == nil {
		return nil, errors.New("key template has no ctx field")
	}
	if raw.State == nil {
		return nil, errors.New("key template has no state field")
	}
	ctx, err := decodeBase64(*raw.Ctx)
	if err != nil {
		return nil, fmt.Errorf("decode key template ctx: %w", err)
	}
	if len(ctx) < ctxSize {
		return nil, fmt.Errorf("key template ctx is %d bytes, want at least %d", len(ctx), ctxSize)
	}
	st, err := decodeBase64(*raw.State)
	if err != nil {
		return nil, fmt.Errorf("decode key template state: %w", err)
	}
	if len(st) < stateSize {
		return nil, fmt.Errorf("key template state is %d bytes, want at least %d", len(st), stateSize)
	}

	t := &Template{}
	copy(t.ctx.b[:], ctx)
	for i := range t.ctx.w {
		t.ctx.w[i] = binary.LittleEndian.Uint32(t.ctx.b[4*i:])
	}
	for _, off := range stSlots {
		if int(off) >= stSize {
			continue
		}
		pos := stateSize - int(off)
		t.stInit[off] = binary.LittleEndian.Uint32(st[pos : pos+4])
	}
	for _, r := range []struct {
		name string
		val  *string
		dst  *uint32
	}{
		{"rcx", raw.Rcx, &t.r1.rcx},
		{"rax", raw.Rax, &t.r1.rax},
		{"rdx", raw.Rdx, &t.r1.rdx},
		{"r9", raw.R9, &t.r1.r9},
		{"rbp", raw.Rbp, &t.r1.rbp},
	} {
		if r.val == nil {
			continue
		}
		v, err := parseRegister(*r.val)
		if err != nil {
			return nil, fmt.Errorf("key template %s: %w", r.name, err)
		}
		*r.dst = v
	}
	return t, nil
}

// parseRegister reads a hex register value. r9 and rbp arrive as 64-bit
// pointers; only their low 32 bits feed the rounds.
func parseRegister(s string) (uint32, error) {
	s = strings.TrimPrefix(strings.TrimSpace(s), "0x")
	v, err := strconv.ParseUint(s, 16, 64)
	if err != nil {
		return 0, err
	}
	return uint32(v), nil
}

// decodeBase64 accepts standard base64 with or without padding, as Temari's
// decoder does.
func decodeBase64(s string) ([]byte, error) {
	return base64.RawStdEncoding.DecodeString(strings.TrimRight(s, "="))
}
