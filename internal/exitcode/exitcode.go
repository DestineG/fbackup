// Package exitcode defines the CLI's stable process status and public errors.
package exitcode

import "errors"

const (
	ExitOK = iota
	ExitGeneral
	ExitAuth
	ExitNamespaceMismatch
	ExitIntegrity
	ExitTransient
	ExitNotFound = ExitNamespaceMismatch
)

type failure struct {
	code    int
	message string
}

func (f *failure) Error() string { return f.message }

// New accepts only public messages. Never include raw provider errors or input.
func New(code int, message string) error { return &failure{code, message} }

func Code(err error) int {
	if err == nil {
		return ExitOK
	}
	var f *failure
	if errors.As(err, &f) {
		return f.code
	}
	return ExitGeneral
}

func Message(err error) string {
	var f *failure
	if errors.As(err, &f) {
		return f.message
	}
	return "operation failed"
}

var (
	ErrMismatch  = New(ExitNamespaceMismatch, "namespace binding missing or invalid")
	ErrNotFound  = New(ExitNotFound, "backup object not found")
	ErrConflict  = New(ExitNamespaceMismatch, "namespace already initialized or conflicting")
	ErrIntegrity = New(ExitIntegrity, "backup integrity check failed")
	ErrAuth      = New(ExitAuth, "authentication failed")
	ErrTransient = New(ExitTransient, "temporary provider failure")
)
