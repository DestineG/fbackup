package service

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"io"
	"os"
	"path"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/DestineG/fbackup/internal/config"
	"github.com/DestineG/fbackup/internal/exitcode"
	"github.com/DestineG/fbackup/internal/model"
	"github.com/DestineG/fbackup/internal/target"
)

type Service struct {
	Target target.BackupTarget
	Now    func() time.Time
}

func (s Service) now() time.Time {
	if s.Now != nil {
		return s.Now().UTC()
	}
	return time.Now().UTC()
}

func (s Service) Init(ctx context.Context, id string) (model.Bindings, error) {
	if !config.ValidID(id) {
		return nil, config.ErrID
	}
	return s.Target.Init(ctx, id)
}

func (s Service) Doctor(ctx context.Context, id string) error {
	if id == "" {
		return s.Target.Doctor(ctx)
	}
	// The verified reads also prove connectivity. Never probe before checking a binding.
	ns, err := s.open(ctx, id)
	if err != nil {
		return err
	}
	return ns.Close()
}

func (s Service) open(ctx context.Context, id string) (target.Namespace, error) {
	if !config.ValidID(id) {
		return nil, config.ErrID
	}
	return s.Target.VerifyNamespace(ctx, id)
}

const (
	timeLayout  = "20060102T150405Z"
	maxManifest = 1 << 20
)

func validMeta(meta map[string]string) bool {
	for k, v := range meta {
		if strings.TrimSpace(k) == "" || config.Sensitive(k) || config.Sensitive(v) {
			return false
		}
	}
	return true
}

func hashSource(f *os.File) (model.Digest, error) {
	fi, err := f.Stat()
	if err != nil || !fi.Mode().IsRegular() {
		return model.Digest{}, config.ErrPath
	}
	d, err := target.Measure(f, io.Discard)
	if err != nil {
		return d, err
	}
	_, err = f.Seek(0, io.SeekStart)
	return d, err
}

func (s Service) Push(ctx context.Context, id, slot, file string, meta map[string]string) (model.RunManifest, error) {
	var m model.RunManifest
	if !config.ValidSlot(slot) {
		return m, config.ErrSlot
	}
	name := filepath.Base(file)
	if !config.ValidBasename(name) {
		return m, config.ErrPath
	}
	if !validMeta(meta) {
		return m, exitcode.New(exitcode.ExitGeneral, "invalid or sensitive metadata")
	}
	ns, err := s.open(ctx, id)
	if err != nil {
		return m, err
	}
	defer ns.Close()
	f, err := os.Open(file)
	if err != nil {
		return m, exitcode.New(exitcode.ExitGeneral, "cannot open source file")
	}
	defer f.Close()
	d, err := hashSource(f)
	if err != nil {
		return m, err
	}
	now := s.now()
	var suffix [4]byte
	if _, err = rand.Read(suffix[:]); err != nil {
		return m, err
	}
	run := now.Format(timeLayout) + "-" + hex.EncodeToString(suffix[:])
	rel := "snapshots/" + slot + "/" + run + "/" + name
	m = model.RunManifest{SchemaVersion: model.SchemaVersion, BackupID: id, Slot: slot, RunID: run, CreatedAt: now, Payload: model.RemoteObject{RelPath: rel, Digest: d}, Meta: meta}
	data, err := json.Marshal(m)
	if err != nil || len(data) > maxManifest {
		return m, exitcode.New(exitcode.ExitGeneral, "invalid or oversized manifest")
	}
	obj, err := ns.PutFile(ctx, rel, f, d, nil)
	if err != nil {
		return m, err
	}
	if obj.RelPath != rel || obj.Digest != d {
		return m, exitcode.ErrIntegrity
	}
	// The manifest is the commit record. A payload alone is never a snapshot.
	manifestDigest, _ := target.Measure(bytes.NewReader(data), io.Discard)
	_, err = ns.PutFile(ctx, "manifests/"+slot+"/"+run+".json", bytes.NewReader(data), manifestDigest, nil)
	return m, err
}

