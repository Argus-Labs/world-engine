#include "textflag.h"

// func asmSum(a, b float64) float64
TEXT ·asmSum(SB), NOSPLIT, $0-24
	FMOVD a+0(FP), F0
	FMOVD b+8(FP), F1
	FADDD F1, F0, F0
	FMOVD F0, ret+16(FP)
	RET
