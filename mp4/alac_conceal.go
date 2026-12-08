package mp4

import (
	"errors"
	"fmt"
	"math"
	"math/bits"
)

const (
	concealARHalfOrder  = 24
	concealARTrainWin   = 512
	concealMinEscapeLen = 64
)

// ConcealALACEscapePacket performs perceptually lossless (lossy) single-sample
// error concealment on an upstream-damaged Apple Music ALAC uncompressed escape
// frame (notCompressed=1) whose trailing CBCS clear tail was overwritten with
// heap metadata.
//
// Using raw PCM samples already present at the tail of packet and (when
// nextPacket is non-nil) up to 24 decoded prefix samples from nextPacket, it
// fits a two-sided ridge-regularized autoregressive (AR) predictor (jointly
// conditioned on the intact final left-channel sample on 24-bit stereo frames),
// clamps the estimate into the exact integer interval fixed by any intact high
// bits before the 16-byte CBCS block boundary, rewrites only the lost tail
// sample bits, and normalizes the 3-bit TYPE_END (0b111) terminator and
// trailing zero padding.
//
// When nextPacket is nil, empty, or cannot be prefix-decoded (for example on
// the final packet of a track), concealment falls back to causal one-sided AR
// prediction using packet alone.
//
// Concealment suppresses audible heap-garbage impulse clicks, not bit-perfect
// original samples. Callers must still record and surface upstream ALAC damage.
//
// Returns true when packet was a damaged escape frame whose final sample was
// concealed and terminated cleanly. Returns false without modifying clean or
// non-escape packets (or unsupported bit depths / layouts).
func ConcealALACEscapePacket(packet, nextPacket []byte, params ALACParams) bool {
	st := inspectALACPacket(packet, &params)
	if !st.DamagedEscape() || st.TrailingPadBits < 0 || st.TrailingPadBits > 8 {
		return false
	}
	sampleBits := int(params.SampleSize)
	if sampleBits != 16 && sampleBits != 24 {
		return false
	}

	escL, escR, channels, bodyStartBit, err := readALACEscapePCM(packet, &params)
	if err != nil || len(escL) < concealMinEscapeLen {
		return false
	}
	if channels != 1 && channels != 2 {
		return false
	}
	if bodyStartBit+len(escL)*channels*sampleBits != st.BodyEndBit {
		return false
	}

	// Apple's FairPlay CBCS server bug overwrites the unencrypted clear tail
	// starting at the last 16-byte boundary. Verify that only the final sample
	// frame (L/R[last]) intersects that tail so we never alter intact samples.
	clearTailStartBit := (len(packet) / 16) * 16 * 8
	lastSampleStartBit := st.BodyEndBit - channels*sampleBits
	if clearTailStartBit < lastSampleStartBit || clearTailStartBit >= st.BodyEndBit {
		return false
	}

	intactHighL := clampInt(clearTailStartBit-lastSampleStartBit, 0, sampleBits)
	intactHighR := 0
	if channels == 2 {
		rStartBit := st.BodyEndBit - sampleBits
		intactHighR = clampInt(clearTailStartBit-rStartBit, 0, sampleBits)
	}
	if intactHighL >= sampleBits && (channels == 1 || intactHighR >= sampleBits) {
		return false
	}

	// Optionally decode only the first concealARHalfOrder intact samples of nextPacket.
	var nextL, nextR []int32
	if len(nextPacket) > 0 {
		nextKeep := concealARHalfOrder
		// If nextPacket is itself a short damaged escape frame, cap prefix
		// decoding to whole sample frames strictly before its CBCS clear tail
		// so corrupted trailing samples never bias the predictor.
		if nst := inspectALACPacket(nextPacket, &params); nst.DamagedEscape() {
			nextClearStartBit := (len(nextPacket) / 16) * 16 * 8
			nextHeaderBits := 23
			if len(nextPacket) >= 3 && (nextPacket[2]>>4)&1 != 0 {
				nextHeaderBits = 55
			}
			intactNext := (nextClearStartBit - nextHeaderBits) / (channels * sampleBits)
			if intactNext < nextKeep {
				nextKeep = intactNext
			}
		}
		if nextKeep > 0 {
			if nl, nr, nextCh, err := decodeALACPacketPrefix(nextPacket, &params, nextKeep); err == nil && nextCh == channels && len(nl) > 0 {
				nextL, nextR = nl, nr
			}
		}
	}

	// Build a compact local window: tail of escape frame + decoded next prefix.
	tailLen := concealARTrainWin + 2*concealARHalfOrder + 4
	if tailLen > len(escL) {
		tailLen = len(escL)
	}
	start := len(escL) - tailLen
	bufL := make([]int32, 0, tailLen+len(nextL))
	bufL = append(bufL, escL[start:]...)
	bufL = append(bufL, nextL...)
	cIdx := len(escL) - 1 - start

	var bufR []int32
	if channels == 2 {
		bufR = make([]int32, 0, tailLen+len(nextR))
		bufR = append(bufR, escR[start:]...)
		bufR = append(bufR, nextR...)
	}

	newL := bufL[cIdx]
	if intactHighL < sampleBits {
		predL := predictBoundarySample(bufL, cIdx, len(nextL), nil, false)
		newL = clampConcealIntactBits(predL, bufL[cIdx], sampleBits, intactHighL)
	}

	var newR int32
	if channels == 2 {
		newR = bufR[cIdx]
		if intactHighR < sampleBits {
			// On 24-bit stereo escape frames, L[last] is 100% intact and provides
			// strong simultaneous stereo correlation for predicting R[last].
			useCrossCenter := intactHighL >= sampleBits
			var cross []int32
			if useCrossCenter {
				cross = bufL
			}
			predR := predictBoundarySample(bufR, cIdx, len(nextR), cross, useCrossCenter)
			newR = clampConcealIntactBits(predR, bufR[cIdx], sampleBits, intactHighR)
		}
	}

	mask := uint32((1 << uint(sampleBits)) - 1)
	if intactHighL < sampleBits {
		writeALACBits(packet, lastSampleStartBit, uint32(newL)&mask, sampleBits)
	}
	if channels == 2 && intactHighR < sampleBits {
		writeALACBits(packet, st.BodyEndBit-sampleBits, uint32(newR)&mask, sampleBits)
	}
	return patchALACTerminator(packet, 0, len(packet), st.BodyEndBit)
}