type committed struct {
	manifest model.RunManifest
	object   model.RemoteObject
}

func validHex(s string, size int) bool {
	if len(s) != size {
		return false
	}
	_, err := hex.DecodeString(s)
	return err == nil
}

func validManifest(m model.RunManifest, id, rel string) bool {
	name := path.Base(m.Payload.RelPath)
	return m.SchemaVersion == model.SchemaVersion && m.BackupID == id &&
		config.ValidSlot(m.Slot) && config.ValidRunID(m.RunID) && !m.CreatedAt.IsZero() &&
		strings.HasPrefix(m.RunID, m.CreatedAt.UTC().Format(timeLayout)+"-") &&
		rel == "manifests/"+m.Slot+"/"+m.RunID+".json" && config.ValidBasename(name) &&
		m.Payload.RelPath == "snapshots/"+m.Slot+"/"+m.RunID+"/"+name &&
		m.Payload.Size >= 0 && validHex(m.Payload.SHA256, 64) && validHex(m.Payload.MD5, 32) && validMeta(m.Meta)
}

type boundedBuffer struct{ data bytes.Buffer }

func (b *boundedBuffer) Write(p []byte) (int, error) {
	if len(p) > maxManifest-b.data.Len() {
		return 0, exitcode.ErrIntegrity
	}
	return b.data.Write(p)
}

func readManifest(ctx context.Context, ns target.Namespace, id string, obj model.RemoteObject) (committed, error) {
	var c committed
	if obj.Size < 1 || obj.Size > maxManifest {
		return c, exitcode.ErrIntegrity
	}
	var buf boundedBuffer
	if err := ns.Download(ctx, obj, &buf); err != nil {
		return c, err
	}
	raw := buf.data.Bytes()
	d, _ := target.Measure(bytes.NewReader(raw), io.Discard)
	if d != obj.Digest || json.Unmarshal(raw, &c.manifest) != nil || !validManifest(c.manifest, id, obj.RelPath) {
		return c, exitcode.ErrIntegrity
	}
	c.object = obj
	return c, nil
}

func committedRuns(ctx context.Context, ns target.Namespace, id, slot string) ([]committed, error) {
	prefix := "manifests"
	if slot != "" {
		prefix += "/" + slot
	}
	objects, err := ns.ListFiles(ctx, prefix)
	if err != nil {
		return nil, err
	}
	runs := make([]committed, 0, len(objects))
	for _, obj := range objects {
		if slot != "" && path.Dir(obj.RelPath) != prefix {
			continue
		} // Exclude nested slots.
		base := path.Base(obj.RelPath)
		rid, ok := strings.CutSuffix(base, ".json")
		if !ok || !config.ValidRunID(rid) {
			continue
		}
		c, err := readManifest(ctx, ns, id, obj)
		if err != nil {
			return nil, err
		}
		runs = append(runs, c)
	}
	sort.Slice(runs, func(i, j int) bool {
		a, b := runs[i].manifest, runs[j].manifest
		if a.CreatedAt.Equal(b.CreatedAt) {
			return a.RunID > b.RunID
		}
		return a.CreatedAt.After(b.CreatedAt)
	})
	return runs, nil
}

func (s Service) List(ctx context.Context, id, slot string) ([]model.RunManifest, error) {
	if slot != "" && !config.ValidSlot(slot) {
		return nil, config.ErrSlot
	}
	ns, err := s.open(ctx, id)
	if err != nil {
		return nil, err
	}
	defer ns.Close()
	runs, err := committedRuns(ctx, ns, id, slot)
	if err != nil {
		return nil, err
	}
	result := make([]model.RunManifest, len(runs))
	for i, c := range runs {
		result[i] = c.manifest
	}
	return result, nil
}

func payload(ctx context.Context, ns target.Namespace, m model.RunManifest) (model.RemoteObject, error) {
	obj, err := ns.StatFile(ctx, m.Payload.RelPath)
	if err != nil {
		return obj, err
	}
	if obj.RelPath != m.Payload.RelPath || obj.Digest != m.Payload.Digest {
		return obj, exitcode.ErrIntegrity
	}
	return obj, nil
}

