package service

import (
	"context"
	"crypto/md5"
	"crypto/sha256"
	"encoding/hex"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"sync"

	"github.com/DestineG/fbackup/internal/config"
	"github.com/DestineG/fbackup/internal/exitcode"
	"github.com/DestineG/fbackup/internal/model"
	"github.com/DestineG/fbackup/internal/target"
)

func syncFiles(ctx context.Context, ns target.Namespace, prefix string) (model.SyncList, error) {
	base := "sync/" + prefix
	files, err := ns.ListFiles(ctx, base)
	if err != nil {
		return model.SyncList{}, err
	}
	listing := model.SyncList{Files: files, Count: len(files)}
	for _, obj := range files {
		rel, ok := strings.CutPrefix(obj.RelPath, base+"/")
		if !ok || !config.ValidRelPath(rel) {
			return model.SyncList{}, exitcode.ErrMismatch
		}
		listing.Bytes += obj.Size
	}
	return listing, nil
}

func (s Service) ListSync(ctx context.Context, id, prefix string) (model.SyncList, error) {
	if !config.ValidRelPath(prefix) {
		return model.SyncList{}, config.ErrPath
	}
	ns, err := s.open(ctx, id)
	if err != nil {
		return model.SyncList{}, err
	}
	defer ns.Close()
	return syncFiles(ctx, ns, prefix)
}

func syncOne(ctx context.Context, root *os.Root, ns target.Namespace, name, rel string, remote map[string]model.RemoteObject) (model.SyncSummary, error) {
	var result model.SyncSummary
	f, err := root.Open(name)
	if err != nil {
		return result, err
	}
	defer f.Close()
	d, err := hashSource(f)
	if err != nil {
		return result, err
	}
	var previous *model.RemoteObject
	if old, ok := remote[rel]; ok {
		if old.Size == d.Size && old.MD5 == d.MD5 && old.SHA256 == d.SHA256 {
			result.Skipped = 1
			return result, nil
		}
		previous = &old
	}
	obj, err := ns.PutFile(ctx, rel, f, d, previous)
	if err != nil {
		return result, err
	}
	if obj.RelPath != rel || obj.Digest != d {
		return result, exitcode.ErrIntegrity
	}
	result.Uploaded = 1
	result.Bytes = d.Size
	return result, nil
}

func (s Service) Sync(ctx context.Context, id, prefix, dir string, concurrency int) (model.SyncSummary, error) {
	var result model.SyncSummary
	if !config.ValidRelPath(prefix) {
		return result, config.ErrPath
	}
	if concurrency < 1 {
		return result, exitcode.New(exitcode.ExitGeneral, "concurrency must be positive")
	}
	ns, err := s.open(ctx, id)
	if err != nil {
		return result, err
	}
	defer ns.Close()
	listing, err := syncFiles(ctx, ns, prefix)
	if err != nil {
		return result, err
	}
	remote := make(map[string]model.RemoteObject, len(listing.Files))
	for _, obj := range listing.Files {
		remote[obj.RelPath] = obj
	}
	root, err := os.OpenRoot(dir)
	if err != nil {
		return result, exitcode.New(exitcode.ExitGeneral, "cannot open source directory")
	}
	defer root.Close()
	var paths []string
	err = fs.WalkDir(root.FS(), ".", func(p string, de fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if err = ctx.Err(); err != nil {
			return err
		}
		if p == "." {
			return nil
		}
		if !config.ValidRelPath(p) || !de.IsDir() && !de.Type().IsRegular() {
			return config.ErrPath
		}
		if !de.IsDir() {
			paths = append(paths, p)
		}
		return nil
	})
	if err != nil {
		return result, err
	}

	// Only worker-local file descriptors and hashers are mutable. The remote index
	// is read-only, even when many workers upload into the same directory.
	ctx, cancel := context.WithCancelCause(ctx)
	defer cancel(nil)
	jobs := make(chan string)
	var mu sync.Mutex
	var wg sync.WaitGroup
	for range min(concurrency, len(paths)) {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for name := range jobs {
				if ctx.Err() != nil {
					return
				}
				delta, err := syncOne(ctx, root, ns, name, "sync/"+prefix+"/"+name, remote)
				if err != nil {
					cancel(err)
					return
				}
				mu.Lock()
				result.Uploaded += delta.Uploaded
				result.Skipped += delta.Skipped
				result.Bytes += delta.Bytes
				mu.Unlock()
			}
		}()
	}
dispatch:
	for _, name := range paths {
		select {
		case jobs <- name:
		case <-ctx.Done():
			break dispatch
		}
	}
	close(jobs)
	wg.Wait()
	return result, context.Cause(ctx)
}

type PullOptions struct {
	Slot, RunID, Out   string
	SyncPrefix, OutDir string
}

type byteCount int64

func (n *byteCount) Write(p []byte) (int, error) {
	*n += byteCount(len(p))
	return len(p), nil
}

func downloadVerified(ctx context.Context, ns target.Namespace, obj model.RemoteObject, dst io.Writer) error {
	sha, md := sha256.New(), md5.New()
	var size byteCount
	if err := ns.Download(ctx, obj, io.MultiWriter(dst, sha, md, &size)); err != nil {
		return err
	}
	if int64(size) != obj.Size || hex.EncodeToString(sha.Sum(nil)) != obj.SHA256 ||
		obj.MD5 != "" && hex.EncodeToString(md.Sum(nil)) != obj.MD5 {
		return exitcode.ErrIntegrity
	}
	return nil
}

func restore(ctx context.Context, ns target.Namespace, obj model.RemoteObject, root *os.Root, name string) error {
	if !validHex(obj.SHA256, 64) {
		return exitcode.ErrIntegrity
	}
	return target.AtomicWrite(root, name, func(w io.Writer) error {
		return downloadVerified(ctx, ns, obj, w)
	})
}

func (s Service) Pull(ctx context.Context, id string, p PullOptions) (model.PullSummary, error) {
	var result model.PullSummary
	if p.SyncPrefix != "" {
		if !config.ValidRelPath(p.SyncPrefix) || p.OutDir == "" || p.Out != "" || p.Slot != "" || p.RunID != "" {
			return result, config.ErrPath
		}
	} else {
		if err := validateRun(p.Slot, p.RunID); err != nil {
			return result, err
		}
		if p.OutDir != "" || !config.ValidOutputFile(p.Out) {
			return result, config.ErrPath
		}
	}
	ns, err := s.open(ctx, id)
	if err != nil {
		return result, err
	}
	defer ns.Close()
	dir := p.OutDir
	var files []model.RemoteObject
	if p.SyncPrefix != "" {
		listing, err := syncFiles(ctx, ns, p.SyncPrefix)
		if err != nil {
			return result, err
		}
		files = listing.Files
	} else {
		_, obj, err := resolve(ctx, ns, id, p.Slot, p.RunID)
		if err != nil {
			return result, err
		}
		files = []model.RemoteObject{obj}
		dir = filepath.Dir(p.Out)
	}
	if err = os.MkdirAll(dir, 0700); err != nil {
		return result, err
	}
	root, err := os.OpenRoot(dir)
	if err != nil {
		return result, err
	}
	defer root.Close()
	for _, obj := range files {
		name := filepath.Base(p.Out)
		if p.SyncPrefix != "" {
			name = strings.TrimPrefix(obj.RelPath, "sync/"+p.SyncPrefix+"/")
		}
		if err = restore(ctx, ns, obj, root, name); err != nil {
			return result, err
		}
		result.Restored++
		result.Bytes += obj.Size
	}
	return result, nil
}