func predictBoundarySample(sig []int32, cIdx, rightAvail int, cross []int32, useCrossCenter bool) float64 {
	if rightAvail >= 2 {
		halfOrder := concealARHalfOrder
		if rightAvail < halfOrder {
			halfOrder = rightAvail
		}
		if halfOrder > (cIdx-4)/4 {
			halfOrder = (cIdx - 4) / 4
		}
		if halfOrder >= 2 {
			if pred, ok := fitTwoSidedAR(sig, cIdx, halfOrder, concealARTrainWin, cross, useCrossCenter); ok {
				return pred
			}
		}
		return 0.5 * float64(sig[cIdx-1]+sig[cIdx+1])
	}

	order := concealARHalfOrder
	if order > (cIdx-4)/2 {
		order = (cIdx - 4) / 2
	}
	if order >= 2 {
		if pred, ok := fitCausalAR(sig, cIdx, order, concealARTrainWin, cross, useCrossCenter); ok {
			return pred
		}
	}
	return float64(sig[cIdx-1])
}

func fitTwoSidedAR(sig []int32, center, halfOrder, win int, cross []int32, useCrossCenter bool) (float64, bool) {
	p := halfOrder
	var crossOffs []int
	if cross != nil && useCrossCenter {
		// Use available symmetric offsets around center (capped by right side).
		if center+2 < len(cross) {
			crossOffs = []int{-2, -1, 0, 1, 2}
		} else if center+1 < len(cross) {
			crossOffs = []int{-1, 0, 1}
		} else {
			crossOffs = []int{-1, 0}
		}
	}
	dim := 2*p + len(crossOffs)
	lo := center - win
	if lo < p+2 {
		lo = p + 2
	}
	// Train strictly on intact left-side escape samples [lo .. center-p) so
	// nextPacket only needs `p` decoded samples for evaluation.
	hi := center - p
	if hi-lo < dim+4 {
		return 0, false
	}

	xtx := make([]float64, dim*dim)
	xty := make([]float64, dim)
	feat := make([]float64, dim)

	for t := lo; t < hi; t++ {
		idx := 0
		for d := 1; d <= p; d++ {
			feat[idx] = float64(sig[t-d])
			idx++
		}
		for d := 1; d <= p; d++ {
			feat[idx] = float64(sig[t+d])
			idx++
		}
		for _, co := range crossOffs {
			feat[idx] = float64(cross[t+co])
			idx++
		}
		y := float64(sig[t])
		for i := 0; i < dim; i++ {
			fi := feat[i]
			xty[i] += fi * y
			row := i * dim
			for j := i; j < dim; j++ {
				xtx[row+j] += fi * feat[j]
			}
		}
	}

	w, ok := solveRidgeNormal(xtx, xty, dim)
	if !ok {
		return 0, false
	}

	idx := 0
	for d := 1; d <= p; d++ {
		feat[idx] = float64(sig[center-d])
		idx++
	}
	for d := 1; d <= p; d++ {
		feat[idx] = float64(sig[center+d])
		idx++
	}
	for _, co := range crossOffs {
		feat[idx] = float64(cross[center+co])
		idx++
	}
	var pred float64
	for i := 0; i < dim; i++ {
		pred += w[i] * feat[i]
	}
	if math.IsNaN(pred) || math.IsInf(pred, 0) {
		return 0, false
	}
	return pred, true
}

