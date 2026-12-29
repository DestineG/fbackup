package service

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/DestineG/fbackup/internal/config"
	"github.com/DestineG/fbackup/internal/exitcode"
	"github.com/DestineG/fbackup/internal/model"
	"github.com/DestineG/fbackup/internal/target"
)

func check(t *testing.T, err error, code int) {
	t.Helper()
	if got := exitcode.Code(err); got != code {
		t.Fatalf("got %v (%d), want exit %d", err, got, code)
	}
}

func write(t *testing.T, name, body string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(name), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(name, []byte(body), 0600); err != nil {
		t.Fatal(err)
	}
}

func contents(t *testing.T, name string) string {
	t.Helper()
	b, err := os.ReadFile(name)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

func setup(t *testing.T) (Service, *target.LocalDirTarget, string) {
	t.Helper()
	local := &target.LocalDirTarget{Root: t.TempDir(), Bindings: model.Bindings{}}
	s := Service{Target: local}
	for _, id := range []string{"aa", "bb"} {
		binding, err := s.Init(t.Context(), id)
		check(t, err, 0)
		local.Bindings[id] = binding[id]
	}
	file := filepath.Join(t.TempDir(), "db.tar")
	write(t, file, "sample")
	return s, local, file
}

func push(t *testing.T, s Service, id, slot, file string) model.RunManifest {
	t.Helper()
	m, err := s.Push(t.Context(), id, slot, file, map[string]string{"source": "production"})
	check(t, err, 0)
	return m
}

func TestSnapshots(t *testing.T) {
	s, l, file := setup(t)
	ctx := t.Context()
	check(t, s.Doctor(ctx, ""), 0)
	check(t, s.Doctor(ctx, "aa"), 0)
	_, err := s.Verify(ctx, "aa", "db", "", true)
	check(t, err, 3)
	now := time.Date(2026, 4, 16, 12, 30, 0, 0, time.UTC)
	s.Now = func() time.Time { return now }
	m1 := push(t, s, "aa", "db", file)
	if m1.SchemaVersion != 1 || !config.ValidRunID(m1.RunID) || !strings.HasPrefix(m1.RunID, "20260416T123000Z-") || m1.Payload.RelPath != "snapshots/db/"+m1.RunID+"/db.tar" || m1.Payload.Size != 6 {
		t.Fatal("bad manifest", m1)
	}
	write(t, file, "changed")
	now = now.Add(time.Hour)
	m2 := push(t, s, "aa", "db", file)
	push(t, s, "aa", "db/nested", file)
	push(t, s, "bb", "db", file)
	write(t, filepath.Join(l.Root, "aa", "snapshots", "db", "orphan", "file"), "uncommitted")
	list, err := s.List(ctx, "aa", "db")
	check(t, err, 0)
	if len(list) != 2 || list[0].RunID != m2.RunID || list[1].RunID != m1.RunID || list[1].Meta["source"] != "production" {
		t.Fatal("slot, order or metadata", list)
	}
	list, err = s.List(ctx, "aa", "")
	check(t, err, 0)
	if len(list) != 3 {
		t.Fatal("expected three committed snapshots")
	}
	list, err = s.List(ctx, "bb", "")
	check(t, err, 0)
	if len(list) != 1 || list[0].BackupID != "bb" {
		t.Fatal("isolation")
	}
	for _, deep := range []bool{true, false} {
		latest, err := s.Verify(ctx, "aa", "db", "", deep)
		check(t, err, 0)
		if latest.RunID != m2.RunID {
			t.Fatal("bad latest")
		}
		m, err := s.Verify(ctx, "aa", "db", m1.RunID, deep)
		check(t, err, 0)
		if m.RunID != m1.RunID {
			t.Fatal("bad selected run")
		}
	}
	out := filepath.Join(t.TempDir(), "sub", "restored")
	p := PullOptions{Slot: "db", RunID: m1.RunID, Out: out}
	result, err := s.Pull(ctx, "aa", p)
	check(t, err, 0)
	if result.Restored != 1 || result.Bytes != 6 || contents(t, out) != "sample" {
		t.Fatal(result)
	}
	_, err = s.Pull(ctx, "bb", p)
	check(t, err, 3)
	write(t, filepath.Join(l.Root, "aa", filepath.FromSlash(m1.Payload.RelPath)), "tamper")
	_, err = s.Verify(ctx, "aa", "db", m1.RunID, false)
	check(t, err, 4)
	_, err = s.Pull(ctx, "aa", p)
	check(t, err, 4)
	if contents(t, out) != "sample" {
		t.Fatal("existing output lost")
	}
}

func TestNamespaceRequiredForEveryOperation(t *testing.T) {
	s, l, file := setup(t)
	ctx := t.Context()
	for _, id := range []string{"unbound", "swapped"} {
		l.Bindings["swapped"] = l.Bindings["bb"]
		_, err := s.Push(ctx, id, "db", file, nil)
		check(t, err, 3)
		_, err = s.Sync(ctx, id, "p", filepath.Dir(file), 2)
		check(t, err, 3)
		_, err = s.List(ctx, id, "")
		check(t, err, 3)
		_, err = s.ListSync(ctx, id, "p")
		check(t, err, 3)
		_, err = s.Verify(ctx, id, "db", "", false)
		check(t, err, 3)
		_, err = s.Pull(ctx, id, PullOptions{Slot: "db", Out: file})
		check(t, err, 3)
		_, err = s.Pull(ctx, id, PullOptions{SyncPrefix: "p", OutDir: filepath.Dir(file)})
		check(t, err, 3)
		_, err = s.Prune(ctx, id, "db", Retention{MinKeep: 3, Execute: true})
		check(t, err, 3)
		check(t, s.Doctor(ctx, id), 3)
	}
	if contents(t, file) != "sample" {
		t.Fatal("unbound pull touched destination")
	}
}

// Instrument the real local implementation to observe order and inject failures.
type observed struct {
	target.BackupTarget
	mu                   sync.Mutex
	writes, trash        []string
	failWrite, failTrash string
	corrupt              bool
	editListing          func([]model.RemoteObject)
	lists, active, peak  atomic.Int32
}

type observerNS struct {
	target.Namespace
	spy *observed
}

func (o *observed) VerifyNamespace(ctx context.Context, id string) (target.Namespace, error) {
	n, err := o.BackupTarget.VerifyNamespace(ctx, id)
	if err != nil {
		return nil, err
	}
	return &observerNS{n, o}, nil
}

func (n *observerNS) PutFile(ctx context.Context, rel string, src io.ReadSeeker, d model.Digest, prev *model.RemoteObject) (model.RemoteObject, error) {
	o := n.spy
	o.mu.Lock()
	o.writes = append(o.writes, rel)
	o.mu.Unlock()
	active := o.active.Add(1)
	defer o.active.Add(-1)
	for peak := o.peak.Load(); active > peak; peak = o.peak.Load() {
		if o.peak.CompareAndSwap(peak, active) {
			break
		}
	}
	if o.failWrite != "" && strings.HasPrefix(rel, o.failWrite) {
		return model.RemoteObject{}, exitcode.ErrTransient
	}
	return n.Namespace.PutFile(ctx, rel, src, d, prev)
}
func (n *observerNS) ListFiles(ctx context.Context, rel string) ([]model.RemoteObject, error) {
	n.spy.lists.Add(1)
	files, err := n.Namespace.ListFiles(ctx, rel)
	if err == nil && n.spy.editListing != nil {
		n.spy.editListing(files)
	}
	return files, err
}
func (n *observerNS) TrashFile(ctx context.Context, obj model.RemoteObject) error {
	o := n.spy
	o.trash = append(o.trash, obj.RelPath)
	if o.failTrash != "" && strings.HasPrefix(obj.RelPath, o.failTrash) {
		return exitcode.ErrTransient
	}
	return n.Namespace.TrashFile(ctx, obj)
}
func (n *observerNS) Download(ctx context.Context, obj model.RemoteObject, w io.Writer) error {
	if n.spy.corrupt && !strings.HasPrefix(obj.RelPath, "manifests/") {
		_, err := io.WriteString(w, "wrong bytes")
		return err
	}
	return n.Namespace.Download(ctx, obj, w)
}

func TestCommitAndDeepIntegrity(t *testing.T) {
	s, l, file := setup(t)
	ctx := t.Context()
	spy := &observed{BackupTarget: l, failWrite: "snapshots/"}
	s.Target = spy
	_, err := s.Push(ctx, "aa", "db", file, nil)
	check(t, err, 5)
	if len(spy.writes) != 1 || !strings.HasPrefix(spy.writes[0], "snapshots/") {
		t.Fatal("committed after payload failure")
	}
	spy.failWrite = "manifests/"
	_, err = s.Push(ctx, "aa", "db", file, nil)
	check(t, err, 5)
	if len(spy.writes) != 3 || !strings.HasPrefix(spy.writes[1], "snapshots/") || !strings.HasPrefix(spy.writes[2], "manifests/") {
		t.Fatal(spy.writes)
	}
	runs, err := s.List(ctx, "aa", "")
	check(t, err, 0)
	if len(runs) != 0 {
		t.Fatal("uncommitted run listed")
	}
	spy.failWrite = ""
	m := push(t, s, "aa", "db", file)
	temp := t.TempDir()
	for _, key := range []string{"TEMP", "TMP", "TMPDIR"} {
		t.Setenv(key, filepath.Join(temp, "does-not-exist"))
	}
	_, err = s.Verify(ctx, "aa", "db", m.RunID, true)
	check(t, err, 0)
	spy.corrupt = true
	_, err = s.Verify(ctx, "aa", "db", m.RunID, false)
	check(t, err, 0)
	_, err = s.Verify(ctx, "aa", "db", m.RunID, true)
	check(t, err, 4)
	out := filepath.Join(temp, "restore")
	write(t, out, "old")
	_, err = s.Pull(ctx, "aa", PullOptions{Slot: "db", Out: out})
	check(t, err, 4)
	entries, err := os.ReadDir(temp)
	if err != nil || len(entries) != 1 || contents(t, out) != "old" {
		t.Fatal("temp leak or corrupt output published")
	}
}

func TestPruneFloorOrderAndIsolation(t *testing.T) {
	s, l, file := setup(t)
	ctx := t.Context()
	spy := &observed{BackupTarget: l}
	s.Target = spy
	now := time.Date(2018, 1, 1, 0, 0, 0, 0, time.UTC)
	s.Now = func() time.Time { return now }
	var manifests []model.RunManifest
	for range 6 {
		manifests = append(manifests, push(t, s, "aa", "db", file))
		now = now.AddDate(0, 0, 1)
	}
	push(t, s, "bb", "db", file)
	push(t, s, "aa", "db/child", file)
	now = now.AddDate(5, 0, 0)
	r := Retention{KeepDaily: 14, KeepMonthly: 12, MinKeep: 2, Execute: true}
	_, err := s.Prune(ctx, "aa", "db", r)
	check(t, err, 1)
	r.MinKeep = 3
	r.Execute = false
	plan, err := s.Prune(ctx, "aa", "db", r)
	check(t, err, 0)
	if !plan.DryRun || len(plan.Keep) != 3 || len(plan.Delete) != 3 || len(spy.trash) != 0 || plan.Keep[2] != manifests[3].RunID {
		t.Fatal(plan, spy.trash)
	}
	r.Execute = true
	plan, err = s.Prune(ctx, "aa", "db", r)
	check(t, err, 0)
	if plan.DryRun || len(spy.trash) != 6 {
		t.Fatal(plan, spy.trash)
	}
	for i, rid := range plan.Delete {
		if spy.trash[2*i] != "manifests/db/"+rid+".json" || spy.trash[2*i+1] != "snapshots/db/"+rid+"/db.tar" {
			t.Fatal("wrong delete order", spy.trash)
		}
	}
	for _, tc := range []struct {
		id, slot string
		n        int
	}{{"aa", "db", 3}, {"bb", "db", 1}, {"aa", "db/child", 1}} {
		list, err := s.List(ctx, tc.id, tc.slot)
		check(t, err, 0)
		if len(list) != tc.n {
			t.Fatal("prune crossed slot or namespace", tc)
		}
	}
}

func TestPruneCalendarAndFailure(t *testing.T) {
	s, l, file := setup(t)
	spy := &observed{BackupTarget: l}
	s.Target = spy
	now := time.Date(2026, 3, 20, 12, 0, 0, 0, time.UTC)
	current := now
	s.Now = func() time.Time { return current }
	var runs []model.RunManifest
	for _, days := range []int{0, 1, 2, 14, 15, 20, 22, 48, 52, 90} {
		current = now.AddDate(0, 0, -days)
		runs = append(runs, push(t, s, "aa", "db", file))
	}
	current = now
	r := Retention{KeepDaily: 14, KeepMonthly: 3, MinKeep: 3}
	plan, err := s.Prune(t.Context(), "aa", "db", r)
	check(t, err, 0)
	for i, m := range runs {
		if slices.Contains(plan.Keep, m.RunID) != slices.Contains([]int{0, 1, 2, 3, 5, 7}, i) {
			t.Errorf("wrong GFS decision for index %d", i)
		}
	}
	r.Execute = true
	spy.failTrash = "manifests/"
	_, err = s.Prune(t.Context(), "aa", "db", r)
	check(t, err, 5)
	if len(spy.trash) != 1 || !strings.HasPrefix(spy.trash[0], "manifests/") {
		t.Fatal("payload touched on manifest failure")
	}
	spy.failTrash = "snapshots/"
	_, err = s.Prune(t.Context(), "aa", "db", r)
	check(t, err, 5)
	if len(spy.trash) != 3 {
		t.Fatal(spy.trash)
	}
	first := runs[4]
	_, err = s.Verify(t.Context(), "aa", "db", first.RunID, false)
	check(t, err, 3)
	if contents(t, filepath.Join(l.Root, "aa", filepath.FromSlash(first.Payload.RelPath))) != "sample" {
		t.Fatal("missing orphan payload")
	}
}

func TestSyncRequiresBothHashes(t *testing.T) {
	s, l, file := setup(t)
	dir := filepath.Dir(file)
	_, err := s.Sync(t.Context(), "aa", "p", dir, 1)
	check(t, err, 0)
	spy := &observed{BackupTarget: l}
	s.Target = spy
	for _, tc := range []struct {
		name string
		edit func(*model.RemoteObject)
	}{
		{"missing SHA256", func(o *model.RemoteObject) { o.SHA256 = "" }},
		{"different MD5", func(o *model.RemoteObject) { o.MD5 = strings.Repeat("0", 32) }},
		{"different size", func(o *model.RemoteObject) { o.Size++ }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			spy.writes = nil
			spy.editListing = func(files []model.RemoteObject) { tc.edit(&files[0]) }
			got, err := s.Sync(t.Context(), "aa", "p", dir, 1)
			check(t, err, 0)
			if got.Uploaded != 1 || got.Skipped != 0 || !slices.Equal(spy.writes, []string{"sync/p/db.tar"}) {
				t.Fatalf("expected repair, got %+v, writes %v", got, spy.writes)
			}
		})
	}
}

