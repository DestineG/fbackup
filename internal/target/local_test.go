package target

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/DestineG/fbackup/internal/exitcode"
	"github.com/DestineG/fbackup/internal/model"
)

func requireCode(t *testing.T, err error, want int) {
	t.Helper()
	if got := exitcode.Code(err); got != want {
		t.Fatalf("exit %d, want %d (error %v)", got, want, err)
	}
}

func digest(t *testing.T, s string) model.Digest {
	t.Helper()
	d, err := Measure(strings.NewReader(s), io.Discard)
	if err != nil {
		t.Fatal(err)
	}
	return d
}

func localSetup(t *testing.T) (*LocalDirTarget, string) {
	t.Helper()
	local := &LocalDirTarget{Root: t.TempDir()}
	b, err := local.Init(t.Context(), "aa")
	if err != nil {
		t.Fatal(err)
	}
	local.Bindings = b
	return local, b["aa"].Local.RootDir
}

func TestLocalLifecycle(t *testing.T) {
	ctx := t.Context()
	l, root := localSetup(t)
	requireCode(t, l.Doctor(ctx), 0)
	raw, err := os.ReadFile(filepath.Join(root, model.MetaName))
	if err != nil {
		t.Fatal(err)
	}
	var meta model.NamespaceMeta
	if json.Unmarshal(raw, &meta) != nil || meta.BackupID != "aa" || meta.SchemaVersion != 1 || meta.CreatedAt.IsZero() || meta.AppProperties["fbackup_role"] != "namespace_meta" {
		t.Fatal("bad metadata")
	}
	_, err = l.Init(ctx, "aa")
	requireCode(t, err, 3)
	_, err = (&LocalDirTarget{Root: l.Root}).Init(ctx, "aa")
	requireCode(t, err, 3)
	ns, err := l.VerifyNamespace(ctx, "aa")
	if err != nil {
		t.Fatal(err)
	}
	defer ns.Close()
	files, err := ns.ListFiles(ctx, "sync/missing")
	if err != nil || len(files) != 0 {
		t.Fatal(files, err)
	}
	const rel = "sync/assets/sub/a.txt"
	obj, err := ns.PutFile(ctx, rel, strings.NewReader("abc"), digest(t, "abc"), nil)
	if err != nil {
		t.Fatal(err)
	}
	if obj.MD5 != "900150983cd24fb0d6963f7d28e17f72" || obj.SHA256 != "ba7816bf8f01cfea414140de5dae2223b00361a396177a9cb410ff61f20015ad" {
		t.Fatal("hash")
	}
	_, err = ns.PutFile(ctx, rel, strings.NewReader("broken"), obj.Digest, &obj)
	requireCode(t, err, 4)
	info, err := ns.StatFile(ctx, rel)
	if err != nil || info != obj {
		t.Fatal(info, err)
	}
	var buf bytes.Buffer
	if err = ns.Download(ctx, obj, &buf); err != nil || buf.String() != "abc" {
		t.Fatal(err)
	}
	obj, err = ns.PutFile(ctx, rel, strings.NewReader("updated"), digest(t, "updated"), &obj)
	if err != nil {
		t.Fatal(err)
	}
	files, err = ns.ListFiles(ctx, "sync")
	if err != nil || len(files) != 1 || files[0] != obj {
		t.Fatal(files, err)
	}
	for _, bad := range []string{model.MetaName, ".trash/sub", "../secret", "snapshots/../../other", "a\\b"} {
		_, err = ns.PutFile(ctx, bad, strings.NewReader(""), digest(t, ""), nil)
		requireCode(t, err, 1)
		_, err = ns.StatFile(ctx, bad)
		requireCode(t, err, 1)
		_, err = ns.ListFiles(ctx, bad)
		requireCode(t, err, 1)
	}
	if err = ns.TrashFile(ctx, obj); err != nil {
		t.Fatal(err)
	}
	_, err = ns.StatFile(ctx, rel)
	requireCode(t, err, 3)
	hits, err := filepath.Glob(filepath.Join(root, ".trash", "*", filepath.FromSlash(rel)))
	if err != nil || len(hits) != 1 {
		t.Fatal(hits, err)
	}
	b, err := os.ReadFile(hits[0])
	if err != nil || string(b) != "updated" {
		t.Fatal(err)
	}
	tmp, _ := filepath.Glob(filepath.Join(root, "sync", "assets", "sub", ".fbackup-tmp-*"))
	if len(tmp) != 0 {
		t.Fatal("orphan temporary file")
	}
}

func TestLocalBindingsFailClosed(t *testing.T) {
	l, dir := localSetup(t)
	l.Bindings["bb"] = l.Bindings["aa"]
	for _, id := range []string{"bb", "cc"} {
		_, err := l.VerifyNamespace(t.Context(), id)
		requireCode(t, err, 3)
	}
	for _, text := range []string{`{"backup_id":"aa","schema_version":2}`, `{"backup_id":"bb","schema_version":1}`, `{`, strings.Repeat(" ", 65537)} {
		if err := os.WriteFile(filepath.Join(dir, model.MetaName), []byte(text), 0600); err != nil {
			t.Fatal(err)
		}
		_, err := l.VerifyNamespace(t.Context(), "aa")
		requireCode(t, err, 3)
	}
	if err := os.Remove(filepath.Join(dir, model.MetaName)); err != nil {
		t.Fatal(err)
	}
	_, err := l.VerifyNamespace(t.Context(), "aa")
	requireCode(t, err, 3)
	if _, err = os.Stat(filepath.Join(l.Root, "cc")); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("runtime created a namespace")
	}
}

func TestLocalAtomicAndLinks(t *testing.T) {
	l, dir := localSetup(t)
	ns, err := l.VerifyNamespace(t.Context(), "aa")
	if err != nil {
		t.Fatal(err)
	}
	defer ns.Close()
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	_, err = ns.PutFile(ctx, "a/file", strings.NewReader("a"), digest(t, "a"), nil)
	if !errors.Is(err, context.Canceled) {
		t.Fatal(err)
	}
	if _, err = os.Stat(filepath.Join(dir, "a", "file")); !os.IsNotExist(err) {
		t.Fatal("canceled upload published")
	}
	outside := t.TempDir()
	if err = os.Symlink(outside, filepath.Join(dir, "link")); err == nil {
		_, err = ns.PutFile(t.Context(), "link/file", strings.NewReader("x"), digest(t, "x"), nil)
		requireCode(t, err, 1)
		if _, err = os.Stat(filepath.Join(outside, "file")); !os.IsNotExist(err) {
			t.Fatal("link followed")
		}
	}
}

func TestLocalConcurrentInit(t *testing.T) {
	l := LocalDirTarget{Root: t.TempDir()}
	var wins atomic.Int32
	var wg sync.WaitGroup
	for range 8 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, err := l.Init(t.Context(), "aa")
			if err == nil {
				wins.Add(1)
			} else if exitcode.Code(err) != 3 {
				t.Errorf("init: %v", err)
			}
		}()
	}
	wg.Wait()
	if wins.Load() != 1 {
		t.Fatal("multiple claims")
	}
}

func TestRenamedNamespaceNotDuplicated(t *testing.T) {
	l, dir := localSetup(t)
	if err := os.Rename(dir, filepath.Join(l.Root, "renamed")); err != nil {
		t.Fatal(err)
	}
	l.Bindings = nil
	_, err := l.Init(t.Context(), "aa")
	requireCode(t, err, 3)
	if _, err := os.Stat(dir); !os.IsNotExist(err) {
		t.Fatal("duplicate namespace")
	}
}
