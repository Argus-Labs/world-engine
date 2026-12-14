package clierr

import (
	"context"
	"errors"
	"slices"
)

// SilentError wraps an error to indicate it should not be printed to the user.
// This is useful for expected user cancellations, validation failures that
// have already been handled, etc.
type SilentError struct {
	err error
}

// Error implements the error interface.
func (s *SilentError) Error() string {
	return s.err.Error()
}

// Unwrap implements the unwrapper interface for error chains.
func (s *SilentError) Unwrap() error {
	return s.err
}

// NewSilent wraps an error as a silent error that shouldn't be printed.
func NewSilent(err error) error {
	if err == nil {
		return nil
	}

	return &SilentError{err: err}
}

// IsSilent checks if an error is marked as silent and shouldn't be printed.
// [errors.As], not eris.As: kong wraps every command error in [errors.Join],
// which eris can't see into.
func IsSilent(err error) bool {
	if err == nil {
		return false
	}

	var silentErr *SilentError

	return errors.As(err, &silentErr)
}

// ShouldPrint reports whether any failure still needs a diagnostic. A silent
// wrapper covers its whole error. In a join, each branch decides independently.
func ShouldPrint(err error) bool {
	switch e := err.(type) { //nolint:errorlint // Inspect one wrapper at a time so a quiet sibling cannot hide a failure.
	case nil, *SilentError:
		return false
	case interface{ Unwrap() []error }:
		return slices.ContainsFunc(e.Unwrap(), ShouldPrint)
	case interface{ Unwrap() error }:
		if cause := e.Unwrap(); cause != nil {
			return ShouldPrint(cause)
		}
	}

	return !errors.Is(err, context.Canceled)
}

// JoinFailures keeps real failures ahead of cancellations and previously
// reported errors. With no real failures it preserves the first quiet exit.
func JoinFailures(errs ...error) error {
	var (
		failures []error
		canceled error
	)

	for _, err := range errs {
		switch {
		case err == nil:
		case !ShouldPrint(err):
			if canceled == nil {
				canceled = err
			}
		default:
			failures = append(failures, err)
		}
	}

	if len(failures) > 0 {
		return errors.Join(failures...)
	}

	return canceled
}
