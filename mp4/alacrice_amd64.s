//go:build amd64 && !purego

#include "textflag.h"

// func alacCPUID(eaxArg, ecxArg uint32) (eax, ebx, ecx, edx uint32)
TEXT ·alacCPUID(SB), NOSPLIT, $0-24
	MOVL eaxArg+0(FP), AX
	MOVL ecxArg+4(FP), CX
	CPUID
	MOVL AX, eax+8(FP)
	MOVL BX, ebx+12(FP)
	MOVL CX, ecx+16(FP)
	MOVL DX, edx+20(FP)
	RET

// func skipALACRiceHotAsm(
//     basePtr unsafe.Pointer,
//     pos, fastBitLimit, rem, bps, limit int,
//     history, riceMult uint32,
// ) (outPos, outRem int, outHistory uint32, zeroRun bool)
//
// 2x-unrolled BMI2 + LZCNT + MOVBE scalar kernel.
// When limit <= 14 && bps <= 25 (100% of standard 16-bit and 24-bit ALAC),
// a single 64-bit load (>= 57 valid bits) is mathematically guaranteed to hold
// two consecutive samples (normal sample 1 <= 23 bits leaves >= 34 bits >=
// 9+bps), halving L1 loads with zero refill branch mispredictions and
// overlapping sample 3's load with sample 2's multiply.
//
// Key algebraic identities (bit-exact for all uint32 history and riceMult):
//  1. (uint64(history) + 1536) has MSB at msb((history>>9)+3)+9, so
//     lz = LZCNTQ(uint64(history)+1536) in [31, 53], k_raw = 54 - lz,
//     and 64 - k_raw = 10 + lz (eliminates SHRQ $9 on the history->k path).
//  2. decay + ((ones<<k) + suffix - (ones+1)) * riceMult
//     == (decay - (ones+1)*riceMult) + ((ones<<k) + suffix) * riceMult (mod 2^32),
//     pulling the (ones+1) subtraction off the critical path.
//
// Register allocation across loops (BP and R14 untouched, zero stack spills):
//   R8  = basePtr
//   SI  = pos
//   R9  = fastBitLimit
//   DI  = rem
//   DX  = history  (uint32, zero-extended)
//   R10 = riceMult (uint32, zero-extended)
//   R11 = minLZ    (54 - limit, in [23, 53])
//   Scratch: AX, BX, CX, R12, R13, R15
TEXT ·skipALACRiceHotAsm(SB), NOSPLIT, $0-77
	MOVQ basePtr+0(FP), R8
	MOVQ pos+8(FP), SI
	MOVQ fastBitLimit+16(FP), R9
	MOVQ rem+24(FP), DI
	MOVL history+48(FP), DX
	MOVL riceMult+52(FP), R10

	TESTQ DI, DI
	JLE   done_normal
	CMPQ  SI, R9
	JG    done_normal

	// Precompute minLZ = 54 - limit in R11.
	MOVQ limit+40(FP), AX
	MOVL $54, R11
	SUBL AX, R11

	// Use 2x-unrolled loop2 when limit <= 14 && bps <= 25 && rem >= 2.
	CMPQ AX, $14
	JG   loop1
	MOVQ bps+32(FP), CX
	CMPQ CX, $25
	JG   loop1
	CMPQ DI, $2
	JL   loop1

	PCALIGN $16
loop2:
	// ======================== SAMPLE 1 (from memory) ========================
	LEAQ   1536(DX), AX
	LZCNTQ AX, R13                // R13 = lz1 in [31, 53]

	MOVQ   SI, AX
	SARQ   $3, AX
	MOVQ   SI, CX
	ANDL   $7, CX
	MOVBEQ (R8)(AX*1), BX         // BX = raw big-endian uint64
	LEAL   1(CX), R12             // R12 = bitOff + 1
	SHLXQ  CX, BX, AX             // AX = w = raw << bitOff
	SHLXQ  R12, BX, R12           // R12 = w1 = raw << (bitOff + 1)
	NOTQ   AX
	LZCNTQ AX, R15                // R15 = ones1

	CMPQ R15, $8
	JG   escape1

	// decay_adj1 = decay - (ones1 + 1) * riceMult
	MOVL  DX, AX
	IMULL R10, AX
	SHRL  $9, AX
	SUBL  AX, DX
	LEAL  1(R15), BX
	IMULL R10, BX
	SUBL  BX, DX

	CMPL R13, R11
	JL   clamp_k1