func fitCausalAR(sig []int32, center, order, win int, cross []int32, useCrossCenter bool) (float64, bool) {
	var crossOffs []int
	if cross != nil && useCrossCenter {
		crossOffs = []int{-2, -1, 0}
	}
	dim := order + len(crossOffs)
	lo := center - win
	if lo < order+2 {
		lo = order + 2
	}
	if center-lo < dim+4 {
		return 0, false
	}

	xtx := make([]float64, dim*dim)
	xty := make([]float64, dim)
	feat := make([]float64, dim)

	for t := lo; t < center; t++ {
		for d := 0; d < order; d++ {
			feat[d] = float64(sig[t-1-d])
		}
		for j, co := range crossOffs {
			feat[order+j] = float64(cross[t+co])
		}
		y := float64(sig[t])
		for i := 0; i < dim; i++ {
			fi := feat[i]
			xty[i] += fi * y
			row := i * dim
			for j := i; j < dim; j++ {
				xtx[row+j] += fi * feat[j]
			}
		}
	}

	w, ok := solveRidgeNormal(xtx, xty, dim)
	if !ok {
		return 0, false
	}

	for d := 0; d < order; d++ {
		feat[d] = float64(sig[center-1-d])
	}
	for j, co := range crossOffs {
		feat[order+j] = float64(cross[center+co])
	}
	var pred float64
	for i := 0; i < dim; i++ {
		pred += w[i] * feat[i]
	}
	if math.IsNaN(pred) || math.IsInf(pred, 0) {
		return 0, false
	}
	return pred, true
}

