// Package target exposes data operations only on a verified namespace.
package target

import (
	"context"
	"crypto/md5"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"io"
	"time"

	"github.com/DestineG/fbackup/internal/exitcode"
	"github.com/DestineG/fbackup/internal/model"
)

type BackupTarget interface {
	Init(context.Context, string) (model.Bindings, error)
	VerifyNamespace(context.Context, string) (Namespace, error)
	Doctor(context.Context) error
}

type Namespace interface {
	// A non-nil previous object updates an existing sync file.
	PutFile(ctx context.Context, rel string, src io.ReadSeeker, digest model.Digest, previous *model.RemoteObject) (model.RemoteObject, error)
	ListFiles(ctx context.Context, prefix string) ([]model.RemoteObject, error)
	StatFile(ctx context.Context, rel string) (model.RemoteObject, error)
	Download(ctx context.Context, file model.RemoteObject, dst io.Writer) error
	TrashFile(ctx context.Context, file model.RemoteObject) error
	Close() error
}

func properties(id string) map[string]string {
	return map[string]string{"managed_by": "fbackup", "fbackup_id": id}
}

func namespaceMeta(id string) ([]byte, map[string]string) {
	props := properties(id)
	props["fbackup_role"] = "namespace_meta"
	b, _ := json.Marshal(model.NamespaceMeta{SchemaVersion: model.SchemaVersion, BackupID: id, CreatedAt: time.Now().UTC(), AppProperties: props})
	return b, props
}

func checkMeta(r io.Reader, id string) error {
	var m model.NamespaceMeta
	data, err := io.ReadAll(io.LimitReader(r, 65537))
	if err != nil || len(data) > 65536 || json.Unmarshal(data, &m) != nil || m.SchemaVersion != model.SchemaVersion || m.BackupID != id {
		return exitcode.ErrMismatch
	}
	return nil
}

// Measure hashes the stream in one pass, optionally copying it to dst.
func Measure(r io.Reader, dst io.Writer) (model.Digest, error) {
	sha, md := sha256.New(), md5.New()
	n, err := io.Copy(io.MultiWriter(dst, sha, md), r)
	return model.Digest{Size: n, SHA256: hex.EncodeToString(sha.Sum(nil)), MD5: hex.EncodeToString(md.Sum(nil))}, err
}

type contextReader struct {
	ctx context.Context
	io.Reader
}

func (r contextReader) Read(p []byte) (int, error) {
	if err := r.ctx.Err(); err != nil {
		return 0, err
	}
	return r.Reader.Read(p)
}
