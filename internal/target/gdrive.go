package target

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/DestineG/fbackup/internal/config"
	"github.com/DestineG/fbackup/internal/exitcode"
	"github.com/DestineG/fbackup/internal/model"
)

const (
	folderMIME   = "application/vnd.google-apps.folder"
	fileFields   = "id,name,mimeType,parents,trashed,size,md5Checksum,createdTime,appProperties"
	uploadFields = "id,name,size,md5Checksum,createdTime,trashed,appProperties"
)

type driveFile struct {
	ID      string            `json:"id"`
	Name    string            `json:"name"`
	MIME    string            `json:"mimeType"`
	Parents []string          `json:"parents"`
	Trashed *bool             `json:"trashed"`
	Size    string            `json:"size"`
	MD5     string            `json:"md5Checksum"`
	Props   map[string]string `json:"appProperties"`
}

func (f driveFile) live() bool   { return f.Trashed != nil && !*f.Trashed }
func (f driveFile) folder() bool { return f.MIME == folderMIME }

func (g *GoogleDriveTarget) files() string { return g.apiBaseURL + "/drive/v3/files" }
func (g *GoogleDriveTarget) Doctor(ctx context.Context) error {
	return g.doJSON(ctx, driveRequest{method: "GET", url: g.apiBaseURL + "/drive/v3/about?fields=kind"}, nil)
}

func (g *GoogleDriveTarget) get(ctx context.Context, id string) (driveFile, error) {
	var f driveFile
	resp, err := g.do(ctx, driveRequest{method: "GET", url: g.files() + "/" + id + "?fields=" + fileFields})
	if err != nil {
		return f, err
	}
	defer resp.Body.Close()
	data, err := io.ReadAll(io.LimitReader(resp.Body, 65537))
	if err != nil || len(data) > 65536 || json.Unmarshal(data, &f) != nil {
		return f, exitcode.ErrMismatch
	}
	return f, nil
}

func (g *GoogleDriveTarget) media(ctx context.Context, id string) (*http.Response, error) {
	return g.do(ctx, driveRequest{method: "GET", url: g.files() + "/" + id + "?alt=media"})
}

func (g *GoogleDriveTarget) VerifyNamespace(ctx context.Context, id string) (Namespace, error) {
	if !config.ValidID(id) {
		return nil, config.ErrID
	}
	b := g.cfg.Bindings[id].GDrive
	if b == nil || !config.ValidDriveID(b.FolderID) || !config.ValidDriveID(b.MetaFileID) || b.MetaFileID == b.FolderID {
		return nil, exitcode.ErrMismatch
	}
	folder, err := g.get(ctx, b.FolderID)
	if err != nil {
		return nil, err
	}
	if folder.ID != b.FolderID || !folder.live() || !folder.folder() || folder.Props["managed_by"] != "fbackup" || folder.Props["fbackup_id"] != id {
		return nil, exitcode.ErrMismatch
	}
	meta, err := g.get(ctx, b.MetaFileID)
	if err != nil {
		return nil, err
	}
	if meta.ID != b.MetaFileID || !meta.live() || meta.folder() || meta.Name != model.MetaName || !slices.Contains(meta.Parents, b.FolderID) {
		return nil, exitcode.ErrMismatch
	}
	if meta.Props["managed_by"] != "fbackup" || meta.Props["fbackup_id"] != id ||
		meta.Props["fbackup_role"] != "namespace_meta" || !matchesPath(meta.Props, model.MetaName) {
		return nil, exitcode.ErrMismatch
	}
	resp, err := g.media(ctx, b.MetaFileID)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if err = checkMeta(resp.Body, id); err != nil {
		return nil, err
	}
	return &driveNamespace{g: g, id: id, dirs: map[string]string{".": b.FolderID}, objects: make(map[string]string)}, nil
}

func quote(s string) string {
	return "'" + strings.NewReplacer("\\", "\\\\", "'", "\\'").Replace(s) + "'"
}

// list follows every page, including empty pages with a continuation token.
func (g *GoogleDriveTarget) list(ctx context.Context, parent, filter string) ([]driveFile, error) {
	query := quote(parent) + " in parents and trashed = false"
	if filter != "" {
		query += " and (" + filter + ")"
	}
	params := url.Values{"q": {query}, "pageSize": {"1000"}, "fields": {"nextPageToken,incompleteSearch,files(" + fileFields + ")"}}
	seen := make(map[string]bool)
	var files []driveFile
	for {
		var page struct {
			Next       string      `json:"nextPageToken"`
			Incomplete bool        `json:"incompleteSearch"`
			Files      []driveFile `json:"files"`
		}
		if err := g.doJSON(ctx, driveRequest{method: "GET", url: g.files() + "?" + params.Encode()}, &page); err != nil {
			return nil, err
		}
		if page.Incomplete || seen[page.Next] {
			return nil, exitcode.ErrTransient
		}
		for _, f := range page.Files {
			if f.Trashed != nil && *f.Trashed {
				continue
			}
			// Drive expands the "root" alias to an opaque ID in parents.
			if !config.ValidDriveID(f.ID) || parent != "root" && len(f.Parents) > 0 && !slices.Contains(f.Parents, parent) {
				return nil, exitcode.ErrMismatch
			}
			files = append(files, f)
		}
		if page.Next == "" {
			return files, nil
		}
		seen[page.Next] = true
		params.Set("pageToken", page.Next)
	}
}