func solveRidgeNormal(xtx, xty []float64, dim int) ([]float64, bool) {
	var trace float64
	for i := 0; i < dim; i++ {
		for j := 0; j < i; j++ {
			xtx[i*dim+j] = xtx[j*dim+i]
		}
		trace += xtx[i*dim+i]
	}
	ridge := 1e-6 * (trace / float64(dim))
	if ridge < 1e-3 {
		ridge = 1e-3
	}
	for i := 0; i < dim; i++ {
		xtx[i*dim+i] += ridge
	}

	// Gauss-Jordan elimination with partial pivoting on augmented [dim x (dim+1)].
	stride := dim + 1
	aug := make([]float64, dim*stride)
	for i := 0; i < dim; i++ {
		copy(aug[i*stride:i*stride+dim], xtx[i*dim:(i+1)*dim])
		aug[i*stride+dim] = xty[i]
	}

	for col := 0; col < dim; col++ {
		piv := col
		maxVal := math.Abs(aug[col*stride+col])
		for r := col + 1; r < dim; r++ {
			if v := math.Abs(aug[r*stride+col]); v > maxVal {
				maxVal = v
				piv = r
			}
		}
		if maxVal < 1e-12 || math.IsNaN(maxVal) {
			return nil, false
		}
		if piv != col {
			for j := col; j < stride; j++ {
				aug[col*stride+j], aug[piv*stride+j] = aug[piv*stride+j], aug[col*stride+j]
			}
		}
		inv := 1.0 / aug[col*stride+col]
		cRow := col * stride
		for j := col; j < stride; j++ {
			aug[cRow+j] *= inv
		}
		for r := 0; r < dim; r++ {
			if r == col {
				continue
			}
			rRow := r * stride
			f := aug[rRow+col]
			if f == 0 {
				continue
			}
			for j := col; j < stride; j++ {
				aug[rRow+j] -= f * aug[cRow+j]
			}
		}
	}

	w := make([]float64, dim)
	for i := 0; i < dim; i++ {
		w[i] = aug[i*stride+dim]
	}
	return w, true
}

func clampConcealIntactBits(pred float64, refVal int32, sampleBits, intactHigh int) int32 {
	if intactHigh >= sampleBits {
		return refVal
	}
	if intactHigh <= 0 {
		minV := -(int32(1) << uint(sampleBits-1))
		maxV := (int32(1) << uint(sampleBits-1)) - 1
		p := int32(math.Round(pred))
		if p < minV {
			return minV
		}
		if p > maxV {
			return maxV
		}
		return p
	}
	mask := uint32((1 << uint(sampleBits)) - 1)
	lost := uint(sampleBits - intactHigh)
	loMask := uint32((1 << lost) - 1)
	hiMask := mask ^ loMask
	fixedHi := uint32(refVal) & hiMask
	loS := alacSignExtend(int32(fixedHi), sampleBits)
	hiS := loS + int32(loMask)
	p := int32(math.Round(pred))
	if p < loS {
		return loS
	}
	if p > hiS {
		return hiS
	}
	return p
}

func alacSignExtend(v int32, nbits int) int32 {
	shift := uint(32 - nbits)
	return (v << shift) >> shift
}

func clampInt(v, lo, hi int) int {
	if v < lo {
		return lo
	}
	if v > hi {
		return hi
	}
	return v
}

func writeALACBits(buf []byte, bitPos int, val uint32, n int) {
	for i := 0; i < n; i++ {
		bit := (val >> uint(n-1-i)) & 1
		pos := bitPos + i
		bidx := pos >> 3
		shift := uint(7 - (pos & 7))
		if bit != 0 {
			buf[bidx] |= 1 << shift
		} else {
			buf[bidx] &^= 1 << shift
		}
	}
}

