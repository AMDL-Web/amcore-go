//go:build arm64 && !purego

package mp4

import "unsafe"

// Base ARMv8.0-A always provides REV, CLZ, CSEL/CSINC, and MADD; no optional
// CPU feature probe is required.
const hasALACRiceAsm = true

//go:noescape
func skipALACRiceHotAsm(
	basePtr unsafe.Pointer,
	pos, fastBitLimit, rem, bps, limit int,
	history, riceMult uint32,
) (outPos, outRem int, outHistory uint32, zeroRun bool)

func skipALACRiceHot(
	basePtr unsafe.Pointer,
	pos, fastBitLimit, rem, bps, limit int,
	history, riceMult uint32,
) (outPos, outRem int, outHistory uint32, zeroRun bool) {
	if hasALACRiceAsm {
		return skipALACRiceHotAsm(basePtr, pos, fastBitLimit, rem, bps, limit, history, riceMult)
	}
	return skipALACRiceHotPureGo(basePtr, pos, fastBitLimit, rem, bps, limit, history, riceMult)
}
