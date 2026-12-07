//go:build arm64 && !purego

#include "textflag.h"

// func skipALACRiceHotAsm(
//     basePtr unsafe.Pointer,
//     pos, fastBitLimit, rem, bps, limit int,
//     history, riceMult uint32,
// ) (outPos, outRem int, outHistory uint32, zeroRun bool)
//
// 2x-unrolled ARMv8.0-A scalar kernel using REV, CLZ, MADDW/MSUBW, LSL/LSR.
// When limit <= 14 && bps <= 25 (100% of standard 16-bit and 24-bit ALAC),
// a single 64-bit load (>= 57 valid bits) is mathematically guaranteed to hold
// two consecutive samples (normal sample 1 <= 23 bits leaves >= 34 bits >=
// 9+bps), halving memory loads with zero refill branch mispredictions.
//
// Never clobbers R18 (platform), R28 (g), R29 (FP), or R30 (LR).
//
// Register allocation across loops:
//   R0  = basePtr
//   R1  = pos
//   R2  = fastBitLimit
//   R3  = rem
//   R4  = bps
//   R5  = limit
//   R6  = history    (uint32, zero-extended)
//   R7  = riceMult   (uint32, zero-extended)
//   R8  = minLZ      (54 - limit, in [23, 53])
//   R9  = sh64Bps    (64 - bps)
//   R10 = escInc     (9 + bps)
//   R11 = 0xffff
//   R12 = 54
//   R13 = w2         (in-register window handoff from sample 1 to sample 2)
//   Scratch: R14..R17, R19..R27
TEXT ·skipALACRiceHotAsm(SB), NOSPLIT, $0-77
	MOVD  basePtr+0(FP), R0
	MOVD  pos+8(FP), R1
	MOVD  fastBitLimit+16(FP), R2
	MOVD  rem+24(FP), R3
	MOVD  bps+32(FP), R4
	MOVD  limit+40(FP), R5
	MOVWU history+48(FP), R6
	MOVWU riceMult+52(FP), R7

	CMP  $0, R3
	BLE  done_normal
	CMP  R2, R1
	BGT  done_normal

	MOVD $54, R12
	SUB  R5, R12, R8              // R8  = minLZ = 54 - limit
	MOVD $64, R14
	SUB  R4, R14, R9              // R9  = sh64Bps = 64 - bps
	ADD  $9, R4, R10              // R10 = escInc = 9 + bps
	MOVD $0xffff, R11

	// Use 2x-unrolled loop2 when limit <= 14 && bps <= 25 && rem >= 2.
	CMP $14, R5
	BGT loop1
	CMP $25, R4
	BGT loop1
	CMP $2, R3
	BLT loop1

	PCALIGN $16
loop2:
	// ======================== SAMPLE 1 (from memory) ========================
	ADD  $1536, R6, R14
	CLZ  R14, R15                 // R15 = lz1 in [31, 53]

	ASR  $3, R1, R14
	AND  $7, R1, R17              // R17 = bitOff
	MOVD (R0)(R14), R16
	REV  R16, R16                 // R16 = raw big-endian uint64
	ADD  $1, R17, R20             // R20 = bitOff + 1
	LSL  R17, R16, R19            // R19 = w = raw << bitOff
	LSL  R20, R16, R20            // R20 = w1 = raw << (bitOff + 1)
	MVN  R19, R19
	CLZ  R19, R21                 // R21 = ones1

	CMP $8, R21
	BGT escape1

	// decay_adj1 = (history - ((history*riceMult)>>9)) - (ones1+1)*riceMult
	MULW  R7, R6, R24
	LSRW  $9, R24, R24
	SUBW  R24, R6, R6             // R6 = decay1
	ADDW  $1, R21, R25
	MSUBW R7, R6, R25, R6         // R6 = decay_adj1

	CMPW R8, R15
	BLT  clamp_k1

