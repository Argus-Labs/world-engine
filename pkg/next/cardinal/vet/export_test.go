package vet

import "go/types"

// Internals exposed to the external test package.

// ParseAsm is parseAsm.
func ParseAsm(out []byte) ([]FMASite, []ScanUnit) { return parseAsm(out) }

// IsFMA is isFMA.
func IsFMA(mnemonic string) bool { return isFMA(mnemonic) }

// DetmathFor is detmathFor.
func DetmathFor(name string) string { return detmathFor(name) }

// ConvertWith is convertWith.
func ConvertWith(target types.Type) string { return convertWith(target) }

// FrameworkPath is frameworkPath.
const FrameworkPath = frameworkPath

// HandleTypes is handleTypes.
func HandleTypes() []string { return handleTypes() }
