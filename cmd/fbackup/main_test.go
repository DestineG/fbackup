package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// Check the scratch image inputs without requiring a Docker daemon in CI.
func TestDockerTmpSource(t *testing.T) {
	data, err := os.ReadFile(filepath.Join("..", "..", "Dockerfile"))
	if err != nil {
		t.Fatal(err)
	}
	builder, image, ok := strings.Cut(string(data), "FROM scratch")
	if !ok || !strings.Contains(builder, "mkdir -m 1777 /empty-tmp") {
		t.Fatal("missing dedicated empty temporary directory")
	}
	if !strings.Contains(image, "COPY --from=builder /empty-tmp /tmp") || strings.Contains(image, "COPY --from=builder /tmp") {
		t.Fatal("scratch image must use only the empty directory for /tmp")
	}
}

func TestProcessExit(t *testing.T) {
	// Exercise os.Exit and the real process streams with a local-only command.
	if os.Getenv("FBACKUP_TEST_CHILD") == "1" {
		os.Args = []string{"fbackup", "list", "--id", "unbound", "--json"}
		main()
		return
	}
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	child := exec.CommandContext(t.Context(), exe, "-test.run=^TestProcessExit$")
	child.Env = append(os.Environ(), "FBACKUP_TEST_CHILD=1", "FBACKUP_PROVIDER=local", "FBACKUP_BINDINGS_FILE=", "FBACKUP_BINDINGS_JSON={}")
	var stdout, stderr bytes.Buffer
	child.Stdout, child.Stderr = &stdout, &stderr
	err = child.Run()
	var status *exec.ExitError
	if !errors.As(err, &status) || status.ExitCode() != 3 {
		t.Fatalf("unexpected process exit: %v", err)
	}
	var msg struct {
		Code int `json:"exit_code"`
	}
	if stdout.Len() != 0 || json.Unmarshal(stderr.Bytes(), &msg) != nil || msg.Code != 3 {
		t.Fatal("invalid JSON error stream")
	}
}
