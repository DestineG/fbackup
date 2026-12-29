package exitcode

import (
	"errors"
	"fmt"
	"testing"
)

func TestMappingAndSafeMessages(t *testing.T) {
	if Code(nil) != 0 || ExitNotFound != 3 {
		t.Fatal("invalid exit constants")
	}
	raw := errors.New("private details")
	if Code(raw) != 1 || Message(raw) != "operation failed" {
		t.Fatal("non-public message escaped")
	}
	for i, err := range []error{New(ExitGeneral, "bad input"), ErrAuth, ErrMismatch, ErrIntegrity, ErrTransient} {
		wrapped := fmt.Errorf("private details: %w", err)
		if Code(wrapped) != i+1 || Message(wrapped) != err.Error() {
			t.Fatal("wrong exit or message", i+1)
		}
	}
}
