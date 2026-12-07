//go:build amd64 && !purego

package mp4

import "unsafe"

var (
	hasALACRiceBMI2  bool
	hasALACRiceLZCNT bool
	hasALACRiceMOVBE bool
	hasALACRiceAsm   bool
)

func init() {
	maxLeaf, _, _, _ := alacCPUID(0, 0)
	if maxLeaf < 7 {
		return
	}
	_, _, ecx1, _ := alacCPUID(1, 0)
	hasALACRiceMOVBE = ecx1&(1<<22) != 0

	_, ebx7, _, _ := alacCPUID(7, 0)
	hasALACRiceBMI2 = ebx7&(1<<8) != 0

	maxExtLeaf, _, _, _ := alacCPUID(0x80000000, 0)
	if maxExtLeaf >= 0x80000001 {
		_, _, ecxExt, _ := alacCPUID(0x80000001, 0)
		hasALACRiceLZCNT = ecxExt&(1<<5) != 0
	}

	hasALACRiceAsm = hasALACRiceBMI2 && hasALACRiceLZCNT && hasALACRiceMOVBE
}

//go:noescape
func alacCPUID(eaxArg, ecxArg uint32) (eax, ebx, ecx, edx uint32)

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
