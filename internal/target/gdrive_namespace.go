package target

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"io"
	"path"
	"sort"
	"strconv"
	"strings"
	"sync"

	"github.com/DestineG/fbackup/internal/config"
	"github.com/DestineG/fbackup/internal/exitcode"
	"github.com/DestineG/fbackup/internal/model"
)

// Caches are scoped to one verified operation. Never trust IDs from a manifest.
type driveNamespace struct {
	g       *GoogleDriveTarget
	id      string
	mu      sync.Mutex
	dirs    map[string]string
	objects map[string]string
}

func (*driveNamespace) Close() error { return nil }

func sha256Hex(rel string) string {
	sum := sha256.Sum256([]byte(rel))
	return hex.EncodeToString(sum[:])
}

func setFileProperties(props map[string]string, rel string, d model.Digest) {
	// A Drive property has a 124-byte budget for its UTF-8 key and value together.
	props["fbackup_rel_sha256"] = sha256Hex(rel)
	props["fbackup_sha256"] = d.SHA256
}

func matchesPath(props map[string]string, rel string) bool {
	if hash, ok := props["fbackup_rel_sha256"]; ok {
		return hash == sha256Hex(rel)
	}
	legacy, ok := props["fbackup_rel_path"]
	return !ok || legacy == rel
}

func (n *driveNamespace) validChild(f driveFile) bool {
	owner, ok := f.Props["fbackup_id"]
	return (!ok || owner == n.id) && config.ValidBasename(f.Name)
}

// Directory resolution is serialized so workers share newly created parents.
// Only writes can create subdirectories under the pinned namespace folder.
func (n *driveNamespace) directory(ctx context.Context, rel string, create bool) (string, error) {
	n.mu.Lock()
	defer n.mu.Unlock()
	parent, prefix := n.dirs["."], ""
	if rel == "." {
		return parent, nil
	}
	for part := range strings.SplitSeq(rel, "/") {
		prefix = path.Join(prefix, part)
		if _, file := n.objects[prefix]; file {
			return "", exitcode.ErrMismatch
		}
		if cached, ok := n.dirs[prefix]; ok {
			parent = cached
			continue
		}
		hits, err := n.g.list(ctx, parent, directoryQuery(part, false))
		if err != nil {
			return "", err
		}
		switch len(hits) {
		case 0:
			if !create {
				return "", exitcode.ErrNotFound
			}
			parent, err = n.g.createFolder(ctx, parent, part, properties(n.id), false)
			if err != nil {
				return "", err
			}
		case 1:
			f := hits[0]
			if !f.folder() || !n.validChild(f) || f.Name != part {
				return "", exitcode.ErrMismatch
			}
			parent = f.ID
		default:
			return "", exitcode.ErrConflict
		}
		n.dirs[prefix] = parent
	}
	return parent, nil
}

func (n *driveNamespace) object(f driveFile, rel string) (model.RemoteObject, error) {
	size, err := strconv.ParseInt(f.Size, 10, 64)
	if err != nil || size < 0 || f.folder() || !n.validChild(f) || f.Name != path.Base(rel) {
		return model.RemoteObject{}, exitcode.ErrIntegrity
	}
	if !matchesPath(f.Props, rel) {
		return model.RemoteObject{}, exitcode.ErrMismatch
	}
	obj := model.RemoteObject{ID: f.ID, RelPath: rel, Digest: model.Digest{Size: size, MD5: strings.ToLower(f.MD5), SHA256: f.Props["fbackup_sha256"]}}
	n.mu.Lock()
	n.objects[rel] = obj.ID
	n.mu.Unlock()
	return obj, nil
}

func (n *driveNamespace) known(obj model.RemoteObject) bool {
	n.mu.Lock()
	defer n.mu.Unlock()
	return obj.ID != "" && n.objects[obj.RelPath] == obj.ID
}

func (n *driveNamespace) ListFiles(ctx context.Context, prefix string) ([]model.RemoteObject, error) {
	if !config.ValidRelPath(prefix) {
		return nil, config.ErrPath
	}
	root, err := n.directory(ctx, prefix, false)
	if err == exitcode.ErrNotFound {
		return []model.RemoteObject{}, nil
	}
	if err != nil {
		return nil, err
	}
	type dir struct{ id, rel string }
	queue := []dir{{root, prefix}}
	seen := map[string]bool{}
	files := []model.RemoteObject{}
	for len(queue) > 0 {
		curr := queue[0]
		queue = queue[1:]
		children, err := n.g.list(ctx, curr.id, "")
		if err != nil {
			return nil, err
		}
		names := map[string]bool{}
		for _, f := range children {
			if seen[f.ID] || names[f.Name] || !n.validChild(f) {
				return nil, exitcode.ErrMismatch
			}
			names[f.Name] = true
			seen[f.ID] = true
			rel := curr.rel + "/" + f.Name
			if f.folder() {
				n.mu.Lock()
				n.dirs[rel] = f.ID
				n.mu.Unlock()
				queue = append(queue, dir{f.ID, rel})
				continue
			}
			o, err := n.object(f, rel)
			if err != nil {
				return nil, err
			}
			files = append(files, o)
		}
	}
	sort.Slice(files, func(i, j int) bool { return files[i].RelPath < files[j].RelPath })
	return files, nil
}