func TestSyncIncrementalAndPull(t *testing.T) {
	s, l, file := setup(t)
	spy := &observed{BackupTarget: l}
	s.Target = spy
	dir := filepath.Dir(file)
	ctx := t.Context()
	for i := range 10 {
		write(t, filepath.Join(dir, "sub", fmt.Sprint(i)), "old")
	}
	first, err := s.Sync(ctx, "aa", "assets/site", dir, 2)
	check(t, err, 0)
	if first.Uploaded != 11 || first.Bytes != 36 || spy.lists.Load() != 1 || spy.peak.Load() > 2 {
		t.Fatal(first, spy.lists.Load(), spy.peak.Load())
	}
	write(t, filepath.Join(dir, "sub", "0"), "new")
	write(t, filepath.Join(dir, "zero"), "")
	if err = os.Remove(file); err != nil {
		t.Fatal(err)
	}
	second, err := s.Sync(ctx, "aa", "assets/site", dir, 2)
	check(t, err, 0)
	if second.Uploaded != 2 || second.Bytes != 3 || second.Skipped != 9 || spy.lists.Load() != 2 || len(spy.trash) != 0 {
		t.Fatal(second)
	}
	list, err := s.ListSync(ctx, "aa", "assets/site")
	check(t, err, 0)
	if list.Count != 12 || list.Bytes != 36 {
		t.Fatal(list)
	}
	other, err := s.ListSync(ctx, "bb", "assets/site")
	check(t, err, 0)
	if other.Count != 0 {
		t.Fatal("sync crossed namespace")
	}
	out := t.TempDir()
	p := PullOptions{SyncPrefix: "assets/site", OutDir: out}
	result, err := s.Pull(ctx, "aa", p)
	check(t, err, 0)
	if result.Restored != 12 || contents(t, filepath.Join(out, "db.tar")) != "sample" || contents(t, filepath.Join(out, "sub", "0")) != "new" {
		t.Fatal(result)
	}
	spy.corrupt = true
	_, err = s.Pull(ctx, "aa", p)
	check(t, err, 4)
	if contents(t, filepath.Join(out, "db.tar")) != "sample" {
		t.Fatal("sync pull overwrote valid result")
	}
	spy.failWrite = "sync/"
	_, err = s.Sync(ctx, "aa", "new", dir, 3)
	check(t, err, 5)
}

