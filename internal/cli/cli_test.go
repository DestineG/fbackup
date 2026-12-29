package cli

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/DestineG/fbackup/internal/model"
)

func env(t *testing.T) string {
	t.Helper()
	for _, s := range []string{"BINDINGS_JSON", "BINDINGS_FILE", "GDRIVE_CREDENTIALS_JSON", "GDRIVE_CREDENTIALS_FILE", "GDRIVE_ROOT_FOLDER_ID", "GDRIVE_ROOT_FOLDER_NAME"} {
		t.Setenv("FBACKUP_"+s, "")
	}
	t.Setenv("FBACKUP_PROVIDER", "local")
	root := t.TempDir()
	t.Setenv("FBACKUP_LOCAL_ROOT", root)
	return root
}

func invoke(t *testing.T, code int, args ...string) string {
	t.Helper()
	var out, stderr bytes.Buffer
	got := Run(t.Context(), args, &out, &stderr)
	both := out.String() + stderr.String()
	for _, s := range []string{"private-text", "private-access", "private-client", "private-refresh", "client_secret", "access_token", "refresh_token", "Authorization"} {
		if strings.Contains(both, s) {
			t.Fatal("sensitive text disclosed")
		}
	}
	if got != code {
		t.Fatalf("exit %d, want %d (%s)", got, code, both)
	}
	if got == 0 && stderr.Len() > 0 || got != 0 && out.Len() > 0 {
		t.Fatal("unexpected output stream")
	}
	if strings.Contains(strings.Join(args, " "), "--json") {
		if !json.Valid([]byte(both)) {
			t.Fatal("invalid JSON", both)
		}
		if got != 0 {
			var failure struct {
				Code int `json:"exit_code"`
			}
			if json.Unmarshal([]byte(both), &failure) != nil || failure.Code != got {
				t.Fatal("bad JSON exit code")
			}
		}
	}
	return both
}

func TestCLIEndToEnd(t *testing.T) {
	root := env(t)
	binding := invoke(t, 0, "init", "--id", "aa", "--json")
	t.Setenv("FBACKUP_BINDINGS_JSON", binding)
	invoke(t, 3, "init", "--id", "aa")
	invoke(t, 0, "doctor", "--id", "aa", "--json")
	invoke(t, 0, "doctor")
	src := t.TempDir()
	p := filepath.Join(src, "example")
	if err := os.WriteFile(p, []byte("source"), 0600); err != nil {
		t.Fatal(err)
	}
	push := invoke(t, 0, "push", "--id", "aa", "--slot", "db/full", "--file", p, "--meta", "x=y", "--meta", "key=a=b", "--json")
	var m model.RunManifest
	if json.Unmarshal([]byte(push), &m) != nil || m.RunID == "" || m.Meta["key"] != "a=b" || m.Meta["x"] != "y" {
		t.Fatal(push)
	}
	if out := invoke(t, 0, "list", "--id", "aa"); !strings.Contains(out, m.RunID) {
		t.Fatal(out)
	}
	invoke(t, 0, "list", "--id", "aa", "--slot", "db/full", "--json")
	invoke(t, 0, "verify", "--id", "aa", "--slot", "db/full", "--run-id", m.RunID, "--deep", "--json")
	invoke(t, 0, "verify", "--id", "aa", "--slot", "db/full", "--latest")
	plan := invoke(t, 0, "prune", "--id", "aa", "--slot", "db/full", "--json")
	if !strings.Contains(plan, `"dry_run":true`) {
		t.Fatal(plan)
	}
	invoke(t, 0, "prune", "--id", "aa", "--slot", "db/full", "--execute")
	out := t.TempDir()
	invoke(t, 0, "pull", "--id", "aa", "--slot", "db/full", "--latest", "--out", filepath.Join(out, "snapshot"), "--json")
	invoke(t, 0, "sync", "--id", "aa", "--prefix", "assets", "--dir", src, "--json")
	invoke(t, 0, "sync", "--id", "aa", "--prefix", "assets", "--dir", src, "--concurrency", "1")
	invoke(t, 0, "list", "--id", "aa", "--sync-prefix", "assets")
	invoke(t, 0, "pull", "--id", "aa", "--sync-prefix", "assets", "--out-dir", out)
	for _, file := range []string{"example", "snapshot"} {
		b, err := os.ReadFile(filepath.Join(out, file))
		if err != nil || string(b) != "source" {
			t.Fatal("pull output", err)
		}
	}
	if err := os.WriteFile(filepath.Join(root, "aa", filepath.FromSlash(m.Payload.RelPath)), []byte("corrupt"), 0600); err != nil {
		t.Fatal(err)
	}
	invoke(t, 4, "verify", "--id", "aa", "--slot", "db/full", "--json")
}