after_k1:
	ADD  $10, R15, R23            // R23 = 64 - k1
	SUB  R15, R12, R22            // R22 = k1 = 54 - lz1

	// Advance pos1: (pos + 1 + k1) + ones1.
	ADD  $1, R1, R1
	ADD  R22, R1, R1
	ADD  R21, R1, R1

	// Extract suffix1 and shift R13 = w2 = w << (ones1 + 1 + k1).
	LSL  R21, R20, R20            // R20 = w << (ones1 + 1)
	LSR  R23, R20, R24            // R24 = suffix1
	LSL  R22, R20, R13            // R13 = w2 (>= 34 valid bits)

	LSLW R22, R21, R25            // R25 = ones1 << k1
	ADDW R24, R25, R25            // R25 = x_plus1

	CMPW $1, R24
	BLS  suffix_small1

	MADDW R7, R6, R25, R6         // R6  = history1
	SUBW  R21, R25, R26
	SUBW  $1, R26, R26            // R26 = x1
	CMPW  R11, R26
	BHI   sat_hist1

after_hist1:
	// rem >= 2 here, so history1 < 128 immediately triggers zero-run return.
	CMPW $128, R6
	BLO  ret_zero_run
	SUB  $1, R3, R3
	CMP  R2, R1
	BGT  done_normal

	// ======================== SAMPLE 2 (in-register R13) ========================
	ADD  $1536, R6, R14
	CLZ  R14, R15                 // R15 = lz2 in [31, 53]

	MVN  R13, R19
	CLZ  R19, R21                 // R21 = ones2

	CMP $8, R21
	BGT escape2

	MULW  R7, R6, R24
	LSRW  $9, R24, R24
	SUBW  R24, R6, R6             // R6 = decay2
	ADDW  $1, R21, R25
	MSUBW R7, R6, R25, R6         // R6 = decay_adj2

	// Prepare lz2-independent operands (ones2 is ready before lz2).
	LSL  R25, R13, R20            // R20 = w2 << (ones2 + 1)
	LSR  $10, R20, R20            // R20 = (w2 << (ones2 + 1)) >> 10
	LSL  $54, R21, R22            // R22 = ones2 << 54

	CMPW R8, R15
	BLT  clamp_k2

after_k2:
	// Advance pos2: pos1 + 55 + ones2 - lz2.
	ADD  $55, R1, R1
	ADD  R21, R1, R1
	SUB  R15, R1, R1

	LSR  R15, R20, R24            // R24 = suffix2
	LSR  R15, R22, R25            // R25 = ones2 << k2
	ADDW R24, R25, R25            // R25 = x_plus2

	CMPW $1, R24
	BLS  suffix_small2

	MADDW R7, R6, R25, R6         // R6  = history2
	SUBW  R21, R25, R26
	SUBW  $1, R26, R26            // R26 = x2
	CMPW  R11, R26
	BHI   sat_hist2

after_hist2:
	CMPW $128, R6
	BLO  check_zero_run2

next_iter2:
	SUBS $1, R3, R3
	BLE  done_normal
	CMP  R2, R1
	BGT  done_normal
	CMP  $2, R3
	BGE  loop2
	B    loop1

clamp_k1:
	MOVW R8, R15
	B    after_k1

clamp_k2:
	MOVW R8, R15
	B    after_k2

sat_hist1:
	MOVW R11, R6
	B    after_hist1

sat_hist2:
	MOVW R11, R6
	B    after_hist2

suffix_small1:
	SUB   $1, R1, R1
	SUBW  R24, R25, R25           // R25 = ones1 << k1
	SUBW  R21, R25, R25           // R25 = x1
	ADDW  $1, R21, R26
	MADDW R7, R6, R26, R6         // R6  = decay1
	CMPW  R11, R25
	BHI   sat_hist1_reload
	MADDW R7, R6, R25, R6

after_hist1_reload:
	CMPW $128, R6
	BLO  ret_zero_run
	SUB  $1, R3, R3
	CMP  R2, R1
	BGT  done_normal
	CMP  $2, R3
	BGE  loop2
	B    loop1

sat_hist1_reload:
	MOVW R11, R6
	B    after_hist1_reload

escape1:
	MULW  R7, R6, R24
	LSRW  $9, R24, R24
	SUBW  R24, R6, R6             // R6  = decay1
	ADD   $9, R17, R17
	LSL   R17, R16, R25           // R25 = w << 9
	LSR   R9, R25, R25            // R25 = x1
	ADD   R10, R1, R1             // R1  = pos + 9 + bps
	CMPW  R11, R25
	BHI   sat_hist1_reload
	MADDW R7, R6, R25, R6
	B     after_hist1_reload