func directoryQuery(name string, namespace bool) string {
	match := "name = " + quote(name)
	if !namespace {
		// Include files so a name collision cannot be mistaken for a missing directory.
		return match
	}
	return "mimeType = " + quote(folderMIME) + " and (appProperties has { key='fbackup_id' and value=" + quote(name) + " } or " + match + ")"
}

func (g *GoogleDriveTarget) createFolder(ctx context.Context, parent, name string, props map[string]string, namespace bool) (string, error) {
	body := map[string]any{"name": name, "mimeType": folderMIME, "parents": []string{parent}, "appProperties": props}
	req := jsonRequest("POST", g.files()+"?fields=id", body)
	// POST may already have committed when a response is lost. Never blindly
	// replay it or adopt a directory whose ownership we cannot establish.
	req.beforeRetry = func() error {
		found, err := g.list(ctx, parent, directoryQuery(name, namespace))
		if err != nil {
			return err
		}
		if len(found) > 0 {
			return exitcode.ErrConflict
		}
		return nil
	}
	var f driveFile
	if err := g.doJSON(ctx, req, &f); err != nil {
		return "", err
	}
	if !config.ValidDriveID(f.ID) {
		return "", errDrive
	}
	return f.ID, nil
}

func (g *GoogleDriveTarget) root(ctx context.Context) (string, error) {
	if id := g.cfg.DriveRootID; id != "" {
		if !config.ValidDriveID(id) {
			return "", config.ErrPath
		}
		root, err := g.get(ctx, id)
		if err != nil {
			return "", err
		}
		if !root.live() || !root.folder() || !config.ValidDriveID(root.ID) || id != "root" && root.ID != id {
			return "", exitcode.ErrMismatch
		}
		return id, nil
	}
	name := g.cfg.DriveRootName
	if name == "" {
		return "root", nil
	}
	if !config.ValidBasename(name) {
		return "", config.ErrPath
	}
	dirs, err := g.list(ctx, "root", directoryQuery(name, false))
	if err != nil {
		return "", err
	}
	switch len(dirs) {
	case 0:
		return g.createFolder(ctx, "root", name, map[string]string{"managed_by": "fbackup"}, false)
	case 1:
		if !dirs[0].folder() || dirs[0].Name != name {
			return "", exitcode.ErrMismatch
		}
		return dirs[0].ID, nil
	default:
		return "", exitcode.ErrConflict
	}
}

// Serialize initializers in this process. Drive has no uniqueness constraint on names.
// Check both the immutable id and the name before and after claiming the folder.
var initMu sync.Mutex

func (g *GoogleDriveTarget) Init(ctx context.Context, id string) (model.Bindings, error) {
	if !config.ValidID(id) {
		return nil, config.ErrID
	}
	if g.cfg.Bindings[id].GDrive != nil {
		return nil, exitcode.ErrConflict
	}
	initMu.Lock()
	defer initMu.Unlock()
	root, err := g.root(ctx)
	if err != nil {
		return nil, err
	}
	filter := directoryQuery(id, true)
	existing, err := g.list(ctx, root, filter)
	if err != nil {
		return nil, err
	}
	if len(existing) > 0 {
		return nil, exitcode.ErrConflict
	}
	folder, err := g.createFolder(ctx, root, id, properties(id), true)
	if err != nil {
		return nil, err
	}
	existing, err = g.list(ctx, root, filter)
	if err != nil {
		return nil, err
	}
	for _, f := range existing {
		if f.ID != folder {
			// Only retire our own empty claim, never someone else's folder.
			if err = g.trash(ctx, folder); err != nil {
				return nil, err
			}
			return nil, exitcode.ErrConflict
		}
	}
	data, props := namespaceMeta(id)
	d, _ := Measure(bytes.NewReader(data), io.Discard)
	setFileProperties(props, model.MetaName, d)
	meta, err := g.upload(ctx, folder, model.MetaName, props, bytes.NewReader(data), d, "")
	if err != nil {
		// A lost response may hide a committed upload. Retire only an empty claim.
		cleanup, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
		defer cancel()
		if children, listErr := g.list(cleanup, folder, ""); listErr == nil && len(children) == 0 {
			_ = g.trash(cleanup, folder)
		}
		return nil, err
	}
	return model.Bindings{id: {GDrive: &model.DriveBinding{FolderID: folder, MetaFileID: meta}}}, nil
}

