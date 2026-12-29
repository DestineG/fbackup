package target

import (
	"context"
	"crypto/md5"
	"crypto/sha256"
	"encoding/hex"
	"hash"
	"io"
	"net/http"
	"strconv"
	"strings"
	"sync"

	"github.com/DestineG/fbackup/internal/exitcode"
	"github.com/DestineG/fbackup/internal/model"
)

const (
	// Drive uses 308 to report an incomplete upload.
	statusResumeIncomplete = 308
	// Bound even a session that acknowledges just one more byte per request.
	maxSessionRequests = 32
)

type uploadSource struct {
	src    io.ReadSeeker
	digest model.Digest
	offset int64
}

// Each attempt hashes the whole file, including the already confirmed prefix.
// Only the suffix goes over the network. No file-sized buffer is needed.
func (s uploadSource) open(ctx context.Context) (io.ReadCloser, error) {
	if _, err := s.src.Seek(0, io.SeekStart); err != nil {
		return nil, err
	}
	b := &uploadBody{want: s.digest, remaining: s.digest.Size - s.offset, sha: sha256.New(), md: md5.New()}
	b.src = io.TeeReader(contextReader{ctx, s.src}, io.MultiWriter(b.sha, b.md))
	if s.offset > 0 {
		if _, err := io.CopyN(io.Discard, b.src, s.offset); err != nil {
			if err == io.EOF {
				return nil, exitcode.ErrIntegrity
			}
			return nil, err
		}
	}
	if b.remaining == 0 {
		return http.NoBody, b.checkEnd()
	}
	return b, nil
}

type uploadBody struct {
	mu        sync.Mutex
	src       io.Reader
	want      model.Digest
	remaining int64
	sha, md   hash.Hash
	closed    bool
	err       error
}

func (b *uploadBody) checkEnd() error {
	// Content-Length alone would silently truncate a source that grew.
	var extra [1]byte
	if _, err := io.ReadFull(b.src, extra[:]); err != io.EOF {
		if err != nil {
			return err
		}
		return exitcode.ErrIntegrity
	}
	if hex.EncodeToString(b.sha.Sum(nil)) != b.want.SHA256 || hex.EncodeToString(b.md.Sum(nil)) != b.want.MD5 {
		return exitcode.ErrIntegrity
	}
	return nil
}

func (b *uploadBody) Read(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.err != nil {
		return 0, b.err
	}
	if b.closed || b.remaining == 0 {
		return 0, io.EOF
	}
	n, err := b.src.Read(p[:min(int64(len(p)), b.remaining)])
	b.remaining -= int64(n)
	switch {
	case err != nil && err != io.EOF:
		b.err = err
	case b.remaining == 0:
		b.err = b.checkEnd()
	case err == io.EOF:
		b.err = exitcode.ErrIntegrity
	}
	if b.err != nil {
		// Never hand the transport the final bytes of a changed revision.
		return 0, b.err
	}
	return n, nil
}

func (b *uploadBody) Close() error {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.closed = true
	return b.err
}

func confirmedOffset(header http.Header, size int64) (int64, error) {
	values := header.Values("Range")
	if len(values) == 0 {
		return 0, nil
	}
	last, ok := strings.CutPrefix(values[0], "bytes=0-")
	end, err := strconv.ParseUint(last, 10, 63)
	if len(values) != 1 || !ok || err != nil || int64(end) >= size {
		return 0, exitcode.ErrTransient
	}
	return int64(end) + 1, nil
}
