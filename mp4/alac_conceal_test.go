package mp4

import (
	"bytes"
	"context"
	"encoding/binary"
	"math"
	"testing"
)

func buildTestEscapePacket(t *testing.T, sampleBits, channels int, left, right []int32, tail4 []byte) []byte {
	t.Helper()
	n := len(left)
	headerBits := 23
	bodyBits := n * channels * sampleBits
	totalBits := headerBits + bodyBits + 3
	pktBytes := (totalBits + 7) / 8
	pkt := make([]byte, pktBytes)

	// Header: elem(3) + inst(4)=0 + unused(12)=0 + hasSize(1)=0 + shift(2)=0 + notCompressed(1)=1
	elem := uint32(0)
	if channels == 2 {
		elem = 1
	}
	hdr := (elem << 20) | 1
	writeALACBits(pkt, 0, hdr, 23)

	mask := uint32((1 << uint(sampleBits)) - 1)
	pos := 23
	for i := 0; i < n; i++ {
		writeALACBits(pkt, pos, uint32(left[i])&mask, sampleBits)
		pos += sampleBits
		if channels == 2 {
			writeALACBits(pkt, pos, uint32(right[i])&mask, sampleBits)
			pos += sampleBits
		}
	}
	// Canonical TYPE_END (111) + zero pad first.
	writeALACBits(pkt, pos, 0b111, 3)

	// Overwrite clear tail if supplied (simulating Apple's glibc free() bug).
	if len(tail4) > 0 {
		copy(pkt[len(pkt)-len(tail4):], tail4)
	}
	return pkt
}

func makeSmoothWave(n, sampleBits int, startIdx int) (left, right []int32) {
	left = make([]int32, n)
	right = make([]int32, n)
	amp := float64(int32(1)<<uint(sampleBits-1)) * 0.45
	for i := 0; i < n; i++ {
		x := float64(startIdx + i)
		lv := amp * (0.6*math.Sin(2*math.Pi*x/47.0) + 0.35*math.Cos(2*math.Pi*x/19.3))
		rv := amp * (0.55*math.Cos(2*math.Pi*x/53.0+0.4) + 0.4*math.Sin(2*math.Pi*x/23.7))
		left[i] = int32(math.Round(lv))
		right[i] = int32(math.Round(rv))
	}
	return left, right
}

func TestConcealALACEscapePacket16BitStereo(t *testing.T) {
	t.Parallel()
	const fl = 4096
	params := ALACParams{
		MaxSamplesPerFrame: fl,
		SampleSize:         16,
		RiceHistoryMult:    40,
		RiceInitialHistory: 10,
		RiceLimit:          14,
		Channels:           2,
	}

	l0, r0 := makeSmoothWave(fl, 16, 0)
	l1, r1 := makeSmoothWave(fl, 16, fl)
	trueL, trueR := l0[fl-1], r0[fl-1]

	// Simulate Apple's glibc heap metadata overwrite (10 40 00 00) on last 4 bytes.
	pkt0 := buildTestEscapePacket(t, 16, 2, l0, r0, []byte{0x10, 0x40, 0x00, 0x00})
	pkt1 := buildTestEscapePacket(t, 16, 2, l1, r1, nil)

	stBefore := InspectALACPacket(pkt0, params)
	if !stBefore.DamagedEscape() {
		t.Fatalf("expected damaged escape before conceal, got %+v", stBefore)
	}

	if ok := ConcealALACEscapePacket(pkt0, pkt1, params); !ok {
		t.Fatalf("ConcealALACEscapePacket returned false")
	}

	stAfter := InspectALACPacket(pkt0, params)
	if !stAfter.CleanTerminator() || stAfter.DamagedEscape() {
		t.Fatalf("expected clean terminator after conceal, got %+v", stAfter)
	}

	gotL, gotR, ch, _, err := readALACEscapePCM(pkt0, &params)
	if err != nil || ch != 2 {
		t.Fatalf("readALACEscapePCM: err=%v ch=%d", err, ch)
	}
	// All earlier 4095 samples must be 100% bit-identical.
	for i := 0; i < fl-1; i++ {
		if gotL[i] != l0[i] || gotR[i] != r0[i] {
			t.Fatalf("intact sample %d modified: got=(%d,%d) want=(%d,%d)", i, gotL[i], gotR[i], l0[i], r0[i])
		}
	}
	// L[last] top 9 bits must match trueL identically.
	if (uint16(gotL[fl-1]) & 0xff80) != (uint16(trueL) & 0xff80) {
		t.Fatalf("L[last] top 9 bits altered: got=0x%04x want=0x%04x", uint16(gotL[fl-1]), uint16(trueL))
	}
	errL := math.Abs(float64(gotL[fl-1] - trueL))
	errR := math.Abs(float64(gotR[fl-1] - trueR))
	if errL > 4 || errR > 4 {
		t.Fatalf("expected smooth wave concealment within 4 LSB, got errL=%.0f errR=%.0f (got=%d,%d true=%d,%d)",
			errL, errR, gotL[fl-1], gotR[fl-1], trueL, trueR)
	}
}

