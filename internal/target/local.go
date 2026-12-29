package target

import (
	"context"
	"crypto/rand"
	"errors"
	"io"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"sort"
	"strings"

	"github.com/DestineG/fbackup/internal/config"
	"github.com/DestineG/fbackup/internal/exitcode"
	"github.com/DestineG/fbackup/internal/model"
)

type LocalDirTarget struct {
	Root     string
	Bindings model.Bindings
}

func (t *LocalDirTarget) Doctor(ctx context.Context) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if t.Root == "" {
		return exitcode.New(exitcode.ExitGeneral, "local root is not configured")
	}
	d, err := os.OpenRoot(t.Root)
	if err != nil {
		return exitcode.New(exitcode.ExitGeneral, "cannot open local root")
	}
	return d.Close()
}

func (t *LocalDirTarget) Init(ctx context.Context, id string) (model.Bindings, error) {
	if !config.ValidID(id) {
		return nil, config.ErrID
	}
	if t.Bindings[id].Local != nil {
		return nil, exitcode.ErrConflict
	}
	if t.Root == "" {
		return nil, exitcode.New(exitcode.ExitGeneral, "set FBACKUP_LOCAL_ROOT for initialization")
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	root, err := filepath.Abs(t.Root)
	if err != nil {
		return nil, err
	}
	if err = os.MkdirAll(root, 0700); err != nil {
		return nil, err
	}
	// An operator may have renamed a previously initialized directory.
	entries, err := os.ReadDir(root)
	if err != nil {
		return nil, err
	}
	for _, entry := range entries {
		if !entry.IsDir() {
			continue
		}
		meta := filepath.Join(root, entry.Name(), model.MetaName)
		info, err := os.Lstat(meta)
		if errors.Is(err, fs.ErrNotExist) {
			continue
		}
		if err != nil {
			return nil, err
		}
		if !info.Mode().IsRegular() {
			continue
		}
		f, err := os.Open(meta)
		if err != nil {
			return nil, err
		}
		match := checkMeta(f, id) == nil
		f.Close()
		if match {
			return nil, exitcode.ErrConflict
		}
	}
	dir := filepath.Join(root, id)
	// Mkdir is the exclusive claim. Never adopt or repair a pre-existing directory.
	if err = os.Mkdir(dir, 0700); errors.Is(err, fs.ErrExist) {
		return nil, exitcode.ErrConflict
	}
	if err != nil {
		return nil, err
	}
	ns, err := os.OpenRoot(dir)
	if err != nil {
		return nil, err
	}
	defer ns.Close()
	data, _ := namespaceMeta(id)
	err = writeAtomic(ns, model.MetaName, func(w io.Writer) error { _, e := w.Write(data); return e })
	if err != nil {
		return nil, err
	}
	return model.Bindings{id: {Local: &model.LocalBinding{RootDir: dir}}}, nil
}

type localNamespace struct{ root *os.Root }

func (l *localNamespace) Close() error { return l.root.Close() }

func (t *LocalDirTarget) VerifyNamespace(ctx context.Context, id string) (Namespace, error) {
	if !config.ValidID(id) {
		return nil, config.ErrID
	}
	binding := t.Bindings[id].Local
	if binding == nil || binding.RootDir == "" {
		return nil, exitcode.ErrMismatch
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	info, err := os.Lstat(binding.RootDir)
	if err != nil || !info.IsDir() {
		return nil, exitcode.ErrMismatch
	}
	root, err := os.OpenRoot(binding.RootDir)
	if err != nil {
		return nil, exitcode.ErrMismatch
	}
	if fi, e := root.Lstat(model.MetaName); e == nil && fi.Mode().IsRegular() {
		if f, e := root.Open(model.MetaName); e == nil {
			err = checkMeta(f, id)
			f.Close()
			if err == nil {
				return &localNamespace{root}, nil
			}
		}
	}
	root.Close()
	return nil, exitcode.ErrMismatch
}

// os.Root confines I/O even when a component changes during an operation.
// Reject internal links as well, so a slot cannot alias another slot.
func checkComponents(root *os.Root, rel string) error {
	name := ""
	for part := range strings.SplitSeq(rel, "/") {
		name = path.Join(name, part)
		fi, err := root.Lstat(name)
		if errors.Is(err, fs.ErrNotExist) {
			return nil
		}
		if err != nil {
			return err
		}
		if fi.Mode()&os.ModeSymlink != 0 {
			return config.ErrPath
		}
	}
	return nil
}

func writeAtomic(root *os.Root, rel string, write func(io.Writer) error) error {
	if err := checkComponents(root, rel); err != nil {
		return err
	}
	dir := path.Dir(rel)
	if err := root.MkdirAll(dir, 0700); err != nil {
		return err
	}
	tmp := path.Join(dir, ".fbackup-tmp-"+rand.Text())
	f, err := root.OpenFile(tmp, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
	if err != nil {
		return err
	}
	defer root.Remove(tmp)
	err = write(f)
	if err == nil {
		err = f.Sync()
	}
	if e := f.Close(); err == nil {
		err = e
	}
	if err != nil {
		return err
	}
	return root.Rename(tmp, rel)
}

// AtomicWrite publishes only complete, validated data. rel is slash separated.
func AtomicWrite(root *os.Root, rel string, write func(io.Writer) error) error {
	if !config.ValidRelPath(rel) {
		return config.ErrPath
	}
	return writeAtomic(root, rel, write)
}

func (l *localNamespace) PutFile(ctx context.Context, rel string, src io.ReadSeeker, d model.Digest, previous *model.RemoteObject) (model.RemoteObject, error) {
	obj := model.RemoteObject{ID: rel, RelPath: rel, Digest: d}
	if previous != nil && (!strings.HasPrefix(rel, "sync/") || previous.RelPath != rel || previous.ID != rel) {
		return obj, exitcode.ErrMismatch
	}
	err := AtomicWrite(l.root, rel, func(w io.Writer) error {
		got, e := Measure(contextReader{ctx, src}, w)
		if e != nil {
			return e
		}
		if got != d {
			return exitcode.ErrIntegrity
		}
		return nil
	})
	// Sync objects have no snapshot manifest. Retain the original checksum so
	// a later pull can also detect damage that occurred while the file was idle.
	if err == nil && strings.HasPrefix(rel, "sync/") {
		err = writeAtomic(l.root, ".fbackup-checksums/"+rel, func(w io.Writer) error {
			_, e := io.WriteString(w, d.SHA256)
			return e
		})
	}
	return obj, err
}

func (l *localNamespace) open(rel string) (*os.File, error) {
	if !config.ValidRelPath(rel) {
		return nil, config.ErrPath
	}
	if err := checkComponents(l.root, rel); err != nil {
		return nil, err
	}
	fi, err := l.root.Lstat(rel)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, exitcode.ErrNotFound
	}
	if err != nil {
		return nil, err
	}
	if !fi.Mode().IsRegular() {
		return nil, config.ErrPath
	}
	return l.root.Open(rel)
}

func (l *localNamespace) StatFile(ctx context.Context, rel string) (model.RemoteObject, error) {
	f, err := l.open(rel)
	if err != nil {
		return model.RemoteObject{}, err
	}
	defer f.Close()
	d, err := Measure(contextReader{ctx, f}, io.Discard)
	if err == nil && strings.HasPrefix(rel, "sync/") {
		record := ".fbackup-checksums/" + rel
		if err = checkComponents(l.root, record); err != nil {
			return model.RemoteObject{}, err
		}
		saved, e := l.root.Open(record)
		if e != nil && !errors.Is(e, fs.ErrNotExist) {
			return model.RemoteObject{}, e
		}
		var sum []byte
		if e == nil {
			sum, e = io.ReadAll(io.LimitReader(saved, 65))
			saved.Close()
			if e != nil {
				return model.RemoteObject{}, e
			}
		}
		if string(sum) != d.SHA256 {
			// A missing/stale record (including an interrupted write) must
			// never be skipped by sync or accepted as a valid pull.
			d.SHA256, d.MD5 = "", ""
		}
	}
	return model.RemoteObject{ID: rel, RelPath: rel, Digest: d}, err
}

func (l *localNamespace) ListFiles(ctx context.Context, prefix string) ([]model.RemoteObject, error) {
	if !config.ValidRelPath(prefix) {
		return nil, config.ErrPath
	}
	if err := checkComponents(l.root, prefix); err != nil {
		return nil, err
	}
	files := []model.RemoteObject{}
	err := fs.WalkDir(l.root.FS(), prefix, func(p string, de fs.DirEntry, err error) error {
		if err != nil {
			if p == prefix && errors.Is(err, fs.ErrNotExist) {
				return nil
			}
			return err
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		if strings.HasPrefix(de.Name(), ".fbackup-tmp-") {
			return nil
		}
		if !config.ValidRelPath(p) || de.Type()&os.ModeSymlink != 0 {
			return config.ErrPath
		}
		if de.IsDir() {
			return nil
		}
		obj, err := l.StatFile(ctx, p)
		if err == nil {
			files = append(files, obj)
		}
		return err
	})
	sort.Slice(files, func(i, j int) bool { return files[i].RelPath < files[j].RelPath })
	return files, err
}

func (l *localNamespace) Download(ctx context.Context, obj model.RemoteObject, dst io.Writer) error {
	if obj.ID != obj.RelPath {
		return exitcode.ErrMismatch
	}
	f, err := l.open(obj.RelPath)
	if err != nil {
		return err
	}
	defer f.Close()
	_, err = io.Copy(dst, contextReader{ctx, f})
	return err
}

func (l *localNamespace) TrashFile(ctx context.Context, obj model.RemoteObject) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if obj.ID != obj.RelPath {
		return exitcode.ErrMismatch
	}
	f, err := l.open(obj.RelPath)
	if err != nil {
		return err
	}
	f.Close()
	dest := path.Join(".trash", rand.Text(), obj.RelPath)
	if err = checkComponents(l.root, dest); err != nil {
		return err
	}
	if err = l.root.MkdirAll(path.Dir(dest), 0700); err != nil {
		return err
	}
	return l.root.Rename(obj.RelPath, dest)
}
