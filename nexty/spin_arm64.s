//go:build nexty_spin

#include "textflag.h"

TEXT ·spinPause(SB), NOSPLIT, $0-0
	YIELD
	YIELD
	YIELD
	YIELD
	RET