func TestConcealALACEscapePacket24BitStereoAndInvisibleDamage(t *testing.T) {
	t.Parallel()
	const fl = 4096
	params := ALACParams{
		MaxSamplesPerFrame: fl,
		SampleSize:         24,
		RiceHistoryMult:    40,
		RiceInitialHistory: 10,
		RiceLimit:          14,
		Channels:           2,
	}

	l0, r0 := makeSmoothWave(fl, 24, 100)
	l1, r1 := makeSmoothWave(fl, 24, 100+fl)
	trueL, trueR := l0[fl-1], r0[fl-1]

	// Invisible damaged tail: last 9 bits = 111_111101 (valid TYPE_END=111, dirty pad 111101).
	// Specifically byte[-2] LSB = 1, byte[-1] = 0xFD (11_111101).
	pkt0 := buildTestEscapePacket(t, 24, 2, l0, r0, []byte{0x00, 0x10, 0x01, 0xFD})
	pkt1 := buildTestEscapePacket(t, 24, 2, l1, r1, nil)

	stBefore := InspectALACPacket(pkt0, params)
	if !stBefore.InvisibleDamagedEscape() {
		t.Fatalf("expected invisible damaged escape, got %+v", stBefore)
	}

	if ok := ConcealALACEscapePacket(pkt0, pkt1, params); !ok {
		t.Fatalf("ConcealALACEscapePacket returned false on invisible damaged escape")
	}

	stAfter := InspectALACPacket(pkt0, params)
	if !stAfter.CleanTerminator() || stAfter.DamagedEscape() {
		t.Fatalf("expected clean terminator after conceal, got %+v", stAfter)
	}

	gotL, gotR, _, _, err := readALACEscapePCM(pkt0, &params)
	if err != nil {
		t.Fatalf("readALACEscapePCM: %v", err)
	}
	// On 24-bit stereo, L[last] is 100% intact (all 24 bits before clear tail).
	if gotL[fl-1] != trueL {
		t.Fatalf("24-bit L[last] must remain untouched: got=%d want=%d", gotL[fl-1], trueL)
	}
	// Sign bit of R[last] must be preserved.
	if (gotR[fl-1] < 0) != (trueR < 0) {
		t.Fatalf("24-bit R[last] sign bit changed: got=%d want=%d", gotR[fl-1], trueR)
	}
	errR := math.Abs(float64(gotR[fl-1] - trueR))
	if errR > 16 {
		t.Fatalf("expected 24-bit smooth concealment within 16 LSB, got errR=%.0f (got=%d true=%d)", errR, gotR[fl-1], trueR)
	}
}