after_k1:
	LEAL  10(R13), AX             // AX = 64 - k1
	MOVL  $54, CX
	SUBL  R13, CX                 // CX = k1

	// Advance pos1: (pos + 1 + k1) + ones1 — only 1 cycle after ones1.
	LEAQ  1(SI)(CX*1), SI
	ADDQ  R15, SI

	// Extract suffix1 and shift R12 to w2 = w << (ones1 + 1 + k1).
	SHLXQ R15, R12, R12           // R12 = w << (ones1 + 1)
	SHRXQ AX, R12, AX             // AX  = suffix1
	SHLXQ CX, R12, R12            // R12 = w2 (>= 34 valid bits)

	SHLXL CX, R15, BX             // BX  = ones1 << k1
	ADDL  AX, BX                  // BX  = x_plus1

	CMPL AX, $1
	JBE  suffix_small1

	MOVL  BX, CX
	IMULL R10, BX
	SUBL  R15, CX
	DECL  CX                      // CX = x1
	ADDL  BX, DX                  // DX = history1
	CMPL  CX, $0xffff
	JA    sat_hist1

after_hist1:
	// rem >= 2 here, so history1 < 128 immediately triggers zero-run return.
	CMPL DX, $128
	JB   ret_zero_run
	DECQ DI
	CMPQ SI, R9
	JG   done_normal

	// ======================== SAMPLE 2 (in-register R12) ========================
	// R12 = w2 (>= 34 valid bits), DX = history1, SI = pos1, DI >= 1.
	LEAQ   1536(DX), AX
	LZCNTQ AX, R13                // R13 = lz2 in [31, 53]

	MOVQ   R12, AX
	NOTQ   AX
	LZCNTQ AX, R15                // R15 = ones2

	CMPQ R15, $8
	JG   escape2

	// decay_adj2 = decay - (ones2 + 1) * riceMult
	MOVL  DX, AX
	IMULL R10, AX
	SHRL  $9, AX
	SUBL  AX, DX
	LEAL  1(R15), BX
	IMULL R10, BX
	SUBL  BX, DX

	// Prepare lz2-independent operands (ones2 is ready before lz2):
	//   AX = (w2 << (ones2 + 1)) >> 10
	//   CX = uint64(ones2) << 54
	LEAL  1(R15), BX
	SHLXQ BX, R12, AX
	SHRQ  $10, AX
	MOVQ  R15, CX
	SHLQ  $54, CX

	CMPL R13, R11
	JL   clamp_k2

after_k2:
	// Advance pos2: pos1 + ones2 + 55 - lz2 (only 1 cycle after lz2).
	LEAQ  55(SI), SI
	ADDQ  R15, SI
	SUBQ  R13, SI

	// Direct SHRXQ by lz2 (no 54-lz2 / 10+lz2 on critical path).
	SHRXQ R13, AX, AX             // AX = suffix2
	SHRXQ R13, CX, BX             // BX = ones2 << k2
	ADDL  AX, BX                  // BX = x_plus2

	CMPL AX, $1
	JBE  suffix_small2

	MOVL  BX, CX
	IMULL R10, BX
	SUBL  R15, CX
	DECL  CX                      // CX = x2
	ADDL  BX, DX                  // DX = history2
	CMPL  CX, $0xffff
	JA    sat_hist2

after_hist2:
	CMPL DX, $128
	JB   check_zero_run2

next_iter2:
	DECQ DI
	JLE  done_normal
	CMPQ SI, R9
	JG   done_normal
	CMPQ DI, $2
	JGE  loop2
	JMP  loop1

clamp_k1:
	MOVL R11, R13
	JMP  after_k1

clamp_k2:
	MOVL R11, R13
	JMP  after_k2

sat_hist1:
	MOVL $0xffff, DX
	JMP  after_hist1

sat_hist2:
	MOVL $0xffff, DX
	JMP  after_hist2

suffix_small1:
	DECQ  SI
	SUBL  AX, BX                  // BX = ones1 << k1
	SUBL  R15, BX                 // BX = x1
	LEAL  1(R15), AX
	IMULL R10, AX
	ADDL  AX, DX                  // DX = decay1
	CMPL  BX, $0xffff
	JA    sat_hist1_reload
	IMULL R10, BX
	ADDL  BX, DX

after_hist1_reload:
	CMPL DX, $128
	JB   ret_zero_run
	DECQ DI
	CMPQ SI, R9
	JG   done_normal
	CMPQ DI, $2
	JGE  loop2
	JMP  loop1

sat_hist1_reload:
	MOVL $0xffff, DX
	JMP  after_hist1_reload

escape1:
	MOVL  DX, AX
	IMULL R10, AX
	SHRL  $9, AX
	SUBL  AX, DX
	ADDL  $9, CX
	SHLXQ CX, BX, BX
	MOVQ  bps+32(FP), AX
	MOVL  $64, CX
	SUBL  AX, CX
	SHRXQ CX, BX, BX              // BX = x1
	LEAQ  9(SI)(AX*1), SI
	CMPL  BX, $0xffff
	JA    sat_hist1_reload
	IMULL R10, BX
	ADDL  BX, DX
	JMP   after_hist1_reload

