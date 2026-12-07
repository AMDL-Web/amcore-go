package mp4

import (
	"math/rand/v2"
	"os/exec"
	"testing"
	"unsafe"
)

func TestALACRiceHotAsmParityExhaustive(t *testing.T) {
	rng := rand.New(rand.NewPCG(20261207, 1337))

	check := func(name string, buf []byte, pos, rem, bps, limit int, history, riceMult uint32) {
		t.Helper()
		fastBitLimit := (len(buf) - 8) * 8
		basePtr := unsafe.Pointer(unsafe.SliceData(buf))
		wPos, wRem, wHist, wZero := skipALACRiceHotPureGo(basePtr, pos, fastBitLimit, rem, bps, limit, history, riceMult)
		gPos, gRem, gHist, gZero := skipALACRiceHot(basePtr, pos, fastBitLimit, rem, bps, limit, history, riceMult)
		if gPos != wPos || gRem != wRem || gHist != wHist || gZero != wZero {
			t.Fatalf("%s mismatch (pos=%d fastLimit=%d rem=%d bps=%d limit=%d hist=%#x mult=%#x):\n  got  =(pos=%d rem=%d hist=%#x zero=%v)\n  want =(pos=%d rem=%d hist=%#x zero=%v)",
				name, pos, fastBitLimit, rem, bps, limit, history, riceMult,
				gPos, gRem, gHist, gZero, wPos, wRem, wHist, wZero)
		}
	}

	// 1. Entry boundary conditions: rem <= 0, pos > fastBitLimit, pos == fastBitLimit.
	minBuf := make([]byte, 8)
	for _, pos := range []int{0, 1, 7, 8} {
		for _, rem := range []int{-1, 0, 1, 2, 5} {
			check("minbuf", minBuf, pos, rem, 16, 14, 10, 40)
		}
	}

	// 2. Extreme bit patterns across bps, limit, bit offsets, and uint32 wraparound edges.
	patterns := [][]byte{
		make([]byte, 64),
		func() []byte {
			b := make([]byte, 64)
			for i := range b {
				b[i] = 0xff
			}
			return b
		}(),
		func() []byte {
			b := make([]byte, 64)
			for i := range b {
				b[i] = 0xfe
			}
			return b
		}(),
		func() []byte {
			b := make([]byte, 64)
			for i := range b {
				b[i] = 0xaa
			}
			return b
		}(),
		func() []byte {
			b := make([]byte, 64)
			for i := range b {
				b[i] = 0x55
			}
			return b
		}(),
		func() []byte {
			b := make([]byte, 64)
			for i := range b {
				b[i] = 0x7f
			}
			return b
		}(),
		func() []byte {
			// Exact ones=8 (0xff, 0x00) and ones=9 (0xff, 0x80) escape boundary.
			b := make([]byte, 64)
			for i := 0; i < len(b); i += 2 {
				b[i] = 0xff
				if (i/2)%2 == 0 {
					b[i+1] = 0x00
				} else {
					b[i+1] = 0x80
				}
			}
			return b
		}(),
	}
	histories := []uint32{0, 1, 127, 128, 511, 512, 0xffff, 0x10000, 0x7fffffff, 0x80000000, 0xfffffa00, 0xffffffff}
	mults := []uint32{0, 1, 40, 446, 0x10000, 0xffffffff}

	for pi, buf := range patterns {
		for _, bps := range []int{1, 2, 8, 16, 17, 24, 25, 31, 32} {
			for _, limit := range []int{1, 2, 7, 14, 23, 30, 31} {
				for bitOff := 0; bitOff < 8; bitOff++ {
					h := histories[(pi+bps+limit+bitOff)%len(histories)]
					m := mults[(pi+bps+bitOff)%len(mults)]
					check("pattern", buf, bitOff, 200, bps, limit, h, m)
				}
			}
		}
	}

	// 3. Exhaustive sweep over all bps (1..32) and limit (1..31) on random data.
	randBuf := make([]byte, 256)
	for i := range randBuf {
		randBuf[i] = byte(rng.Uint32())
	}
	for bps := 1; bps <= 32; bps++ {
		for limit := 1; limit <= 31; limit++ {
			check("sweep", randBuf, rng.IntN(16), 300, bps, limit, histories[rng.IntN(len(histories))], mults[rng.IntN(len(mults))])
		}
	}

	// 4. Random fuzz: 10,000 trials covering normal ALAC ranges and full uint32 wraparound.
	fuzzBuf := make([]byte, 512)
	for trial := range 10000 {
		n := 8 + rng.IntN(len(fuzzBuf)-8)
		sub := fuzzBuf[:n]
		for i := 0; i < n; i++ {
			sub[i] = byte(rng.Uint32())
		}
		pos := rng.IntN((n-8)*8 + 8)
		rem := rng.IntN(500)
		bps := 1 + rng.IntN(32)
		limit := 1 + rng.IntN(31)
		var hist, mult uint32
		if trial%4 == 0 {
			hist = rng.Uint32()
			mult = rng.Uint32()
		} else {
			hist = uint32(rng.IntN(0x20000))
			mult = uint32(rng.IntN(512))
		}
		check("fuzz", sub, pos, rem, bps, limit, hist, mult)
	}
}