func TestConcealALACEscapePacketCausalFallbackAtEOF(t *testing.T) {
	t.Parallel()
	const fl = 4096
	params := ALACParams{
		MaxSamplesPerFrame: fl,
		SampleSize:         24,
		RiceHistoryMult:    40,
		RiceInitialHistory: 10,
		RiceLimit:          14,
		Channels:           2,
	}
	l0, r0 := makeSmoothWave(fl, 24, 250)
	trueL, trueR := l0[fl-1], r0[fl-1]
	pkt0 := buildTestEscapePacket(t, 24, 2, l0, r0, []byte{0x10, 0x60, 0x00, 0x00})

	// nil nextPacket exercises causal one-sided AR24 fallback.
	if ok := ConcealALACEscapePacket(pkt0, nil, params); !ok {
		t.Fatalf("expected causal concealment to succeed with nil nextPacket")
	}
	if st := InspectALACPacket(pkt0, params); !st.CleanTerminator() {
		t.Fatalf("expected clean terminator after causal conceal, got %+v", st)
	}
	gotL, gotR, _, _, err := readALACEscapePCM(pkt0, &params)
	if err != nil {
		t.Fatalf("readALACEscapePCM: %v", err)
	}
	if gotL[fl-1] != trueL {
		t.Fatalf("L[last] altered in causal mode: got=%d want=%d", gotL[fl-1], trueL)
	}
	if math.Abs(float64(gotR[fl-1]-trueR)) > 64 {
		t.Fatalf("causal AR24 error too large on smooth wave: got=%d true=%d", gotR[fl-1], trueR)
	}
}

func TestConcealALACEscapePacketGuardsCleanAndNonEscape(t *testing.T) {
	t.Parallel()
	const fl = 4096
	params := ALACParams{
		MaxSamplesPerFrame: fl,
		SampleSize:         16,
		RiceHistoryMult:    40,
		RiceInitialHistory: 10,
		RiceLimit:          14,
		Channels:           2,
	}
	l0, r0 := makeSmoothWave(fl, 16, 0)
	cleanPkt := buildTestEscapePacket(t, 16, 2, l0, r0, nil)
	orig := append([]byte(nil), cleanPkt...)

	if ConcealALACEscapePacket(cleanPkt, nil, params) {
		t.Fatalf("expected clean escape packet to return false")
	}
	if !bytes.Equal(cleanPkt, orig) {
		t.Fatalf("clean escape packet must not be mutated")
	}

	// Excess trailing padding (>8 pad bits) with intact END tag must not alter PCM.
	overPadded := append(append([]byte(nil), cleanPkt...), 0x00)
	overPaddedOrig := append([]byte(nil), overPadded...)
	if ConcealALACEscapePacket(overPadded, nil, params) {
		t.Fatalf("expected over-padded escape packet to return false")
	}
	if !bytes.Equal(overPadded, overPaddedOrig) {
		t.Fatalf("over-padded escape packet must not be mutated")
	}

	// Unsupported sample size (32-bit) must return false without mutating.
	params32 := params
	params32.SampleSize = 32
	if ConcealALACEscapePacket(cleanPkt, nil, params32) {
		t.Fatalf("expected 32-bit escape packet to return false")
	}
}

func TestConcealALACEscapePacketIgnoresCorruptTailOfShortDamagedNextEscape(t *testing.T) {
	t.Parallel()
	const fl = 4096
	params := ALACParams{
		MaxSamplesPerFrame: fl,
		SampleSize:         24,
		RiceHistoryMult:    40,
		RiceInitialHistory: 10,
		RiceLimit:          14,
		Channels:           2,
	}
	l0, r0 := makeSmoothWave(fl, 24, 300)
	trueR := r0[fl-1]
	pkt0 := buildTestEscapePacket(t, 24, 2, l0, r0, []byte{0x10, 0x60, 0x00, 0x00})

	// Build a short 2-sample partial escape frame whose clear tail overwrites
	// sample #2 with extreme garbage; concealment must cap/skip the corrupt tail
	// and fall back cleanly without being pulled toward the extreme garbage.
	var bw concealBitWriter
	// CPE(1), hasSize(1)=1, shift=0, notCompressed(1)=1
	bw.write((1<<20)|(1<<3)|1, 23)
	bw.write(2, 32) // 2 samples
	l1, r1 := makeSmoothWave(2, 24, 300+fl)
	const mask24 = (1 << 24) - 1
	for i := 0; i < 2; i++ {
		bw.write(uint32(l1[i])&mask24, 24)
		bw.write(uint32(r1[i])&mask24, 24)
	}
	bw.write(0b111, 3)
	nextShort := bw.buf
	// Overwrite clear tail (from byte 16 onward) with extreme garbage (0x7F/0x00).
	for i := (len(nextShort) / 16) * 16; i < len(nextShort); i++ {
		nextShort[i] = 0x7F
	}

	if ok := ConcealALACEscapePacket(pkt0, nextShort, params); !ok {
		t.Fatalf("expected concealment to succeed when followed by short damaged escape")
	}
	_, gotR, _, _, err := readALACEscapePCM(pkt0, &params)
	if err != nil {
		t.Fatalf("readALACEscapePCM: %v", err)
	}
	if math.Abs(float64(gotR[fl-1]-trueR)) > 128 {
		t.Fatalf("corrupt short successor biased prediction: got=%d true=%d", gotR[fl-1], trueR)
	}
}