func resolve(ctx context.Context, ns target.Namespace, id, slot, run string) (model.RunManifest, model.RemoteObject, error) {
	var c committed
	var err error
	if run == "" {
		runs, e := committedRuns(ctx, ns, id, slot)
		if e != nil {
			err = e
		} else if len(runs) == 0 {
			err = exitcode.ErrNotFound
		} else {
			c = runs[0]
		}
	} else {
		obj, e := ns.StatFile(ctx, "manifests/"+slot+"/"+run+".json")
		if e != nil {
			err = e
		} else {
			c, err = readManifest(ctx, ns, id, obj)
		}
	}
	if err != nil {
		return c.manifest, model.RemoteObject{}, err
	}
	obj, err := payload(ctx, ns, c.manifest)
	return c.manifest, obj, err
}

func validateRun(slot, run string) error {
	if !config.ValidSlot(slot) {
		return config.ErrSlot
	}
	if run != "" && !config.ValidRunID(run) {
		return exitcode.New(exitcode.ExitGeneral, "invalid run id")
	}
	return nil
}

// An empty run selects the latest committed snapshot.
func (s Service) Verify(ctx context.Context, id, slot, run string, deep bool) (model.RunManifest, error) {
	if err := validateRun(slot, run); err != nil {
		return model.RunManifest{}, err
	}
	ns, err := s.open(ctx, id)
	if err != nil {
		return model.RunManifest{}, err
	}
	defer ns.Close()
	m, obj, err := resolve(ctx, ns, id, slot, run)
	if err != nil || !deep {
		return m, err
	}
	return m, downloadVerified(ctx, ns, obj, io.Discard)
}

type Retention struct {
	KeepDaily, KeepMonthly, MinKeep int
	Execute                         bool
}

func (r Retention) Validate() error {
	if r.MinKeep < 3 {
		return exitcode.New(exitcode.ExitGeneral, "min-keep must be at least 3")
	}
	if r.KeepDaily < 0 || r.KeepMonthly < 0 {
		return exitcode.New(exitcode.ExitGeneral, "retention counts must be non-negative")
	}
	return nil
}

func (s Service) Prune(ctx context.Context, id, slot string, r Retention) (model.PrunePlan, error) {
	plan := model.PrunePlan{DryRun: !r.Execute, Keep: []string{}, Delete: []string{}}
	if err := r.Validate(); err != nil {
		return plan, err
	}
	if !config.ValidSlot(slot) {
		return plan, config.ErrSlot
	}
	ns, err := s.open(ctx, id)
	if err != nil {
		return plan, err
	}
	defer ns.Close()
	runs, err := committedRuns(ctx, ns, id, slot)
	if err != nil {
		return plan, err
	}
	now := s.now()
	months := map[int]bool{}
	for i, c := range runs {
		m := c.manifest
		date := m.CreatedAt.UTC()
		age := (now.Year()-date.Year())*12 + int(now.Month()-date.Month())
		monthly := age >= 0 && age < r.KeepMonthly && !months[age]
		months[age] = true
		daily := r.KeepDaily > 0 && !date.Before(now.AddDate(0, 0, -r.KeepDaily))
		if i < r.MinKeep || daily || monthly || date.After(now) {
			plan.Keep = append(plan.Keep, m.RunID)
			continue
		}
		plan.Delete = append(plan.Delete, m.RunID)
		if !r.Execute {
			continue
		}
		obj, err := payload(ctx, ns, m)
		if err != nil {
			return plan, err
		}
		// A failure can leave an unreferenced payload, never a dangling manifest.
		if err = ns.TrashFile(ctx, c.object); err != nil {
			return plan, err
		}
		if err = ns.TrashFile(ctx, obj); err != nil {
			return plan, err
		}
	}
	return plan, nil
}
