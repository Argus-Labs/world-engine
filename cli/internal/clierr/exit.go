// Package clierr maps command errors to diagnostics and process exit codes.
package clierr

import (
	"context"
	"errors"
)

// Exit statuses a command can ask for beyond plain failure. A command whose answer scripts read
// (world vet, world replay) tells "ran, and the answer is no" from "could not run", and world
// replay also "found nothing wrong, and could not check everything".
const (
	// ExitFailed is the status of a command that ran and whose answer is no. It is also what any
	// other error exits with.
	ExitFailed = 1
	// ExitUsage is the status of a command that could not do what it was asked: the arguments are
	// wrong, the project does not build, a tool it needs is missing.
	ExitUsage = 2
	// ExitUnverified is the status of a command that ran, found nothing wrong, and could not check
	// everything: world replay, when some ticks were not verified and none diverged.
	ExitUnverified = 3
	// ExitInterrupted identifies a command stopped by the user.
	ExitInterrupted = 130
)

// ExitError is an error that says which status the process should exit with.
type ExitError struct {
	Code int
	err  error
}

// Error implements the error interface.
func (e *ExitError) Error() string {
	return e.err.Error()
}

// Unwrap implements the unwrapper interface for error chains.
func (e *ExitError) Unwrap() error {
	return e.err
}

// WithExitCode wraps err so that the process exits with code.
func WithExitCode(err error, code int) error {
	if err == nil {
		return nil
	}

	return &ExitError{Code: code, err: err}
}

// ExitCode returns the status main exits with for err: zero for nil, the code of an [ExitError]
// in the chain, [ExitInterrupted] for cancellation alone, and [ExitFailed] otherwise. Kong wraps
// every command error in [errors.Join], which eris can't see into.
func ExitCode(err error) int {
	if err == nil {
		return 0
	}

	if exit, ok := errors.AsType[*ExitError](err); ok {
		return exit.Code
	}

	if errors.Is(err, context.Canceled) && !ShouldPrint(err) {
		return ExitInterrupted
	}

	return ExitFailed
}
