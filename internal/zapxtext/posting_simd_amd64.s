//go:build amd64 && !purego

// Copyright (c) 2026 The Bluge Authors.
// Licensed under the Apache License, Version 2.0.

#include "textflag.h"

// Each shuffle mask places four rows into three adjacent 32-byte vectors.
// The resulting uint64 lanes are [d0 f0 n0 d1] [f1 n1 d2 f2] [n2 d3 f3 n3].
// The numbers are uint32s. Scores are packed into 32-bit lanes as
// [frequency, norm low, norm high, 0] before the final shuffles.
DATA numbers0<>+0(SB)/8, $0x8080808003020100
DATA numbers0<>+8(SB)/8, $0x8080808080808080
DATA numbers0<>+16(SB)/8, $0x8080808080808080
DATA numbers0<>+24(SB)/8, $0x8080808007060504
GLOBL numbers0<>(SB), RODATA|NOPTR, $32
DATA scores0<>+0(SB)/8, $0x8080808080808080
DATA scores0<>+8(SB)/8, $0x8080808080808000
DATA scores0<>+16(SB)/8, $0x8080808080800201
DATA scores0<>+24(SB)/8, $0x8080808080808080
GLOBL scores0<>(SB), RODATA|NOPTR, $32
DATA numbers1<>+0(SB)/8, $0x8080808080808080
DATA numbers1<>+8(SB)/8, $0x8080808080808080
DATA numbers1<>+16(SB)/8, $0x808080800b0a0908
DATA numbers1<>+24(SB)/8, $0x8080808080808080
GLOBL numbers1<>(SB), RODATA|NOPTR, $32
DATA scores1<>+0(SB)/8, $0x8080808080808004
DATA scores1<>+8(SB)/8, $0x8080808080800605
DATA scores1<>+16(SB)/8, $0x8080808080808080
DATA scores1<>+24(SB)/8, $0x8080808080808008
GLOBL scores1<>(SB), RODATA|NOPTR, $32
DATA numbers2<>+0(SB)/8, $0x8080808080808080
DATA numbers2<>+8(SB)/8, $0x808080800f0e0d0c
DATA numbers2<>+16(SB)/8, $0x8080808080808080
DATA numbers2<>+24(SB)/8, $0x8080808080808080
GLOBL numbers2<>(SB), RODATA|NOPTR, $32
DATA scores2<>+0(SB)/8, $0x8080808080800a09
DATA scores2<>+8(SB)/8, $0x8080808080808080
DATA scores2<>+16(SB)/8, $0x808080808080800c
DATA scores2<>+24(SB)/8, $0x8080808080800e0d
GLOBL scores2<>(SB), RODATA|NOPTR, $32
DATA expand2<>+0(SB)/8, $0x8080030280800100
DATA expand2<>+8(SB)/8, $0x8080070680800504
GLOBL expand2<>(SB), RODATA|NOPTR, $16
DATA expand3<>+0(SB)/8, $0x8005040380020100
DATA expand3<>+8(SB)/8, $0x800b0a0980080706
GLOBL expand3<>(SB), RODATA|NOPTR, $16

DATA low<>+0(SB)/4, $0x00007f00
GLOBL low<>(SB), RODATA|NOPTR, $4
DATA shifted<>+0(SB)/4, $0x003f803f
GLOBL shifted<>(SB), RODATA|NOPTR, $4
DATA minimum<>+0(SB)/4, $2
GLOBL minimum<>(SB), RODATA|NOPTR, $4

// func unpackAVX(src *byte, numbers *uint32, dst *segment.RawPosting, n, stride int) int
TEXT ·unpackAVX(SB), NOSPLIT, $0-48
	MOVQ src+0(FP), SI
	MOVQ numbers+8(FP), BX
	MOVQ dst+16(FP), DI
	MOVQ n+24(FP), CX
	MOVQ stride+32(FP), DX
	XORQ AX, AX
	VMOVDQU numbers0<>(SB), Y8
	VMOVDQU scores0<>(SB), Y9
	VMOVDQU numbers1<>(SB), Y10
	VMOVDQU scores1<>(SB), Y11
	VMOVDQU numbers2<>(SB), Y12
	VMOVDQU scores2<>(SB), Y13

	VPBROADCASTD low<>(SB), Y14
	VPBROADCASTD shifted<>(SB), Y15
	VPBROADCASTD minimum<>(SB), Y6
	CMPQ DX, $8
	JE short
	VBROADCASTI128 expand3<>(SB), Y7
	MOVL $0x22222222, R8
	JMP loop
short:
	VBROADCASTI128 expand2<>(SB), Y7
	XORL R8, R8
loop:
	CMPQ DX, $8
	JE loadshort
	VBROADCASTI128 (SI), Y1
	JMP expand
loadshort:
	VPBROADCASTQ (SI), Y1
expand:
	VPSHUFB Y7, Y1, Y1
	// Reject negative (continued) frequency bytes and frequencies
	// below two, which omit the norm. Check norm continuation bits too.
	VPSUBB Y6, Y1, Y2
	VPOR Y2, Y1, Y2
	VPMOVMSKB Y2, R9
	CMPL R9, R8
	JNE done
	VBROADCASTI128 (BX), Y0
	// Strip the location bit and move each norm high byte down one bit.
	VPSRLD $1, Y1, Y2
	VPAND Y15, Y2, Y2
	VPAND Y14, Y1, Y1
	VPOR Y2, Y1, Y1
	VPSHUFB Y8, Y0, Y2
	VPSHUFB Y9, Y1, Y3
	VPSHUFB Y10, Y0, Y4
	VPSHUFB Y11, Y1, Y5
	VPOR Y2, Y3, Y2
	VPOR Y4, Y5, Y4
	VMOVDQU Y2, (DI)
	VMOVDQU Y4, 32(DI)
	VPSHUFB Y12, Y0, Y2
	VPSHUFB Y13, Y1, Y3
	VPOR Y2, Y3, Y2
	VMOVDQU Y2, 64(DI)
	ADDQ DX, SI
	ADDQ $16, BX
	ADDQ $96, DI
	ADDQ $4, AX
	CMPQ AX, CX
	JLT loop
done:
	VZEROUPPER
	MOVQ AX, ret+40(FP)
	RET