func readALACEscapePCM(pkt []byte, params *ALACParams) (left, right []int32, channels, bodyStartBit int, err error) {
	br := fastALACBitReader{buf: pkt, totalBits: len(pkt) * 8}
	elem, err := br.read(3)
	if err != nil {
		return nil, nil, 0, 0, err
	}
	if elem != 0 && elem != 1 {
		return nil, nil, 0, 0, fmt.Errorf("mp4: unsupported ALAC escape element %d", elem)
	}
	channels = 1
	if elem == 1 {
		channels = 2
	}
	if int(params.Channels) != channels {
		return nil, nil, 0, 0, fmt.Errorf("mp4: escape element channels %d != track channels %d", channels, params.Channels)
	}
	if err := br.skip(16); err != nil {
		return nil, nil, 0, 0, err
	}
	flags, err := br.read(4)
	if err != nil {
		return nil, nil, 0, 0, err
	}
	hasSize := (flags >> 3) & 1
	notCompressed := flags & 1
	if notCompressed == 0 {
		return nil, nil, 0, 0, errors.New("mp4: ALAC packet is not an escape frame")
	}
	outputSamples := params.MaxSamplesPerFrame
	if hasSize != 0 {
		outputSamples, err = br.read(32)
		if err != nil {
			return nil, nil, 0, 0, err
		}
	}
	if outputSamples == 0 || outputSamples > params.MaxSamplesPerFrame {
		return nil, nil, 0, 0, fmt.Errorf("mp4: bad ALAC escape sample count %d", outputSamples)
	}
	sampleBits := int(params.SampleSize)
	bodyStartBit = br.pos
	if int64(outputSamples)*int64(channels)*int64(sampleBits) > int64(br.left()) {
		return nil, nil, 0, 0, errALACBitEOF
	}
	n := int(outputSamples)
	left = make([]int32, n)
	if channels == 2 {
		right = make([]int32, n)
	}
	for i := 0; i < n; i++ {
		lv, err := br.read(sampleBits)
		if err != nil {
			return nil, nil, 0, 0, err
		}
		left[i] = alacSignExtend(int32(lv), sampleBits)
		if channels == 2 {
			rv, err := br.read(sampleBits)
			if err != nil {
				return nil, nil, 0, 0, err
			}
			right[i] = alacSignExtend(int32(rv), sampleBits)
		}
	}
	return left, right, channels, bodyStartBit, nil
}