suffix_small2:
	SUB   $1, R1, R1
	SUBW  R24, R25, R25           // R25 = ones2 << k2
	SUBW  R21, R25, R25           // R25 = x2
	ADDW  $1, R21, R26
	MADDW R7, R6, R26, R6         // R6  = decay2
	CMPW  R11, R25
	BHI   sat_hist2
	MADDW R7, R6, R25, R6
	B     after_hist2

escape2:
	MULW  R7, R6, R24
	LSRW  $9, R24, R24
	SUBW  R24, R6, R6             // R6  = decay2
	LSL   $9, R13, R25            // R25 = w2 << 9
	LSR   R9, R25, R25            // R25 = x2
	ADD   R10, R1, R1             // R1  = pos + 9 + bps
	CMPW  R11, R25
	BHI   sat_hist2
	MADDW R7, R6, R25, R6
	B     after_hist2

check_zero_run2:
	CMP  $1, R3
	BLE  next_iter2
	B    ret_zero_run

	// ======================== 1x SCALAR LOOP (tail / bps>25 / limit>14) ========================
	PCALIGN $16
loop1:
	ADD  $1536, R6, R14
	CLZ  R14, R15

	ASR  $3, R1, R14
	AND  $7, R1, R17
	MOVD (R0)(R14), R16
	REV  R16, R16
	ADD  $1, R17, R20
	LSL  R17, R16, R19
	LSL  R20, R16, R20
	MVN  R19, R19
	CLZ  R19, R21

	CMP $8, R21
	BGT escape_s1

	MULW  R7, R6, R24
	LSRW  $9, R24, R24
	SUBW  R24, R6, R6
	ADDW  $1, R21, R25
	MSUBW R7, R6, R25, R6

	CMPW R8, R15
	BLT  clamp_k_s1

after_k_s1:
	ADD  $10, R15, R23
	SUB  R15, R12, R22

	ADD  $1, R1, R1
	ADD  R22, R1, R1
	ADD  R21, R1, R1

	LSL  R21, R20, R20
	LSR  R23, R20, R24
	LSLW R22, R21, R25
	ADDW R24, R25, R25

	CMPW $1, R24
	BLS  suffix_small_s1

	MADDW R7, R6, R25, R6
	SUBW  R21, R25, R26
	SUBW  $1, R26, R26
	CMPW  R11, R26
	BHI   sat_hist_s1

after_hist_s1:
	CMPW $128, R6
	BLO  check_zero_run_s1

next_iter_s1:
	SUBS $1, R3, R3
	BLE  done_normal
	CMP  R2, R1
	BLE  loop1

done_normal:
	MOVD R1, outPos+56(FP)
	MOVD R3, outRem+64(FP)
	MOVW R6, outHistory+72(FP)
	MOVB ZR, zeroRun+76(FP)
	RET

ret_zero_run:
	MOVD R1, outPos+56(FP)
	MOVD R3, outRem+64(FP)
	MOVW R6, outHistory+72(FP)
	MOVW $1, R14
	MOVB R14, zeroRun+76(FP)
	RET

clamp_k_s1:
	MOVW R8, R15
	B    after_k_s1

sat_hist_s1:
	MOVW R11, R6
	B    after_hist_s1

suffix_small_s1:
	SUB   $1, R1, R1
	SUBW  R24, R25, R25
	SUBW  R21, R25, R25
	ADDW  $1, R21, R26
	MADDW R7, R6, R26, R6
	CMPW  R11, R25
	BHI   sat_hist_s1
	MADDW R7, R6, R25, R6
	B     after_hist_s1

check_zero_run_s1:
	CMP  $1, R3
	BLE  next_iter_s1
	B    ret_zero_run

escape_s1:
	MULW  R7, R6, R24
	LSRW  $9, R24, R24
	SUBW  R24, R6, R6
	ADD   $9, R17, R17
	LSL   R17, R16, R25
	LSR   R9, R25, R25
	ADD   R10, R1, R1
	CMPW  R11, R25
	BHI   sat_hist_s1
	MADDW R7, R6, R25, R6
	B     after_hist_s1
