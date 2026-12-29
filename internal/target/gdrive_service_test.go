package target_test

import (
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/DestineG/fbackup/internal/exitcode"
	"github.com/DestineG/fbackup/internal/service"
	"github.com/DestineG/fbackup/internal/target"
)

func TestDriveLongUTF8PushAndSync(t *testing.T) {
	const files = "/drive/v3/files"
	var mu sync.Mutex
	var uploads []map[string]string
	var dirs int
	g := target.NewTestDrive(t, func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		switch {
		case r.Method == "GET" && r.URL.Path == files:
			fmt.Fprint(w, `{"files":[]}`)
		case r.Method == "POST" && r.URL.Path == files:
			dirs++
			fmt.Fprintf(w, `{"id":"dir-%d"}`, dirs)
		case r.Method == "POST" && r.URL.Path == "/upload"+files:
			var meta struct {
				Props map[string]string `json:"appProperties"`
			}
			if err := json.NewDecoder(r.Body).Decode(&meta); err != nil {
				t.Error(err)
			}
			uploads = append(uploads, meta.Props)
			w.Header().Set("Location", "/session")
		case r.Method == "PUT" && r.URL.Path == "/session":
			d, err := target.Measure(r.Body, io.Discard)
			if err != nil || d.SHA256 != uploads[len(uploads)-1]["fbackup_sha256"] {
				t.Error("invalid content digest", err)
			}
			fmt.Fprintf(w, `{"id":"file-%d","size":"%d","md5Checksum":%q}`, len(uploads), d.Size, d.MD5)
		default:
			t.Errorf("unexpected request %s %s", r.Method, r.URL.Path)
			w.WriteHeader(400)
		}
	})
	s := service.Service{Target: g}
	dir := t.TempDir()
	name := strings.Repeat("备份", 22) + ".txt"
	src := filepath.Join(dir, name)
	if err := os.WriteFile(src, []byte("测试数据"), 0600); err != nil {
		t.Fatal(err)
	}
	slot := strings.Repeat("a", 63)
	m, err := s.Push(t.Context(), "aa", slot, src, nil)
	if err != nil {
		t.Fatal("push", err)
	}
	prefix := strings.Repeat("长路径/", 12) + "资料"
	result, err := s.Sync(t.Context(), "aa", prefix, dir, 1)
	if err != nil || result.Uploaded != 1 {
		t.Fatal("sync", result, err)
	}
	mu.Lock()
	defer mu.Unlock()
	want := []string{m.Payload.RelPath, "manifests/" + slot + "/" + m.RunID + ".json", "sync/" + prefix + "/" + name}
	if len(uploads) != len(want) {
		t.Fatal("wrong upload count", len(uploads))
	}
	for i, rel := range want {
		_, legacy := uploads[i]["fbackup_rel_path"]
		if legacy || uploads[i]["fbackup_rel_sha256"] != fmt.Sprintf("%x", sha256.Sum256([]byte(rel))) {
			t.Errorf("wrong path property for %s", rel)
		}
	}
}

func TestDriveOversizedManifestDownload(t *testing.T) {
	const folder = "application/vnd.google-apps.folder"
	var downloaded atomic.Bool
	g := target.NewTestDrive(t, func(w http.ResponseWriter, r *http.Request) {
		q := r.URL.Query().Get("q")
		switch {
		case strings.Contains(q, "'folder' in parents"):
			fmt.Fprintf(w, `{"files":[{"id":"m","name":"manifests","mimeType":%q}]}`, folder)
		case strings.Contains(q, "'m' in parents"):
			fmt.Fprintf(w, `{"files":[{"id":"slot","name":"db","mimeType":%q}]}`, folder)
		case strings.Contains(q, "'slot' in parents"):
			// The listing passes the size pre-check. Only the download reveals the overflow.
			fmt.Fprint(w, `{"files":[{"id":"run","name":"20260101T000000Z-0123abcd.json","size":"1048576"}]}`)
		case r.URL.Path == "/drive/v3/files/run" && r.URL.Query().Get("alt") == "media":
			downloaded.Store(true)
			io.WriteString(w, strings.Repeat(" ", (1<<20)+1))
		default:
			t.Error("unexpected request", r.URL.Path, q)
			w.WriteHeader(400)
		}
	})
	s := service.Service{Target: g}
	if _, err := s.List(t.Context(), "aa", "db"); err != exitcode.ErrIntegrity {
		t.Fatalf("oversized manifest returned %v (exit %d), want exit 4", err, exitcode.Code(err))
	}
	if !downloaded.Load() {
		t.Fatal("did not test the manifest download limit")
	}
}