func (g *GoogleDriveTarget) trash(ctx context.Context, id string) error {
	return g.doJSON(ctx, jsonRequest("PATCH", g.files()+"/"+id, map[string]bool{"trashed": true}), nil)
}

// Upload the file in one stream unless Drive requires a resume. Never infer
// the committed offset from the number of bytes written to the connection.
func (g *GoogleDriveTarget) upload(ctx context.Context, parent, name string, props map[string]string, src io.ReadSeeker, d model.Digest, existing string) (string, error) {
	if d.Size < 0 {
		return "", exitcode.ErrIntegrity
	}
	size := strconv.FormatInt(d.Size, 10)
	method, endpoint := "POST", g.uploadBaseURL+"/upload/drive/v3/files"
	metadata := map[string]any{"name": name, "appProperties": props}
	if existing == "" {
		metadata["parents"] = []string{parent}
	} else {
		method = "PATCH"
		endpoint += "/" + existing
	}
	req := jsonRequest(method, endpoint+"?uploadType=resumable&fields="+uploadFields, metadata)
	req.header.Set("X-Upload-Content-Type", "application/octet-stream")
	req.header.Set("X-Upload-Content-Length", size)
	resp, err := g.do(ctx, req)
	if err != nil {
		return "", err
	}
	resp.Body.Close()
	location, err := resp.Location()
	origin, _ := url.Parse(g.uploadBaseURL)
	if err != nil || origin == nil || location.User != nil || location.Scheme != origin.Scheme || location.Host != origin.Host {
		return "", errDrive
	}
	source := uploadSource{src: src, digest: d}
	probe, retries := false, 0
	for attempt := 0; attempt < maxSessionRequests; attempt++ {
		put := driveRequest{method: http.MethodPut, url: location.String(), header: make(http.Header)}
		if probe {
			put.header.Set("Content-Range", "bytes */"+size)
		} else {
			put.upload = &source
			put.header.Set("Content-Type", "application/octet-stream")
			if attempt > 0 && d.Size > 0 {
				put.header.Set("Content-Range", "bytes "+strconv.FormatInt(source.offset, 10)+"-"+strconv.FormatInt(d.Size-1, 10)+"/"+size)
			}
		}
		resp, err := g.do(ctx, put)
		if err == nil && resp.StatusCode != statusResumeIncomplete {
			var id string
			id, err = g.finishUpload(ctx, resp, d, existing)
			if err == nil {
				return id, nil
			}
		}
		if err != nil {
			if err != exitcode.ErrTransient {
				return "", err
			}
			probe = true
		} else {
			resp.Body.Close()
			next, err := confirmedOffset(resp.Header, d.Size)
			if err != nil {
				return "", err
			}
			progress, wasProbe := next > source.offset, probe
			source.offset = next
			// All bytes may be acknowledged before the resource is available.
			probe = next == d.Size && d.Size > 0
			if progress || wasProbe && !probe {
				continue
			}
			// A data PUT with no progress (including a rewind) needs backoff.
		}
		if retries >= maxRetries {
			return "", exitcode.ErrTransient
		}
		if err := g.wait(ctx, retries); err != nil {
			return "", err
		}
		retries++
	}
	return "", exitcode.ErrTransient
}

func (g *GoogleDriveTarget) finishUpload(ctx context.Context, resp *http.Response, d model.Digest, existing string) (string, error) {
	data, err := io.ReadAll(io.LimitReader(resp.Body, 65537))
	resp.Body.Close()
	if err != nil {
		if ctx.Err() != nil {
			return "", ctx.Err()
		}
		return "", exitcode.ErrTransient
	}
	var f driveFile
	if resp.StatusCode != http.StatusOK && resp.StatusCode != http.StatusCreated ||
		len(data) > 65536 || json.Unmarshal(data, &f) != nil || !config.ValidDriveID(f.ID) ||
		existing != "" && existing != f.ID || f.Trashed != nil && *f.Trashed {
		return "", exitcode.ErrIntegrity
	}
	if f.Size != strconv.FormatInt(d.Size, 10) || !strings.EqualFold(f.MD5, d.MD5) {
		if existing == "" && g.trash(ctx, f.ID) != nil {
			return "", exitcode.New(exitcode.ExitIntegrity, "upload integrity check failed and cleanup failed")
		}
		return "", exitcode.ErrIntegrity
	}
	return f.ID, nil
}