func TestCLIErrors(t *testing.T) {
	env(t)
	for _, out := range []string{"dest/", "dest\\"} {
		for _, args := range [][]string{
			{"pull", "--id", "aa", "--slot", "db", "--latest", "--out", out},
			{"auth", "login", "--client-file", "client.json", "--out", out},
		} {
			var o options
			if err := o.parse(args); err != errArgs {
				t.Errorf("expected argument error for %q, got %v", args, err)
			}
		}
	}
	invoke(t, 0, "--help")
	invoke(t, 0, "push", "--help")
	invoke(t, 3, "list", "--id", "aa", "--json")
	invoke(t, 3, "doctor", "--id", "bb")
	for _, args := range [][]string{
		{}, {"bad"}, {"init", "--id", "bad!"},
		{"auth"}, {"auth", "login", "--client-file", "private-text", "--out", "x"},
		{"push", "--id", "aa", "--file", "f", "--slot", "../path"},
		{"push", "--id", "aa", "--file", "f", "--slot", "db", "--meta", "client_secret=private-text"},
		{"prune", "--id", "aa", "--slot", "db", "--min-keep", "2", "--execute", "--json"},
		{"prune", "--id", "aa", "--slot", "db", "--dry-run", "--execute"},
		{"sync", "--concurrency", "private-text", "--json"},
		{"list", "--id", "aa", "--slot", "db", "--sync-prefix", "a"},
		{"pull", "--id", "aa", "--slot", "a", "--out", "o"},
		{"pull", "--id", "aa", "--sync-prefix", "a", "--latest", "--out-dir", "o"},
		{"verify", "--id", "aa", "--slot", "db", "--latest", "--run-id", "r"},
		{"doctor", "--Authorization", "private-text", "--json"},
		{"doctor", "private-text"},
	} {
		invoke(t, 1, args...)
	}
	t.Setenv("FBACKUP_BINDINGS_JSON", "private-text")
	invoke(t, 1, "doctor", "--json")
}

func TestCLIGoogleFailures(t *testing.T) {
	env(t)
	t.Setenv("FBACKUP_PROVIDER", "gdrive")
	t.Setenv("FBACKUP_GDRIVE_CREDENTIALS_FILE", filepath.Join(t.TempDir(), "missing"))
	invoke(t, 3, "list", "--id", "aa", "--json")
	t.Setenv("FBACKUP_GDRIVE_CREDENTIALS_FILE", "")
	invoke(t, 3, "list", "--id", "aa", "--json")
	invoke(t, 2, "doctor", "--json")
	var status atomic.Int32
	var calls atomic.Int32
	mock := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		w.WriteHeader(int(status.Load()))
		fmt.Fprint(w, `{"error":"invalid_grant","error_description":"private-text private-client private-refresh private-access Authorization"}`)
	}))
	defer mock.Close()
	t.Setenv("FBACKUP_GDRIVE_CREDENTIALS_JSON", fmt.Sprintf(`{"client_id":"id","client_secret":"private-client","refresh_token":"private-refresh","token_uri":%q}`, mock.URL))
	status.Store(400)
	out := invoke(t, 2, "doctor", "--json")
	if !strings.Contains(out, "invalid_grant") || calls.Load() != 1 {
		t.Fatal("invalid grant")
	}
	invoke(t, 3, "doctor", "--id", "unbound", "--json")
	if calls.Load() != 1 {
		t.Fatal("auth before binding")
	}
	status.Store(503)
	invoke(t, 5, "doctor", "--json")
	if calls.Load() != 6 {
		t.Fatal("expected bounded retries")
	}
}