type concealBitWriter struct {
	buf []byte
	pos int
}

func (w *concealBitWriter) write(val uint32, n int) {
	needBytes := (w.pos + n + 7) / 8
	for len(w.buf) < needBytes {
		w.buf = append(w.buf, 0)
	}
	writeALACBits(w.buf, w.pos, val, n)
	w.pos += n
}

func (w *concealBitWriter) writeRiceEscape(x uint32, bps int) {
	// 9 ones + raw bps-bit unsigned scalar (always valid regardless of k).
	w.write(0x1ff, 9)
	w.write(x, bps)
}

func TestDecodeALACPacketPrefixCompressedStereoAndMono(t *testing.T) {
	t.Parallel()
	params := ALACParams{
		MaxSamplesPerFrame: 64,
		SampleSize:         24,
		RiceHistoryMult:    40,
		RiceInitialHistory: 10,
		RiceLimit:          14,
		Channels:           2,
	}

	// Build a synthetic compressed 24-bit stereo packet (extraBits=8, mixBits=2,
	// mixRes=1, order=2, lpcQuant=9) with known residuals and verify exact
	// decodeALACPacketPrefix output against manual ALAC synthesis.
	const n = 32
	const extraBits = 8
	const bps = 24 - extraBits + 1 // 17
	const mixBits = 2
	const mixRes = 1
	const lpcQuant = 9
	coefs0 := []int16{512, 0}
	coefs1 := []int16{256, 128}

	// Signed residuals including both positive and negative values to exercise
	// both branches of adaptive LPC coefficient updates.
	res0 := make([]int32, n)
	res1 := make([]int32, n)
	exL := make([]uint32, n)
	exR := make([]uint32, n)
	for i := 0; i < n; i++ {
		if i%2 == 0 {
			res0[i] = int32(120 + i*7)
			res1[i] = int32(-85 - i*5)
		} else {
			res0[i] = int32(-140 - i*3)
			res1[i] = int32(95 + i*4)
		}
		exL[i] = uint32((i * 13) & 0xff)
		exR[i] = uint32((i*29 + 7) & 0xff)
	}

	var bw concealBitWriter
	// CPE(1), inst(0), unused(12)=0, hasSize(1)=1, unusedBytes(2)=1 (extraBits=8), notCompressed(1)=0
	bw.write((1<<20)|(1<<3)|(1<<1)|0, 23)
	bw.write(n, 32)
	bw.write(mixBits, 8)
	bw.write(mixRes, 8)

	// Channel 0 & 1 LPC headers: predType(4)=0, lpcQuant(4)=9, riceMult(3)=4, order(5)=2
	for ch, cf := range [][]int16{coefs0, coefs1} {
		_ = ch
		bw.write((0<<12)|(lpcQuant<<8)|(4<<5)|uint32(len(cf)), 16)
		for _, c := range cf {
			bw.write(uint32(uint16(c)), 16)
		}
	}
	// Extra bits interleaved (L, R)
	for i := 0; i < n; i++ {
		bw.write(exL[i], extraBits)
		bw.write(exR[i], extraBits)
	}
	encodeZigZag := func(v int32) uint32 {
		if v >= 0 {
			return uint32(v) << 1
		}
		return uint32(-v)<<1 - 1
	}
	// Channel 0 & 1 Rice streams (using 9-one escape scalars with large x so history stays >= 128)
	for _, v := range res0 {
		bw.writeRiceEscape(encodeZigZag(v), bps)
	}
	for _, v := range res1 {
		bw.writeRiceEscape(encodeZigZag(v), bps)
	}
	bw.write(0b111, 3)

	gotL, gotR, ch, err := decodeALACPacketPrefix(bw.buf, &params, 24)
	if err != nil || ch != 2 || len(gotL) != 24 || len(gotR) != 24 {
		t.Fatalf("decodeALACPacketPrefix failed: err=%v ch=%d len=%d/%d", err, ch, len(gotL), len(gotR))
	}

	// Verify against reference synthesis.
	c0 := alacLPCPredict(res0[:24], coefs0, lpcQuant, bps)
	c1 := alacLPCPredict(res1[:24], coefs1, lpcQuant, bps)
	for i := 0; i < 24; i++ {
		wantR := alacSignExtend(((c0[i]-((c1[i]*mixRes)>>mixBits))<<extraBits)|int32(exR[i]), 24)
		wantL := alacSignExtend((((c0[i]-((c1[i]*mixRes)>>mixBits))+c1[i])<<extraBits)|int32(exL[i]), 24)
		if gotL[i] != wantL || gotR[i] != wantR {
			t.Fatalf("sample %d mismatch: got=(%d,%d) want=(%d,%d)", i, gotL[i], gotR[i], wantL, wantR)
		}
	}
}