func TestTamperedManifest(t *testing.T) {
	s, l, file := setup(t)
	m := push(t, s, "aa", "db", file)
	p := filepath.Join(l.Root, "aa", "manifests", "db", m.RunID+".json")
	for _, mutate := range []func(*model.RunManifest){
		func(m *model.RunManifest) { m.BackupID = "bb" },
		func(m *model.RunManifest) { m.Slot = "other" },
		func(m *model.RunManifest) { m.SchemaVersion++ },
		func(m *model.RunManifest) { m.Payload.RelPath = "../bb/file" },
		func(m *model.RunManifest) { m.Payload.SHA256 = "zz" },
		func(m *model.RunManifest) { m.RunID = "other" },
	} {
		changed := m
		mutate(&changed)
		b, _ := json.Marshal(changed)
		write(t, p, string(b))
		_, err := s.Verify(t.Context(), "aa", "db", m.RunID, false)
		check(t, err, 4)
		_, err = s.Prune(t.Context(), "aa", "db", Retention{MinKeep: 3, Execute: true})
		check(t, err, 4)
	}
}

func TestBadInput(t *testing.T) {
	s, _, file := setup(t)
	ctx := t.Context()
	_, err := s.Push(ctx, "aa", "bad//slot", file, nil)
	check(t, err, 1)
	_, err = s.Push(ctx, "aa", "db", file, map[string]string{"client_secret": "private"})
	check(t, err, 1)
	_, err = s.Sync(ctx, "aa", "p", filepath.Dir(file), 0)
	check(t, err, 1)
	_, err = s.Sync(ctx, "aa", "../b", filepath.Dir(file), 1)
	check(t, err, 1)
	_, err = s.List(ctx, "a", "")
	check(t, err, 1)
	_, err = s.ListSync(ctx, "aa", "x\\y")
	check(t, err, 1)
	_, err = s.Verify(ctx, "aa", "db", "../other", true)
	check(t, err, 1)
	_, err = s.Pull(ctx, "aa", PullOptions{Slot: "db", Out: model.MetaName})
	check(t, err, 1)
	for _, sep := range []string{"/", "\\"} {
		_, err = s.Pull(ctx, "aa", PullOptions{Slot: "db", Out: file + sep})
		if err != config.ErrPath {
			t.Errorf("trailing %q: got %v, want path error", sep, err)
		}
	}
	_, err = s.Prune(ctx, "aa", "db", Retention{MinKeep: 3, KeepMonthly: -1})
	check(t, err, 1)
}

func TestLocalSyncAtRestIntegrity(t *testing.T) {
	s, l, file := setup(t)
	ctx := t.Context()
	dir := filepath.Dir(file)
	_, err := s.Sync(ctx, "aa", "p", dir, 2)
	check(t, err, 0)
	write(t, filepath.Join(l.Root, "aa", "sync", "p", "db.tar"), "broken")
	p := PullOptions{SyncPrefix: "p", OutDir: t.TempDir()}
	_, err = s.Pull(ctx, "aa", p)
	check(t, err, 4)
	if _, err = os.Stat(filepath.Join(p.OutDir, "db.tar")); !os.IsNotExist(err) {
		t.Fatal("corrupt file published")
	}
	repaired, err := s.Sync(ctx, "aa", "p", dir, 2)
	check(t, err, 0)
	if repaired.Uploaded != 1 {
		t.Fatal("corrupt item skipped")
	}
	_, err = s.Pull(ctx, "aa", p)
	check(t, err, 0)
	if contents(t, filepath.Join(p.OutDir, "db.tar")) != "sample" {
		t.Fatal("repair failed")
	}
}