type alacRiceBlock struct {
	pkt      []byte
	pos      int
	samples  int
	bps      int
	limit    int
	initHist uint32
	riceMult uint32
}

func extractALACRiceBlocks(b *testing.B, durationSec string, sampleRate int, sampleFmt string) ([]alacRiceBlock, int64) {
	b.Helper()
	raw := generateRichALACFixture(b, durationSec, sampleRate, sampleFmt, 2)
	pkts, params := extractALACPacketsFromFMP4(b, raw)
	var blocks []alacRiceBlock
	var totalBytes int64
	for _, pkt := range pkts {
		totalBytes += int64(len(pkt))
		br := fastALACBitReader{buf: pkt, totalBits: len(pkt) * 8}
		elem, err := br.read(3)
		if err != nil || elem != 1 {
			continue
		}
		if err := br.skip(16); err != nil {
			continue
		}
		flags, err := br.read(4)
		if err != nil || flags&1 != 0 {
			continue
		}
		outS := params.MaxSamplesPerFrame
		if (flags>>3)&1 != 0 {
			outS, err = br.read(32)
			if err != nil {
				continue
			}
		}
		extra := int((flags>>1)&3) << 3
		bps := int(params.SampleSize) - extra + 1
		if err := br.skip(16); err != nil {
			continue
		}
		var mults [2]uint32
		ok := true
		for ch := 0; ch < 2; ch++ {
			hdr, err := br.read(16)
			if err != nil {
				ok = false
				break
			}
			if err := br.skip(int(hdr&0x1f) * 16); err != nil {
				ok = false
				break
			}
			mults[ch] = ((hdr >> 5) & 0x07) * uint32(params.RiceHistoryMult) / 4
		}
		if !ok {
			continue
		}
		if extra != 0 {
			if err := br.skip(int(outS) * 2 * extra); err != nil {
				continue
			}
		}
		pos := br.pos
		for ch := 0; ch < 2; ch++ {
			blocks = append(blocks, alacRiceBlock{
				pkt:      pkt,
				pos:      pos,
				samples:  int(outS),
				bps:      bps,
				limit:    int(params.RiceLimit),
				initHist: uint32(params.RiceInitialHistory),
				riceMult: mults[ch],
			})
			nextPos, err := skipALACRiceFast(pkt, pos, len(pkt)*8, int(outS), bps, mults[ch], &params)
			if err != nil {
				break
			}
			pos = nextPos
		}
	}
	return blocks, totalBytes
}

func BenchmarkSkipALACRiceHot(b *testing.B) {
	if _, err := exec.LookPath("ffmpeg"); err != nil {
		b.Skip("ffmpeg not available")
	}
	variants := []struct {
		name string
		fn   func(unsafe.Pointer, int, int, int, int, int, uint32, uint32) (int, int, uint32, bool)
	}{
		{"purego", skipALACRiceHotPureGo},
		{"active", skipALACRiceHot},
	}

	for _, tc := range []struct {
		name       string
		sampleRate int
		sampleFmt  string
	}{
		{"44.1k-16b", 44100, "s16p"},
		{"96k-24b", 96000, "s32p"},
		{"192k-24b", 192000, "s32p"},
	} {
		blocks, totalBytes := extractALACRiceBlocks(b, "6", tc.sampleRate, tc.sampleFmt)
		for _, v := range variants {
			b.Run(tc.name+"/"+v.name, func(b *testing.B) {
				b.SetBytes(totalBytes)
				b.ReportAllocs()
				var sink int
				for b.Loop() {
					for i := range blocks {
						blk := &blocks[i]
						fl := (len(blk.pkt) - 8) * 8
						if fl < 0 {
							continue
						}
						p, _, _, _ := v.fn(
							unsafe.Pointer(unsafe.SliceData(blk.pkt)),
							blk.pos, fl, blk.samples, blk.bps, blk.limit,
							blk.initHist, blk.riceMult,
						)
						sink += p
					}
				}
				if sink == 0 {
					b.Fatal("unexpected zero sink")
				}
			})
		}
	}
}
