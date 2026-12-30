package cmd

import (
	"errors"
	"fmt"
)

// Process exit codes. Distinct codes let a script branch on what went wrong without
// parsing messages.
const (
	exitOK       = 0
	exitFailure  = 1
	exitUsage    = 2
	exitNotFound = 3
	exitLocked   = 4
	// exitRejected means a file was probed successfully but failed verification.
	exitRejected = 5
)

// exitError carries the exit code a failure should produce. A command returns one of these
// when plain failure isn't specific enough.
type exitError struct {
	code int
	err  error
}

func (e exitError) Error() string { return e.err.Error() }
func (e exitError) Unwrap() error { return e.err }

// exitWith wraps err so that it terminates the process with the given code.
func exitWith(code int, err error) error {
	if err == nil {
		return nil
	}
	return exitError{code: code, err: err}
}

// usageErrorf reports a malformed invocation.
func usageErrorf(format string, args ...any) error {
	return exitError{code: exitUsage, err: fmt.Errorf(format, args...)}
}

// exitCode maps an error returned by a command onto a process exit code.
func exitCode(err error) int {
	if err == nil {
		return exitOK
	}
	if ee, ok := errors.AsType[exitError](err); ok {
		return ee.code
	}
	return exitFailure
}