func buildMinimalALACMP4(t *testing.T, params ALACParams, sampleRate uint32, packets [][]byte) []byte {
	t.Helper()
	box := func(typ string, body []byte) []byte {
		out := make([]byte, 8+len(body))
		binary.BigEndian.PutUint32(out[0:4], uint32(len(out)))
		copy(out[4:8], typ)
		copy(out[8:], body)
		return out
	}

	// alac magic cookie (24 bytes) inside fullbox alac atom
	cookie := make([]byte, 28) // 4 version/flags + 24 ALACSpecificConfig
	binary.BigEndian.PutUint32(cookie[4:8], params.MaxSamplesPerFrame)
	cookie[9] = params.SampleSize
	cookie[10] = params.RiceHistoryMult
	cookie[11] = params.RiceInitialHistory
	cookie[12] = params.RiceLimit
	cookie[13] = params.Channels
	binary.BigEndian.PutUint32(cookie[24:28], sampleRate)
	alacAtom := box("alac", cookie)

	// AudioSampleEntry ('alac'): 28 bytes fixed header + alacAtom
	entryBody := make([]byte, 28+len(alacAtom))
	binary.BigEndian.PutUint16(entryBody[16:18], uint16(params.Channels))
	binary.BigEndian.PutUint16(entryBody[18:20], uint16(params.SampleSize))
	binary.BigEndian.PutUint32(entryBody[24:28], sampleRate<<16)
	copy(entryBody[28:], alacAtom)
	alacEntry := box("alac", entryBody)

	stsdBody := make([]byte, 8+len(alacEntry))
	binary.BigEndian.PutUint32(stsdBody[4:8], 1)
	copy(stsdBody[8:], alacEntry)
	stsd := box("stsd", stsdBody)

	stszBody := make([]byte, 12+4*len(packets))
	binary.BigEndian.PutUint32(stszBody[8:12], uint32(len(packets)))
	for i, p := range packets {
		binary.BigEndian.PutUint32(stszBody[12+4*i:], uint32(len(p)))
	}
	stsz := box("stsz", stszBody)

	stscBody := make([]byte, 20)
	binary.BigEndian.PutUint32(stscBody[4:8], 1)
	binary.BigEndian.PutUint32(stscBody[8:12], 1)
	binary.BigEndian.PutUint32(stscBody[12:16], uint32(len(packets)))
	binary.BigEndian.PutUint32(stscBody[16:20], 1)
	stsc := box("stsc", stscBody)

	ftyp := box("ftyp", []byte("M4A \x00\x00\x00\x00M4A isom"))
	var mdatPayload []byte
	for _, p := range packets {
		mdatPayload = append(mdatPayload, p...)
	}
	mdat := box("mdat", mdatPayload)

	// Place ftyp + mdat + moov (tail moov so chunk offset is deterministic: len(ftyp)+8).
	chunkOff := uint32(len(ftyp) + 8)
	stcoBody := make([]byte, 12)
	binary.BigEndian.PutUint32(stcoBody[4:8], 1)
	binary.BigEndian.PutUint32(stcoBody[8:12], chunkOff)
	stco := box("stco", stcoBody)

	hdlrBody := make([]byte, 24)
	copy(hdlrBody[8:12], "soun")
	hdlr := box("hdlr", hdlrBody)

	stbl := box("stbl", append(append(append(stsd, stsz...), stsc...), stco...))
	minf := box("minf", stbl)
	mdia := box("mdia", append(hdlr, minf...))
	trak := box("trak", mdia)
	moov := box("moov", trak)

	out := make([]byte, 0, len(ftyp)+len(mdat)+len(moov))
	out = append(out, ftyp...)
	out = append(out, mdat...)
	out = append(out, moov...)
	return out
}