// decodeALACPacketPrefix decodes the first `keep` PCM samples from a mono (SCE)
// or stereo (CPE) ALAC packet (compressed or uncompressed escape). It matches
// Apple CoreAudio / FFmpeg ALAC decoding bit-for-bit without external tools.
func decodeALACPacketPrefix(pkt []byte, params *ALACParams, keep int) (left, right []int32, channels int, err error) {
	if keep <= 0 {
		return nil, nil, 0, errors.New("mp4: invalid prefix sample count")
	}
	br := fastALACBitReader{buf: pkt, totalBits: len(pkt) * 8}
	elem, err := br.read(3)
	if err != nil {
		return nil, nil, 0, err
	}
	if elem != 0 && elem != 1 {
		return nil, nil, 0, fmt.Errorf("mp4: unsupported ALAC element tag %d for prefix decode", elem)
	}
	channels = 1
	if elem == 1 {
		channels = 2
	}
	if err := br.skip(16); err != nil {
		return nil, nil, 0, err
	}
	flags, err := br.read(4)
	if err != nil {
		return nil, nil, 0, err
	}
	hasSize := (flags >> 3) & 1
	extraBits := int((flags>>1)&3) << 3
	notCompressed := flags & 1

	totalSamples := int(params.MaxSamplesPerFrame)
	if hasSize != 0 {
		v, err := br.read(32)
		if err != nil {
			return nil, nil, 0, err
		}
		totalSamples = int(v)
	}
	if totalSamples <= 0 || totalSamples > int(params.MaxSamplesPerFrame) {
		return nil, nil, 0, fmt.Errorf("mp4: bad ALAC output samples %d", totalSamples)
	}
	if keep > totalSamples {
		keep = totalSamples
	}
	sampleBits := int(params.SampleSize)
	if sampleBits < 1 || sampleBits > 32 {
		return nil, nil, 0, fmt.Errorf("mp4: unsupported ALAC sample size %d", sampleBits)
	}

	if notCompressed != 0 {
		left = make([]int32, keep)
		if channels == 2 {
			right = make([]int32, keep)
		}
		for i := 0; i < keep; i++ {
			lv, err := br.read(sampleBits)
			if err != nil {
				return nil, nil, 0, err
			}
			left[i] = alacSignExtend(int32(lv), sampleBits)
			if channels == 2 {
				rv, err := br.read(sampleBits)
				if err != nil {
					return nil, nil, 0, err
				}
				right[i] = alacSignExtend(int32(rv), sampleBits)
			}
		}
		return left, right, channels, nil
	}

	bps := sampleBits - extraBits + channels - 1
	if bps < 1 || bps > 32 {
		return nil, nil, 0, fmt.Errorf("mp4: bad ALAC bits-per-sample %d", bps)
	}
	mixBitsU, err := br.read(8)
	if err != nil {
		return nil, nil, 0, err
	}
	mixResU, err := br.read(8)
	if err != nil {
		return nil, nil, 0, err
	}
	mixBits := int(mixBitsU)
	mixRes := int32(mixResU)

	var lpcQuant [2]int
	var riceMult [2]uint32
	var coefs [2][]int16
	for ch := 0; ch < channels; ch++ {
		hdr, err := br.read(16)
		if err != nil {
			return nil, nil, 0, err
		}
		predType := (hdr >> 12) & 0x0f
		if predType != 0 {
			return nil, nil, 0, fmt.Errorf("mp4: unsupported ALAC predictor type %d", predType)
		}
		lpcQuant[ch] = int((hdr >> 8) & 0x0f)
		riceMult[ch] = (uint32((hdr>>5)&0x07) * uint32(params.RiceHistoryMult)) / 4
		order := int(hdr & 0x1f)
		if lpcQuant[ch] == 0 || order >= int(params.MaxSamplesPerFrame) {
			return nil, nil, 0, errors.New("mp4: bad ALAC LPC header")
		}
		coefs[ch] = make([]int16, order)
		for j := 0; j < order; j++ {
			cv, err := br.read(16)
			if err != nil {
				return nil, nil, 0, err
			}
			coefs[ch][j] = int16(cv)
		}
	}

	var extraL, extraR []uint32
	if extraBits > 0 {
		extraL = make([]uint32, keep)
		if channels == 2 {
			extraR = make([]uint32, keep)
		}
		for i := 0; i < keep; i++ {
			lv, err := br.read(extraBits)
			if err != nil {
				return nil, nil, 0, err
			}
			extraL[i] = lv
			if channels == 2 {
				rv, err := br.read(extraBits)
				if err != nil {
					return nil, nil, 0, err
				}
				extraR[i] = rv
			}
		}
		if err := br.skip((totalSamples - keep) * channels * extraBits); err != nil {
			return nil, nil, 0, err
		}
	}

	if channels == 1 {
		res0, err := decodeALACRicePrefix(&br, keep, keep, bps, riceMult[0], params)
		if err != nil {
			return nil, nil, 0, err
		}
		c0 := alacLPCPredict(res0, coefs[0], lpcQuant[0], bps)
		left = make([]int32, keep)
		for i := 0; i < keep; i++ {
			v := c0[i]
			if extraBits > 0 {
				v = (v << uint(extraBits)) | int32(extraL[i])
			}
			left[i] = alacSignExtend(v, sampleBits)
		}
		return left, nil, 1, nil
	}

	// Stereo: channel 0 must advance across all totalSamples to locate channel 1's
	// bitstream start; channel 1 only decodes `keep` samples.
	res0, err := decodeALACRicePrefix(&br, totalSamples, keep, bps, riceMult[0], params)
	if err != nil {
		return nil, nil, 0, err
	}
	res1, err := decodeALACRicePrefix(&br, keep, keep, bps, riceMult[1], params)
	if err != nil {
		return nil, nil, 0, err
	}

	c0 := alacLPCPredict(res0, coefs[0], lpcQuant[0], bps)
	c1 := alacLPCPredict(res1, coefs[1], lpcQuant[1], bps)

	left = make([]int32, keep)
	right = make([]int32, keep)
	for i := 0; i < keep; i++ {
		var lv, rv int32
		if mixRes != 0 {
			rv = c0[i] - ((c1[i] * mixRes) >> uint(mixBits))
			lv = rv + c1[i]
		} else {
			lv = c0[i]
			rv = c1[i]
		}
		if extraBits > 0 {
			lv = (lv << uint(extraBits)) | int32(extraL[i])
			rv = (rv << uint(extraBits)) | int32(extraR[i])
		}
		left[i] = alacSignExtend(lv, sampleBits)
		right[i] = alacSignExtend(rv, sampleBits)
	}
	return left, right, 2, nil
}