suffix_small2:
	DECQ  SI
	SUBL  AX, BX                  // BX = ones2 << k2
	SUBL  R15, BX                 // BX = x2
	LEAL  1(R15), AX
	IMULL R10, AX
	ADDL  AX, DX                  // DX = decay2
	CMPL  BX, $0xffff
	JA    sat_hist2
	IMULL R10, BX
	ADDL  BX, DX
	JMP   after_hist2

escape2:
	MOVL  DX, AX
	IMULL R10, AX
	SHRL  $9, AX
	SUBL  AX, DX
	MOVQ  R12, BX
	SHLQ  $9, BX
	MOVQ  bps+32(FP), AX
	MOVL  $64, CX
	SUBL  AX, CX
	SHRXQ CX, BX, BX              // BX = x2
	LEAQ  9(SI)(AX*1), SI
	CMPL  BX, $0xffff
	JA    sat_hist2
	IMULL R10, BX
	ADDL  BX, DX
	JMP   after_hist2

check_zero_run2:
	CMPQ DI, $1
	JLE  next_iter2
	JMP  ret_zero_run

	// ======================== 1x SCALAR LOOP (tail / bps>25 / limit>14) ========================
	PCALIGN $16
loop1:
	LEAQ   1536(DX), AX
	LZCNTQ AX, R13

	MOVQ   SI, AX
	SARQ   $3, AX
	MOVQ   SI, CX
	ANDL   $7, CX
	MOVBEQ (R8)(AX*1), BX
	LEAL   1(CX), R12
	SHLXQ  CX, BX, AX
	SHLXQ  R12, BX, R12
	NOTQ   AX
	LZCNTQ AX, R15

	CMPQ R15, $8
	JG   escape_s1

	MOVL  DX, AX
	IMULL R10, AX
	SHRL  $9, AX
	SUBL  AX, DX
	LEAL  1(R15), BX
	IMULL R10, BX
	SUBL  BX, DX

	CMPL R13, R11
	JL   clamp_k_s1

after_k_s1:
	LEAL  10(R13), AX
	MOVL  $54, CX
	SUBL  R13, CX

	LEAQ  1(SI)(CX*1), SI
	ADDQ  R15, SI

	SHLXQ R15, R12, R12
	SHRXQ AX, R12, R12
	SHLXL CX, R15, BX
	ADDL  R12, BX

	CMPL R12, $1
	JBE  suffix_small_s1

	MOVL  BX, AX
	IMULL R10, BX
	SUBL  R15, AX
	DECL  AX
	ADDL  BX, DX
	CMPL  AX, $0xffff
	JA    sat_hist_s1

after_hist_s1:
	CMPL DX, $128
	JB   check_zero_run_s1

next_iter_s1:
	DECQ DI
	JLE  done_normal
	CMPQ SI, R9
	JLE  loop1

done_normal:
	MOVQ SI, outPos+56(FP)
	MOVQ DI, outRem+64(FP)
	MOVL DX, outHistory+72(FP)
	MOVB $0, zeroRun+76(FP)
	RET

ret_zero_run:
	MOVQ SI, outPos+56(FP)
	MOVQ DI, outRem+64(FP)
	MOVL DX, outHistory+72(FP)
	MOVB $1, zeroRun+76(FP)
	RET

clamp_k_s1:
	MOVL R11, R13
	JMP  after_k_s1

sat_hist_s1:
	MOVL $0xffff, DX
	JMP  after_hist_s1

suffix_small_s1:
	DECQ  SI
	SUBL  R12, BX
	SUBL  R15, BX
	LEAL  1(R15), AX
	IMULL R10, AX
	ADDL  AX, DX
	CMPL  BX, $0xffff
	JA    sat_hist_s1
	IMULL R10, BX
	ADDL  BX, DX
	JMP   after_hist_s1

check_zero_run_s1:
	CMPQ DI, $1
	JLE  next_iter_s1
	JMP  ret_zero_run

escape_s1:
	MOVL  DX, AX
	IMULL R10, AX
	SHRL  $9, AX
	SUBL  AX, DX
	ADDL  $9, CX
	SHLXQ CX, BX, BX
	MOVQ  bps+32(FP), AX
	MOVL  $64, CX
	SUBL  AX, CX
	SHRXQ CX, BX, BX
	LEAQ  9(SI)(AX*1), SI
	CMPL  BX, $0xffff
	JA    sat_hist_s1
	IMULL R10, BX
	ADDL  BX, DX
	JMP   after_hist_s1
