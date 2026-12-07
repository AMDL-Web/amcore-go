//go:build (!amd64 && !arm64) || purego

package mp4

import "unsafe"

func skipALACRiceHot(
	basePtr unsafe.Pointer,
	pos, fastBitLimit, rem, bps, limit int,
	history, riceMult uint32,
) (outPos, outRem int, outHistory uint32, zeroRun bool) {
	return skipALACRiceHotPureGo(basePtr, pos, fastBitLimit, rem, bps, limit, history, riceMult)
}