func TestRepairALACWithOptionsConcealment(t *testing.T) {
	t.Parallel()
	const fl = 4096
	params := ALACParams{
		MaxSamplesPerFrame: fl,
		SampleSize:         24,
		RiceHistoryMult:    40,
		RiceInitialHistory: 10,
		RiceLimit:          14,
		Channels:           2,
	}
	l0, r0 := makeSmoothWave(fl, 24, 50)
	l1, r1 := makeSmoothWave(fl, 24, 50+fl)
	trueR := r0[fl-1]

	pkt0 := buildTestEscapePacket(t, 24, 2, l0, r0, []byte{0x10, 0x60, 0x00, 0x00})
	pkt1 := buildTestEscapePacket(t, 24, 2, l1, r1, nil)
	mp4Bytes := buildMinimalALACMP4(t, params, 48000, [][]byte{pkt0, pkt1})

	// 1. Default RepairALAC (end_only): must NOT conceal PCM samples.
	endRepaired, endReport, err := RepairALAC(mp4Bytes)
	if err != nil {
		t.Fatalf("RepairALAC: %v", err)
	}
	if endReport.DamagedEscapeFrames != 1 || endReport.PatchedPackets != 1 || endReport.ConcealedEscapeFrames != 0 {
		t.Fatalf("unexpected end_only report: %+v", endReport)
	}

	// 2. Opt-in RepairALACWithOptions (ConcealEscapeSamples: true): conceals + verifies cleanly.
	conRepaired, conReport, err := RepairALACWithOptions(mp4Bytes, ALACRepairOptions{ConcealEscapeSamples: true})
	if err != nil {
		t.Fatalf("RepairALACWithOptions: %v", err)
	}
	if conReport.DamagedEscapeFrames != 1 || conReport.PatchedPackets != 1 || conReport.ConcealedEscapeFrames != 1 {
		t.Fatalf("unexpected concealed report: %+v", conReport)
	}
	if err := VerifyMP4Layout(context.Background(), bytes.NewReader(conRepaired), int64(len(conRepaired))); err != nil {
		t.Fatalf("VerifyMP4Layout failed on concealed MP4: %v", err)
	}

	// Confirm the concealed packet actually moved R[last] close to trueR, unlike end_only.
	layout, err := InspectMP4Layout(bytes.NewReader(conRepaired), int64(len(conRepaired)))
	if err != nil {
		t.Fatalf("InspectMP4Layout: %v", err)
	}
	loc0 := layout.Tracks[0].Samples[0]
	_, endR, _, _, _ := readALACEscapePCM(endRepaired[loc0.Offset:loc0.Offset+int64(loc0.Size)], &params)
	_, conR, _, _, _ := readALACEscapePCM(conRepaired[loc0.Offset:loc0.Offset+int64(loc0.Size)], &params)
	if math.Abs(float64(conR[fl-1]-trueR)) >= math.Abs(float64(endR[fl-1]-trueR))/100 {
		t.Fatalf("expected concealment to dramatically reduce error: endR=%d conR=%d trueR=%d", endR[fl-1], conR[fl-1], trueR)
	}
}
