package vet

// Internals exposed to the external test package.

// ParseAsm is parseAsm.
func ParseAsm(out []byte) ([]FMASite, []ScanUnit) { return parseAsm(out) }

// IsFMA is isFMA.
func IsFMA(mnemonic string) bool { return isFMA(mnemonic) }