func (n *driveNamespace) StatFile(ctx context.Context, rel string) (model.RemoteObject, error) {
	if !config.ValidRelPath(rel) {
		return model.RemoteObject{}, config.ErrPath
	}
	parent, err := n.directory(ctx, path.Dir(rel), false)
	if err != nil {
		return model.RemoteObject{}, err
	}
	hits, err := n.g.list(ctx, parent, "name = "+quote(path.Base(rel)))
	if err != nil {
		return model.RemoteObject{}, err
	}
	if len(hits) == 0 {
		return model.RemoteObject{}, exitcode.ErrNotFound
	}
	if len(hits) != 1 {
		return model.RemoteObject{}, exitcode.ErrConflict
	}
	return n.object(hits[0], rel)
}

// Reserve the name before the network check so a sibling worker cannot create
// a directory here while the upload is in progress. An empty ID is never known.
func (n *driveNamespace) reserveFile(rel string) error {
	n.mu.Lock()
	defer n.mu.Unlock()
	if _, found := n.dirs[rel]; found {
		return exitcode.ErrMismatch
	}
	if _, found := n.objects[rel]; found {
		return exitcode.ErrConflict
	}
	n.objects[rel] = ""
	return nil
}

func (n *driveNamespace) PutFile(ctx context.Context, rel string, src io.ReadSeeker, d model.Digest, previous *model.RemoteObject) (model.RemoteObject, error) {
	if !config.ValidRelPath(rel) {
		return model.RemoteObject{}, config.ErrPath
	}
	var update string
	if previous != nil {
		if !strings.HasPrefix(rel, "sync/") || rel != previous.RelPath || !n.known(*previous) {
			return model.RemoteObject{}, exitcode.ErrMismatch
		}
		update = previous.ID
	}
	parent, err := n.directory(ctx, path.Dir(rel), true)
	if err != nil {
		return model.RemoteObject{}, err
	}
	if previous == nil {
		if err := n.reserveFile(rel); err != nil {
			return model.RemoteObject{}, err
		}
		defer func() {
			n.mu.Lock()
			if n.objects[rel] == "" {
				delete(n.objects, rel)
			}
			n.mu.Unlock()
		}()
		hits, err := n.g.list(ctx, parent, "name = "+quote(path.Base(rel)))
		if err != nil {
			return model.RemoteObject{}, err
		}
		if len(hits) != 0 {
			return model.RemoteObject{}, exitcode.ErrConflict
		}
	}
	props := properties(n.id)
	setFileProperties(props, rel, d)
	id, err := n.g.upload(ctx, parent, path.Base(rel), props, src, d, update)
	if err != nil {
		return model.RemoteObject{}, err
	}
	n.mu.Lock()
	n.objects[rel] = id
	n.mu.Unlock()
	return model.RemoteObject{ID: id, RelPath: rel, Digest: d}, nil
}

// Classify only reads from the response. io.Copy must preserve destination
// errors, including a manifest size limit or a local filesystem failure.
type mediaReader struct {
	ctx context.Context
	src io.Reader
}

func (r mediaReader) Read(p []byte) (int, error) {
	n, err := r.src.Read(p)
	if err != nil && err != io.EOF {
		if ctxErr := r.ctx.Err(); ctxErr != nil {
			return n, ctxErr
		}
		return n, exitcode.ErrTransient
	}
	return n, err
}

func (n *driveNamespace) Download(ctx context.Context, obj model.RemoteObject, dst io.Writer) error {
	if !n.known(obj) {
		return exitcode.ErrMismatch
	}
	resp, err := n.g.media(ctx, obj.ID)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if _, err = io.Copy(dst, mediaReader{ctx, resp.Body}); err != nil {
		return err
	}
	return ctx.Err()
}

func (n *driveNamespace) TrashFile(ctx context.Context, obj model.RemoteObject) error {
	if !n.known(obj) {
		return exitcode.ErrMismatch
	}
	return n.g.trash(ctx, obj.ID)
}