func decodeALACRicePrefix(br *fastALACBitReader, totalSamples, keepSamples, bps int, riceMult uint32, params *ALACParams) ([]int32, error) {
	out := make([]int32, keepSamples)
	history := uint32(params.RiceInitialHistory)
	signModifier := uint32(0)
	limit := int(params.RiceLimit)
	if limit < 1 || limit > 32 {
		return nil, fmt.Errorf("mp4: bad ALAC rice limit %d", limit)
	}

	for i := 0; i < totalSamples; {
		k := bits.Len32((history>>9)+3) - 1
		if k > limit {
			k = limit
		}
		x, nextPos, err := decodeALACScalarExact(br.buf, br.pos, br.totalBits, k, bps)
		if err != nil {
			return nil, err
		}
		br.pos = nextPos
		x += signModifier
		signModifier = 0

		if i < keepSamples {
			if (x & 1) != 0 {
				out[i] = -int32((x + 1) >> 1)
			} else {
				out[i] = int32(x >> 1)
			}
		}

		if x > 0xffff {
			history = 0xffff
		} else {
			history = history + x*riceMult - ((history * riceMult) >> 9)
		}
		if history < 128 && i+1 < totalSamples {
			var hLog int
			if history != 0 {
				hLog = bits.Len32(history) - 1
			}
			k2 := 7 - hLog + int((history+16)>>6)
			if k2 > limit {
				k2 = limit
			}
			blockSize, nextPos, err := decodeALACScalarExact(br.buf, br.pos, br.totalBits, k2, 16)
			if err != nil {
				return nil, err
			}
			br.pos = nextPos
			if blockSize > 0 {
				if int(blockSize) >= totalSamples-i {
					blockSize = uint32(totalSamples - i - 1)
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
	return out, nil
}

func alacLPCPredict(errBuf []int32, coefs []int16, lpcQuant, bps int) []int32 {
	n := len(errBuf)
	out := make([]int32, n)
	if n == 0 {
		return out
	}
	order := len(coefs)
	out[0] = alacSignExtend(errBuf[0], bps)
	if order == 0 {
		for i := 1; i < n; i++ {
			out[i] = alacSignExtend(errBuf[i], bps)
		}
		return out
	}
	if order == 31 {
		for i := 1; i < n; i++ {
			out[i] = alacSignExtend(out[i-1]+errBuf[i], bps)
		}
		return out
	}
	c := append([]int16(nil), coefs...)
	lim := order + 1
	if lim > n {
		lim = n
	}
	for i := 1; i < lim; i++ {
		out[i] = alacSignExtend(out[i-1]+errBuf[i], bps)
	}
	for i := order + 1; i < n; i++ {
		d := out[i-order-1]
		var sum int32 = 1 << uint(lpcQuant-1)
		for j := 0; j < order; j++ {
			sum += (out[i-1-j] - d) * int32(c[j])
		}
		val := d + (sum >> uint(lpcQuant)) + errBuf[i]
		out[i] = alacSignExtend(val, bps)

		e := errBuf[i]
		if e > 0 {
			for j := 0; j < order && e > 0; j++ {
				dd := d - out[i-order+j]
				var sgn int32
				if dd > 0 {
					sgn = 1
				} else if dd < 0 {
					sgn = -1
				}
				c[order-1-j] -= int16(sgn)
				if sgn != 0 {
					e -= ((dd * sgn) >> uint(lpcQuant)) * int32(j+1)
				}
			}
		} else if e < 0 {
			for j := 0; j < order && e < 0; j++ {
				dd := d - out[i-order+j]
				var sgn int32
				if dd > 0 {
					sgn = -1
				} else if dd < 0 {
					sgn = 1
				}
				c[order-1-j] -= int16(sgn)
				if sgn != 0 {
					e -= ((dd * sgn) >> uint(lpcQuant)) * int32(j+1)
				}
			}
		}
	}
	return out
}
