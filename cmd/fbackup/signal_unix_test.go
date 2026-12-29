//go:build unix

package main

import (
	"bufio"
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/DestineG/fbackup/internal/exitcode"
)

func TestProcessSignals(t *testing.T) {
	if client := os.Getenv("FBACKUP_TEST_SIGNAL_CLIENT"); client != "" {
		os.Args = []string{"fbackup", "auth", "login", "--client-file", client, "--out", client + ".out"}
		main()
		return
	}
	client := filepath.Join(t.TempDir(), "client.json")
	if err := os.WriteFile(client, []byte(`{"installed":{"client_id":"id","client_secret":"secret"}}`), 0600); err != nil {
		t.Fatal(err)
	}
	for _, sig := range []os.Signal{os.Interrupt, syscall.SIGTERM} {
		t.Run(sig.String(), func(t *testing.T) {
			ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
			defer cancel()
			child := exec.CommandContext(ctx, os.Args[0], "-test.run=^TestProcessSignals$")
			child.Env = append(os.Environ(), "FBACKUP_TEST_SIGNAL_CLIENT="+client)
			stderr, err := child.StderrPipe()
			if err != nil {
				t.Fatal(err)
			}
			if err := child.Start(); err != nil {
				t.Fatal(err)
			}
			// Wait until the login listener is running and signal handling is active.
			line, err := bufio.NewReader(stderr).ReadString('\n')
			if err != nil || !strings.HasPrefix(line, "Open in your browser:") {
				cancel()
				child.Wait()
				t.Fatalf("login did not start: %v", err)
			}
			if err := child.Process.Signal(sig); err != nil {
				t.Error(err)
				cancel()
			}
			var status *exec.ExitError
			if err := child.Wait(); !errors.As(err, &status) || status.ExitCode() != exitcode.ExitAuth {
				t.Fatalf("expected canceled login, got %v", err)
			}
		})
	}
}
