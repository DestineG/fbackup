package target

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/DestineG/fbackup/internal/config"
	"github.com/DestineG/fbackup/internal/exitcode"
	"github.com/DestineG/fbackup/internal/model"
)

const (
	drivePath  = "/drive/v3/files"
	uploadPath = "/upload/drive/v3/files"
	poison     = "unprintable-credential"
)

type fixture struct {
	*GoogleDriveTarget
	tokens atomic.Int32
	sleeps atomic.Int32
}

func mockDrive(t *testing.T, h http.HandlerFunc, token http.HandlerFunc) *fixture {
	t.Helper()
	f := &fixture{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/token" {
			f.tokens.Add(1)
			if r.Method != "POST" || r.FormValue("grant_type") != "refresh_token" || r.FormValue("refresh_token") != "private-refresh" || r.FormValue("client_secret") != "private-client" || r.FormValue("client_id") != "public" {
				t.Error("invalid token request")
			}
			if token != nil {
				token(w, r)
			} else {
				fmt.Fprintf(w, `{"access_token":"%s","expires_in":3600}`, poison)
			}
			return
		}
		if r.Header.Get("Authorization") != "Bearer "+poison {
			t.Error("missing bearer header")
		}
		if r.Method == "DELETE" {
			t.Error("unexpected hard deletion")
		}
		if r.Method == "POST" || r.Method == "PATCH" {
			data, err := io.ReadAll(r.Body)
			var metadata driveFile
			if err != nil || json.Unmarshal(data, &metadata) != nil {
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			for k, v := range metadata.Props {
				if len(k)+len(v) > 124 {
					w.WriteHeader(http.StatusBadRequest)
					return
				}
			}
			r.Body = io.NopCloser(bytes.NewReader(data))
		}
		h(w, r)
	}))
	t.Cleanup(srv.Close)
	c := config.Config{
		Credentials: config.Credentials{ClientID: "public", ClientSecret: "private-client", RefreshToken: "private-refresh"},
		Bindings:    model.Bindings{"aa": {GDrive: &model.DriveBinding{FolderID: "folder", MetaFileID: "meta"}}},
		DriveRootID: "base",
	}
	f.GoogleDriveTarget = NewGoogleDriveTarget(c, DriveOptions{APIBaseURL: srv.URL, UploadBaseURL: srv.URL, TokenURL: srv.URL + "/token", HTTPClient: srv.Client(), SleepFn: func(time.Duration) { f.sleeps.Add(1) }})
	return f
}

func unexpected(t *testing.T) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		t.Errorf("unexpected %s %s", r.Method, r.URL.Path)
		w.WriteHeader(400)
	}
}

// NewTestDrive exposes the same checked HTTP fixture to external tests which
// exercise service.Push, Sync and List without an import cycle.
func NewTestDrive(t *testing.T, h http.HandlerFunc) *GoogleDriveTarget {
	t.Helper()
	return mockDrive(t, func(w http.ResponseWriter, r *http.Request) {
		if !namespaceResponse(w, r, "good") {
			h(w, r)
		}
	}, nil).GoogleDriveTarget
}

func TestDrivePropertyLimit(t *testing.T) {
	f := mockDrive(t, func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(200) }, nil)
	for _, size := range []int{124, 125} {
		value := strings.Repeat("中", 40) + strings.Repeat("a", size-124)
		req := jsonRequest("POST", f.files(), map[string]any{"appProperties": map[string]string{"name": value}})
		err := f.doJSON(t.Context(), req, nil)
		if size == 124 && err != nil || size == 125 && err != errDrive {
			t.Errorf("unexpected mock result for %d bytes: %v", size, err)
		}
	}
}

func TestDriveAuth(t *testing.T) {
	f := mockDrive(t, unexpected(t), func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(400)
		fmt.Fprintf(w, `{"error":"invalid_grant","error_description":"%s private-refresh private-client"}`, poison)
	})
	err := f.Doctor(t.Context())
	requireCode(t, err, 2)
	if !strings.Contains(err.Error(), "invalid_grant") || f.tokens.Load() != 1 {
		t.Fatal("invalid_grant not identified")
	}
	for _, secret := range []string{poison, "private-refresh", "private-client", "Authorization"} {
		if strings.Contains(err.Error(), secret) {
			t.Fatal("credential leaked")
		}
	}
	_, err = f.VerifyNamespace(t.Context(), "xx")
	requireCode(t, err, 3)
	f.cfg.Bindings["bb"] = model.ProviderBinding{Local: &model.LocalBinding{}}
	_, err = f.VerifyNamespace(t.Context(), "bb")
	requireCode(t, err, 3)
	if f.tokens.Load() != 1 {
		t.Error("no requests allowed for absent binding")
	}
}

func TestDriveTokenCache(t *testing.T) {
	f := mockDrive(t, func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(200) }, nil)
	var wg sync.WaitGroup
	for range 16 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if err := f.Doctor(t.Context()); err != nil {
				t.Error(err)
			}
		}()
	}
	wg.Wait()
	if f.tokens.Load() != 1 {
		t.Fatal("concurrent refresh")
	}
	f.tokenMu.Lock()
	f.expires = time.Now().Add(50 * time.Second)
	f.tokenMu.Unlock()
	requireCode(t, f.Doctor(t.Context()), 0)
	if f.tokens.Load() != 2 {
		t.Error("not refreshed early")
	}
	if !f.ContainsSecret("a "+poison) || f.ContainsSecret("ok") {
		t.Error("output protection")
	}
}

func TestDriveRetry(t *testing.T) {
	cases := []struct {
		status                                int
		reason                                string
		failures, code, calls, tokens, sleeps int
	}{
		{429, "", 1, 0, 2, 1, 1}, {500, "", 1, 0, 2, 1, 1}, {502, "", 1, 0, 2, 1, 1},
		{503, "", 6, 5, 5, 1, 4}, {504, "", 4, 0, 5, 1, 4},
		{403, "rateLimitExceeded", 1, 0, 2, 1, 1}, {403, "backendError", 1, 0, 2, 1, 1},
		{403, "userRateLimitExceeded", 2, 0, 3, 1, 2}, {403, "storageQuotaExceeded", 1, 1, 1, 1, 0},
		{403, "invalid", 1, 1, 1, 1, 0}, {404, "", 1, 3, 1, 1, 0},
		{401, "", 1, 0, 2, 2, 0}, {401, "", 3, 2, 2, 2, 0},
	}
	for _, test := range cases {
		t.Run(strconv.Itoa(test.status)+test.reason, func(t *testing.T) {
			var count atomic.Int32
			f := mockDrive(t, func(w http.ResponseWriter, r *http.Request) {
				if int(count.Add(1)) <= test.failures {
					w.WriteHeader(test.status)
					fmt.Fprintf(w, `{"error":{"message":"%s","errors":[{"reason":%q}]}}`, poison, test.reason)
				}
			}, nil)
			var delays []time.Duration
			f.sleepFn = func(d time.Duration) { delays = append(delays, d) }
			err := f.Doctor(t.Context())
			requireCode(t, err, test.code)
			if err != nil && strings.Contains(err.Error(), poison) {
				t.Fatal("error leaked response")
			}
			if int(count.Load()) != test.calls || int(f.tokens.Load()) != test.tokens || len(delays) != test.sleeps {
				t.Fatal("retry counts", count.Load(), f.tokens.Load(), delays)
			}
			for i, d := range delays {
				base := 250 * time.Millisecond << i
				if d < base || d >= base+base/4 {
					t.Errorf("backoff %d outside jitter bounds: %v", i, d)
				}
			}
		})
	}
}

func namespaceResponse(w http.ResponseWriter, r *http.Request, variant string) bool {
	if r.Method != "GET" {
		return false
	}
	switch r.URL.Path {
	case drivePath + "/folder":
		props := properties("aa")
		mime := folderMIME
		if variant == "wrong id" {
			props["fbackup_id"] = "bb"
		}
		if variant == "unmanaged" {
			delete(props, "managed_by")
		}
		if variant == "not folder" {
			mime = "text/plain"
		}
		if variant == "missing" {
			w.WriteHeader(404)
			return true
		}
		b := map[string]any{"id": "folder", "trashed": variant == "trashed folder", "mimeType": mime, "appProperties": props}
		if variant == "unknown trash" {
			delete(b, "trashed")
		}
		json.NewEncoder(w).Encode(b)
	case drivePath + "/meta":
		if r.URL.Query().Get("alt") == "media" {
			switch variant {
			case "bad json":
				fmt.Fprint(w, "{")
			case "bad version":
				fmt.Fprint(w, `{"schema_version":2,"backup_id":"aa"}`)
			case "swapped":
				fmt.Fprint(w, `{"schema_version":1,"backup_id":"bb"}`)
			default:
				fmt.Fprint(w, `{"schema_version":1,"backup_id":"aa"}`)
			}
			return true
		}
		parent, name, mime := "folder", model.MetaName, "application/json"
		if variant == "wrong parent" {
			parent = "other"
		}
		if variant == "wrong name" {
			name = "else"
		}
		if variant == "meta folder" {
			mime = folderMIME
		}
		props := properties("aa")
		props["fbackup_role"] = "namespace_meta"
		switch variant {
		case "meta unmanaged":
			delete(props, "managed_by")
		case "meta missing id":
			delete(props, "fbackup_id")
		case "meta missing role":
			delete(props, "fbackup_role")
		case "meta wrong role":
			props["fbackup_role"] = "other"
		case "meta wrong id":
			props["fbackup_id"] = "bb"
		}
		json.NewEncoder(w).Encode(map[string]any{"id": "meta", "name": name, "parents": []string{parent}, "mimeType": mime, "trashed": variant == "trashed meta", "appProperties": props})
	default:
		return false
	}
	return true
}

func TestDriveVerifyNamespace(t *testing.T) {
	for _, v := range []string{"good", "wrong id", "unmanaged", "not folder", "missing", "trashed folder", "unknown trash", "trashed meta", "wrong parent", "wrong name", "meta folder", "bad json", "bad version", "swapped",
		"meta unmanaged", "meta missing id", "meta missing role", "meta wrong role", "meta wrong id"} {
		t.Run(v, func(t *testing.T) {
			var calls atomic.Int32
			f := mockDrive(t, func(w http.ResponseWriter, r *http.Request) {
				calls.Add(1)
				if !namespaceResponse(w, r, v) {
					unexpected(t)(w, r)
				}
			}, nil)
			ns, err := f.VerifyNamespace(t.Context(), "aa")
			if v == "good" {
				requireCode(t, err, 0)
				if calls.Load() != 3 {
					t.Fatal("expected pinned folder, metadata and media GET")
				}
				ns.Close()
			} else {
				requireCode(t, err, 3)
				if ns != nil {
					t.Fatal("invalid namespace returned")
				}
			}
		})
	}
}

func checkTrash(t *testing.T, r *http.Request) {
	t.Helper()
	var body map[string]bool
	if r.Method != "PATCH" || json.NewDecoder(r.Body).Decode(&body) != nil || !body["trashed"] || len(body) != 1 {
		t.Error("invalid trash request")
	}
}

func TestDriveUploadAndTrash(t *testing.T) {
	for _, mode := range []string{"ok", "md5", "size", "resume", "retry", "empty", "redirect"} {
		t.Run(mode, func(t *testing.T) {
			content := "file-data"
			if mode == "empty" {
				content = ""
			}
			d := digest(t, content)
			var trashed, puts atomic.Int32
			f := mockDrive(t, func(w http.ResponseWriter, r *http.Request) {
				if namespaceResponse(w, r, "good") {
					return
				}
				switch r.URL.Path {
				case drivePath:
					fmt.Fprint(w, `{"files":[]}`)
				case uploadPath:
					q := r.URL.Query()
					if r.Method != "POST" || q.Get("uploadType") != "resumable" || q.Get("fields") != uploadFields || r.Header.Get("X-Upload-Content-Length") != strconv.Itoa(len(content)) {
						t.Error("bad session request")
					}
					var v driveFile
					if json.NewDecoder(r.Body).Decode(&v) != nil || len(v.Parents) != 1 || v.Parents[0] != "folder" || v.Name != "blob" || v.Props["fbackup_id"] != "aa" || v.Props["fbackup_sha256"] != d.SHA256 || v.Props["fbackup_rel_sha256"] != sha256Hex("blob") || v.Props["fbackup_rel_path"] != "" {
						t.Error("bad upload metadata")
					}
					if mode == "redirect" {
						w.Header().Set("Location", "https://untrusted.invalid/session")
					} else {
						w.Header().Set("Location", "/session")
					}
				case "/session":
					count := puts.Add(1)
					body, _ := io.ReadAll(r.Body)
					if mode == "retry" && count == 2 {
						if r.Header.Get("Content-Range") != "bytes */9" || r.ContentLength != 0 || len(body) != 0 {
							t.Error("missing upload status probe")
						}
						w.WriteHeader(308)
						return
					}
					want := content
					if mode == "resume" && count == 2 {
						want = content[3:]
						if r.Header.Get("Content-Range") != "bytes 3-8/9" {
							t.Error("bad range")
						}
					}
					if r.Method != "PUT" || string(body) != want {
						t.Error("incorrect bytes")
					}
					if mode == "resume" && count == 1 {
						w.Header().Set("Range", "bytes=0-2")
						w.WriteHeader(308)
						return
					}
					if mode == "retry" && count == 1 {
						w.WriteHeader(503)
						return
					}
					md, size := d.MD5, d.Size
					if mode == "md5" {
						md = "wrong"
					}
					if mode == "size" {
						size++
					}
					fmt.Fprintf(w, `{"id":"item","size":"%d","md5Checksum":%q}`, size, md)
				case drivePath + "/item":
					checkTrash(t, r)
					trashed.Add(1)
				default:
					unexpected(t)(w, r)
				}
			}, nil)
			ns, err := f.VerifyNamespace(t.Context(), "aa")
			if err != nil {
				t.Fatal(err)
			}
			defer ns.Close()
			obj, err := ns.PutFile(t.Context(), "blob", strings.NewReader(content), d, nil)
			switch mode {
			case "redirect":
				requireCode(t, err, 1)
				if puts.Load() != 0 {
					t.Error("external session followed")
				}
				return
			case "md5", "size":
				requireCode(t, err, 4)
			default:
				requireCode(t, err, 0)
				if obj.ID != "item" || obj.Digest != d || trashed.Load() != 0 {
					t.Error("bad upload result")
				}
				if err = ns.TrashFile(t.Context(), obj); err != nil {
					t.Fatal(err)
				}
			}
			if trashed.Load() != 1 {
				t.Error("missing soft delete")
			}
		})
	}
}

func TestDriveUploadRecovery(t *testing.T) {
	const partial = 256 << 10
	content := strings.Repeat("chunk-0123456789x", 128<<10)
	d := digest(t, content)
	for _, tc := range []struct {
		name                        string
		status, accepted, completed int
		probeFails                  bool
	}{
		{"503 partial", 503, partial, 0, false},
		{"503 no Range", 503, 0, 0, false},
		{"503 complete", 503, len(content), 200, false},
		{"503 created", 503, len(content), 201, false},
		{"429 partial", 429, partial, 0, false},
		{"other 5xx", 507, partial, 0, false},
		{"broken connection", 0, partial, 0, false},
		{"truncated completion", 200, len(content), 200, false},
		{"retry probe", 503, partial, 0, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var calls atomic.Int32
			probes := 1
			if tc.probeFails {
				probes++
			}
			f := mockDrive(t, func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path == uploadPath && r.Method == "POST" {
					w.Header().Set("Location", "/session")
					return
				}
				if r.URL.Path != "/session" || r.Method != "PUT" {
					unexpected(t)(w, r)
					return
				}
				i := int(calls.Add(1))
				cr := r.Header.Get("Content-Range")
				switch {
				case i == 1:
					// Stop reading mid-stream, or accept everything and lose the reply.
					buf := make([]byte, tc.accepted)
					if _, err := io.ReadFull(r.Body, buf); err != nil || string(buf) != content[:tc.accepted] || r.ContentLength != d.Size {
						t.Error("wrong initial bytes", err)
					}
					if tc.status == 0 {
						panic(http.ErrAbortHandler)
					}
					if tc.status == 200 {
						w.Header().Set("Content-Length", "100")
						fmt.Fprint(w, "{")
						return
					}
					w.WriteHeader(tc.status)
					return
				case i <= 1+probes:
					if cr != fmt.Sprintf("bytes */%d", d.Size) || r.ContentLength != 0 || r.Header.Get("Content-Length") != "0" {
						t.Errorf("expected empty status probe, got %q, length %d", cr, r.ContentLength)
					}
					if tc.probeFails && i == 2 {
						w.WriteHeader(503)
						return
					}
					if tc.completed == 0 {
						if tc.accepted > 0 {
							w.Header().Set("Range", fmt.Sprintf("bytes=0-%d", tc.accepted-1))
						}
						w.WriteHeader(308)
						return
					}
					w.WriteHeader(tc.completed)
				default:
					want := fmt.Sprintf("bytes %d-%d/%d", tc.accepted, d.Size-1, d.Size)
					if cr != want || r.ContentLength != d.Size-int64(tc.accepted) {
						t.Errorf("resume range %q, want %q", cr, want)
					}
				}
				// Verify the actual stream reconstructed from the accepted prefix and suffix.
				got, err := Measure(io.MultiReader(strings.NewReader(content[:tc.accepted]), r.Body), io.Discard)
				if err != nil || got != d {
					t.Error("corrupt resumed file", got, err)
				}
				fmt.Fprintf(w, `{"id":"item","size":"%d","md5Checksum":%q}`, got.Size, got.MD5)
			}, nil)
			id, err := f.upload(t.Context(), "folder", "blob", properties("aa"), strings.NewReader(content), d, "")
			requireCode(t, err, 0)
			want := probes + 1
			if tc.completed == 0 {
				want++
			}
			if id != "item" || int(calls.Load()) != want || int(f.sleeps.Load()) != probes {
				t.Fatal("unexpected recovery sequence", id, calls.Load(), f.sleeps.Load())
			}
		})
	}
}

func TestDriveUploadAcknowledgements(t *testing.T) {
	const content = "123456789"
	d := digest(t, content)
	for _, tc := range []struct {
		name         string
		ranges       []string
		offsets      []int
		sleeps, code int
	}{
		{"no Range", []string{""}, []int{0, 0}, 1, 0},
		{"stalled", []string{"bytes=0-3", "bytes=0-3"}, []int{0, 4, 4}, 1, 0},
		{"rewind", []string{"bytes=0-3", "bytes=0-1"}, []int{0, 4, 2}, 1, 0},
		{"reset", []string{"bytes=0-3", ""}, []int{0, 4, 0}, 1, 0},
		{"all acknowledged", []string{"bytes=0-8"}, []int{0, 9}, 0, 0},
		{"never advances", []string{"", "", "", "", ""}, []int{0, 0, 0, 0, 0}, 4, 5},
		{"past end", []string{"bytes=0-9"}, []int{0}, 0, 5},
		{"negative end", []string{"bytes=0--1"}, []int{0}, 0, 5},
		{"wrong start", []string{"bytes=1-2"}, []int{0}, 0, 5},
		{"overflow", []string{"bytes=0-9223372036854775808"}, []int{0}, 0, 5},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var calls atomic.Int32
			f := mockDrive(t, func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path == uploadPath {
					w.Header().Set("Location", "/session")
					return
				}
				i := int(calls.Add(1)) - 1
				if i >= len(tc.offsets) || r.Method != "PUT" {
					unexpected(t)(w, r)
					return
				}
				body, err := io.ReadAll(r.Body)
				if err != nil || string(body) != content[tc.offsets[i]:] {
					t.Error("wrong resumed bytes", i, string(body), err)
				}
				if tc.offsets[i] == len(content) && r.Header.Get("Content-Range") != "bytes */9" {
					t.Error("expected completion probe")
				}
				if i < len(tc.ranges) {
					if tc.ranges[i] != "" {
						w.Header().Set("Range", tc.ranges[i])
					}
					w.WriteHeader(308)
					return
				}
				fmt.Fprintf(w, `{"id":"item","size":"9","md5Checksum":%q}`, d.MD5)
			}, nil)
			_, err := f.upload(t.Context(), "folder", "blob", properties("aa"), strings.NewReader(content), d, "")
			requireCode(t, err, tc.code)
			if int(calls.Load()) != len(tc.offsets) || int(f.sleeps.Load()) != tc.sleeps {
				t.Fatal("incorrect retry counts", calls.Load(), f.sleeps.Load())
			}
		})
	}
}

func TestDriveUploadRequestLimits(t *testing.T) {
	content := strings.Repeat("a", 1024)
	d := digest(t, content)
	for _, tc := range []struct {
		name             string
		requests, sleeps int
	}{
		{"unavailable probes", 5, 4},
		{"one byte at a time", maxSessionRequests, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var puts atomic.Int32
			f := mockDrive(t, func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path == uploadPath {
					w.Header().Set("Location", "/session")
					return
				}
				i := int(puts.Add(1))
				if i > tc.requests || r.Method != "PUT" {
					unexpected(t)(w, r)
					return
				}
				io.Copy(io.Discard, r.Body)
				if tc.name == "unavailable probes" {
					if i > 1 && (r.ContentLength != 0 || r.Header.Get("Content-Range") != "bytes */1024") {
						t.Error("replayed data without a confirmed offset")
					}
					w.WriteHeader(503)
					return
				}
				w.Header().Set("Range", fmt.Sprintf("bytes=0-%d", i-1))
				w.WriteHeader(308)
			}, nil)
			_, err := f.upload(t.Context(), "folder", "blob", properties("aa"), strings.NewReader(content), d, "")
			requireCode(t, err, 5)
			if int(puts.Load()) != tc.requests || int(f.sleeps.Load()) != tc.sleeps {
				t.Fatal("wrong session limits", puts.Load(), f.sleeps.Load())
			}
		})
	}
}

func TestDriveChangedPrefixOnResume(t *testing.T) {
	const content = "original-data"
	src := strings.NewReader(content)
	d := digest(t, content)
	var probes, commits atomic.Int32
	f := mockDrive(t, func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case uploadPath + "/healthy":
			w.Header().Set("Location", "/session")
		case "/session":
			n, err := io.Copy(io.Discard, r.Body)
			switch r.Header.Get("Content-Range") {
			case "":
				w.WriteHeader(503)
			case "bytes */13":
				probes.Add(1)
				w.Header().Set("Range", "bytes=0-7")
				w.WriteHeader(308)
			case "bytes 8-12/13":
				if err == nil && n == 5 {
					commits.Add(1)
				}
				w.WriteHeader(400)
			default:
				unexpected(t)(w, r)
			}
		default:
			unexpected(t)(w, r)
		}
	}, nil)
	// Only the already acknowledged prefix changes. The remaining suffix is identical.
	f.sleepFn = func(time.Duration) { src.Reset("modified-data") }
	_, err := f.upload(t.Context(), "folder", "file", properties("aa"), src, d, "healthy")
	requireCode(t, err, 4)
	if probes.Load() != 1 || commits.Load() != 0 {
		t.Fatal("changed source committed on resume")
	}
}

func TestDriveUpdateIntegrity(t *testing.T) {
	const content = "new revision"
	d := digest(t, content)
	for _, mode := range []string{"wrong MD5", "wrong size", "wrong MD5 after probe"} {
		t.Run(mode, func(t *testing.T) {
			var trashed, puts atomic.Int32
			f := mockDrive(t, func(w http.ResponseWriter, r *http.Request) {
				switch r.URL.Path {
				case uploadPath + "/healthy":
					if r.Method != "PATCH" {
						t.Error("expected a revision")
					}
					w.Header().Set("Location", "/revision")
				case "/revision":
					i := puts.Add(1)
					body, err := io.ReadAll(r.Body)
					if err != nil || i == 1 && string(body) != content {
						t.Error("invalid revision body", err)
					}
					if mode == "wrong MD5 after probe" && i == 1 {
						w.WriteHeader(503)
						return
					}
					md, size := "wrong", d.Size
					if mode == "wrong size" {
						md, size = d.MD5, d.Size+1
					}
					fmt.Fprintf(w, `{"id":"healthy","size":"%d","md5Checksum":%q}`, size, md)
				case drivePath + "/healthy":
					trashed.Add(1)
				default:
					unexpected(t)(w, r)
				}
			}, nil)
			_, err := f.upload(t.Context(), "folder", "file", properties("aa"), strings.NewReader(content), d, "healthy")
			requireCode(t, err, 4)
			if trashed.Load() != 0 || puts.Load() == 0 {
				t.Fatal("failed update must leave the original file in place")
			}
		})
	}
}

// Change a byte after streaming has started, with the same total length.
type changingSource struct {
	*strings.Reader
	reads int
}

func (s *changingSource) Read(p []byte) (int, error) {
	n, err := s.Reader.Read(p)
	s.reads++
	if n > 0 && s.reads == 2 {
		p[0] ^= 1
	}
	return n, err
}

func TestDriveRejectChangedSourceBeforeCommit(t *testing.T) {
	content := strings.Repeat("12345678", 128<<10)
	for _, mode := range []string{"changed", "shortened", "appended", "empty grew", "SHA256", "MD5"} {
		t.Run(mode, func(t *testing.T) {
			d := digest(t, content)
			var src io.ReadSeeker = strings.NewReader(content)
			switch mode {
			case "changed":
				src = &changingSource{Reader: strings.NewReader(content)}
			case "shortened":
				src = strings.NewReader(content[:len(content)-1])
			case "appended":
				src = strings.NewReader(content + "x")
			case "empty grew":
				d = digest(t, "")
			case "SHA256":
				d.SHA256 = strings.Repeat("0", 64)
			case "MD5":
				d.MD5 = strings.Repeat("0", 32)
			}
			var commits atomic.Int32
			f := mockDrive(t, func(w http.ResponseWriter, r *http.Request) {
				switch r.URL.Path {
				case uploadPath + "/healthy":
					w.Header().Set("Location", "/revision")
				case "/revision":
					n, err := io.Copy(io.Discard, r.Body)
					if err == nil && n == d.Size {
						commits.Add(1)
					}
					w.WriteHeader(400)
				default:
					unexpected(t)(w, r)
				}
			}, nil)
			_, err := f.upload(t.Context(), "folder", "file", properties("aa"), src, d, "healthy")
			requireCode(t, err, 4)
			if commits.Load() != 0 || f.sleeps.Load() != 0 {
				t.Fatal("committed or retried a changed source")
			}
		})
	}
}

func TestDriveRecursiveListingAndUpdate(t *testing.T) {
	d := digest(t, "new")
	var listCalls, updates atomic.Int32
	f := mockDrive(t, func(w http.ResponseWriter, r *http.Request) {
		if namespaceResponse(w, r, "good") {
			return
		}
		switch r.URL.Path {
		case drivePath:
			listCalls.Add(1)
			params := r.URL.Query()
			if params.Get("pageSize") != "1000" || r.Method != "GET" {
				t.Error("bad list")
			}
			q := params.Get("q")
			if !strings.Contains(q, "trashed = false") {
				t.Error("missing trash filter")
			}
			switch {
			case strings.Contains(q, "'folder' in parents"):
				fmt.Fprintf(w, `{"files":[{"id":"s","name":"sync","mimeType":%q}]}`, folderMIME)
			case strings.Contains(q, "'s' in parents"):
				fmt.Fprintf(w, `{"files":[{"id":"p","name":"assets","mimeType":%q}]}`, folderMIME)
			case strings.Contains(q, "'p' in parents") && params.Get("pageToken") == "":
				fmt.Fprintf(w, `{"files":[{"id":"sub","name":"sub","mimeType":%q}],"nextPageToken":"page2"}`, folderMIME)
			case strings.Contains(q, "'p' in parents") && params.Get("pageToken") == "page2":
				fmt.Fprint(w, `{"files":[{"id":"a","name":"a","size":"1","md5Checksum":"old"},{"id":"x","name":"deleted","trashed":true}]}`)
			case strings.Contains(q, "'sub' in parents"):
				fmt.Fprint(w, `{"files":[{"id":"b","name":"b","size":"2","appProperties":{"fbackup_id":"aa","fbackup_rel_path":"sync/assets/sub/b"}}]}`)
			default:
				t.Error("unexpected folder")
			}
		case drivePath + "/a":
			if r.URL.Query().Get("alt") != "media" {
				t.Error("not a download")
			}
			fmt.Fprint(w, "a")
		case uploadPath + "/a":
			if r.Method != "PATCH" {
				t.Error("expected new revision")
			}
			updates.Add(1)
			w.Header().Set("Location", "/revision")
		case "/revision":
			fmt.Fprintf(w, `{"id":"a","size":"3","md5Checksum":%q}`, d.MD5)
		default:
			unexpected(t)(w, r)
		}
	}, nil)
	ctx := t.Context()
	ns, err := f.VerifyNamespace(ctx, "aa")
	if err != nil {
		t.Fatal(err)
	}
	defer ns.Close()
	list, err := ns.ListFiles(ctx, "sync/assets")
	if err != nil || len(list) != 2 || list[0].RelPath != "sync/assets/a" || list[1].RelPath != "sync/assets/sub/b" {
		t.Fatal(list, err)
	}
	var b bytes.Buffer
	if err = ns.Download(ctx, list[0], &b); err != nil || b.String() != "a" {
		t.Fatal("download", err)
	}
	_, err = ns.PutFile(ctx, list[0].RelPath, strings.NewReader("new"), d, &list[0])
	if err != nil || updates.Load() != 1 || listCalls.Load() != 5 {
		t.Fatal("per-file listing or update failure", err)
	}
	fake := list[0]
	fake.ID = "meta"
	requireCode(t, ns.TrashFile(ctx, fake), 3)
	requireCode(t, ns.Download(ctx, fake, io.Discard), 3)
	_, err = ns.PutFile(ctx, model.MetaName, strings.NewReader("new"), d, nil)
	requireCode(t, err, 1)
}

func TestDriveInit(t *testing.T) {
	for _, mode := range []string{"fresh", "existing", "race", "by name", "root file", "root trashed", "meta failure", "cleanup failure", "not empty"} {
		t.Run(mode, func(t *testing.T) {
			var roots, creates, lists, cleanup atomic.Int32
			f := mockDrive(t, func(w http.ResponseWriter, r *http.Request) {
				switch {
				case r.URL.Path == drivePath+"/base" && r.Method == "GET":
					roots.Add(1)
					mime := folderMIME
					if mode == "root file" {
						mime = "text/plain"
					}
					fmt.Fprintf(w, `{"id":"base","mimeType":%q,"trashed":%t}`, mime, mode == "root trashed")
				case r.URL.Path == drivePath && r.Method == "GET":
					q := r.URL.Query().Get("q")
					if strings.Contains(q, "'new-folder' in parents") {
						if mode == "not empty" {
							fmt.Fprint(w, `{"files":[{"id":"child"}]}`)
						} else {
							fmt.Fprint(w, `{"files":[]}`)
						}
						return
					}
					if strings.Contains(q, "'root' in parents") && mode == "by name" {
						fmt.Fprintf(w, `{"files":[{"name":"Backups","id":"base","mimeType":%q}]}`, folderMIME)
						return
					}
					if !strings.Contains(q, "'base' in parents") || !strings.Contains(q, "fbackup_id") || !strings.Contains(q, "'bb'") {
						t.Error("missing conflict check")
					}
					n := lists.Add(1)
					switch {
					case mode == "existing" || mode == "race" && n > 1:
						fmt.Fprint(w, `{"files":[{"id":"other"}]}`)
					case n > 1:
						fmt.Fprint(w, `{"files":[{"id":"new-folder"}]}`)
					default:
						fmt.Fprint(w, `{"files":[]}`)
					}
				case r.URL.Path == drivePath && r.Method == "POST":
					creates.Add(1)
					var folder driveFile
					if json.NewDecoder(r.Body).Decode(&folder) != nil || !folder.folder() || folder.Name != "bb" || folder.Props["managed_by"] != "fbackup" || folder.Props["fbackup_id"] != "bb" {
						t.Error("invalid folder")
					}
					fmt.Fprint(w, `{"id":"new-folder"}`)
				case r.URL.Path == uploadPath:
					var meta driveFile
					if json.NewDecoder(r.Body).Decode(&meta) != nil || meta.Name != model.MetaName || meta.Props["fbackup_role"] != "namespace_meta" ||
						meta.Props["managed_by"] != "fbackup" || meta.Props["fbackup_id"] != "bb" || meta.Props["fbackup_rel_sha256"] != sha256Hex(model.MetaName) || meta.Props["fbackup_rel_path"] != "" {
						t.Error("invalid meta properties")
					}
					w.Header().Set("Location", "/meta-upload")
				case r.URL.Path == "/meta-upload":
					data, _ := io.ReadAll(r.Body)
					if mode == "meta failure" || mode == "cleanup failure" || mode == "not empty" {
						w.WriteHeader(400)
						return
					}
					var meta model.NamespaceMeta
					if json.Unmarshal(data, &meta) != nil || meta.BackupID != "bb" || meta.SchemaVersion != 1 || meta.CreatedAt.IsZero() {
						t.Error("invalid namespace file")
					}
					d := digest(t, string(data))
					fmt.Fprintf(w, `{"id":"new-meta","size":"%d","md5Checksum":%q}`, d.Size, d.MD5)
				case r.URL.Path == drivePath+"/new-folder":
					checkTrash(t, r)
					cleanup.Add(1)
					if mode == "cleanup failure" {
						w.WriteHeader(404)
					}
				default:
					unexpected(t)(w, r)
				}
			}, nil)
			if mode == "by name" {
				f.cfg.DriveRootID = ""
				f.cfg.DriveRootName = "Backups"
			}
			b, err := f.Init(t.Context(), "bb")
			if mode != "by name" && roots.Load() != 1 {
				t.Fatal("explicit root not verified")
			}
			switch mode {
			case "root file", "root trashed":
				requireCode(t, err, 3)
				if creates.Load() != 0 || lists.Load() != 0 {
					t.Fatal("used invalid root")
				}
			case "meta failure", "cleanup failure", "not empty":
				requireCode(t, err, 1)
				if b != nil || mode == "not empty" && cleanup.Load() != 0 || mode != "not empty" && cleanup.Load() != 1 {
					t.Fatal("incorrect cleanup after metadata failure", cleanup.Load())
				}
			case "existing":
				requireCode(t, err, 3)
				if creates.Load() != 0 {
					t.Fatal("duplicate created")
				}
			case "race":
				requireCode(t, err, 3)
				if cleanup.Load() != 1 {
					t.Fatal("claim not retired")
				}
			default:
				if err != nil || b["bb"].GDrive.FolderID != "new-folder" || b["bb"].GDrive.MetaFileID != "new-meta" || creates.Load() != 1 {
					t.Fatal("bad binding", err)
				}
			}
		})
	}
}

func TestDriveCancellation(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	f := mockDrive(t, unexpected(t), nil)
	if f.Doctor(ctx) != context.Canceled || f.tokens.Load() != 0 {
		t.Error("canceled operation made a request")
	}
	if exitcode.Code(f.wait(ctx, 0)) != 1 {
		t.Error("canceled backoff")
	}
}

func TestDriveAmbiguousFolderPost(t *testing.T) {
	var posts atomic.Int32
	f := mockDrive(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == drivePath+"/base" && r.Method == "GET" {
			fmt.Fprintf(w, `{"id":"base","mimeType":%q,"trashed":false}`, folderMIME)
			return
		}
		if r.URL.Path != drivePath {
			unexpected(t)(w, r)
			return
		}
		if r.Method == "POST" {
			posts.Add(1)
			w.WriteHeader(503)
			return
		}
		if posts.Load() == 0 {
			fmt.Fprint(w, `{"files":[]}`)
			return
		}
		fmt.Fprint(w, `{"files":[{"id":"claimed"}]}`)
	}, nil)
	_, err := f.Init(t.Context(), "bb")
	requireCode(t, err, 3)
	if posts.Load() != 1 || f.sleeps.Load() != 1 {
		t.Fatal("replayed committed POST")
	}
}

func TestDriveConcurrentFolderCreationAndStat(t *testing.T) {
	var creates, uploads atomic.Int32
	d := digest(t, "one")
	f := mockDrive(t, func(w http.ResponseWriter, r *http.Request) {
		if namespaceResponse(w, r, "good") {
			return
		}
		switch {
		case r.Method == "GET" && r.URL.Path == drivePath:
			if uploads.Load() == 4 && strings.Contains(r.URL.Query().Get("q"), "name = 'a'") {
				fmt.Fprintf(w, `{"files":[{"id":"file-a","name":"a","size":"3","md5Checksum":%q,"appProperties":{"fbackup_sha256":%q}}]}`, d.MD5, d.SHA256)
				return
			}
			fmt.Fprint(w, `{"files":[]}`)
		case r.Method == "POST" && r.URL.Path == drivePath:
			id := creates.Add(1)
			fmt.Fprintf(w, `{"id":"dir-%d"}`, id)
		case r.Method == "POST" && r.URL.Path == uploadPath:
			var file driveFile
			if json.NewDecoder(r.Body).Decode(&file) != nil || len(file.Parents) != 1 || file.Parents[0] != "dir-2" {
				t.Error("wrong parent folder")
			}
			w.Header().Set("Location", "/put/"+file.Name)
		case r.Method == "PUT" && strings.HasPrefix(r.URL.Path, "/put/"):
			uploads.Add(1)
			fmt.Fprintf(w, `{"id":"file-%s","size":"3","md5Checksum":%q}`, strings.TrimPrefix(r.URL.Path, "/put/"), d.MD5)
		default:
			unexpected(t)(w, r)
		}
	}, nil)
	ns, err := f.VerifyNamespace(t.Context(), "aa")
	if err != nil {
		t.Fatal(err)
	}
	defer ns.Close()
	var wg sync.WaitGroup
	for _, name := range []string{"a", "b", "c", "d"} {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, err := ns.PutFile(t.Context(), "sync/assets/"+name, strings.NewReader("one"), d, nil)
			if err != nil {
				t.Error(err)
			}
		}()
	}
	wg.Wait()
	if creates.Load() != 2 || uploads.Load() != 4 {
		t.Fatal("duplicate directory or lost upload")
	}
	obj, err := ns.StatFile(t.Context(), "sync/assets/a")
	if err != nil || obj.Digest != d || obj.ID != "file-a" {
		t.Fatal(obj, err)
	}
	_, err = ns.StatFile(t.Context(), "sync/assets/missing")
	requireCode(t, err, 3)
}

func TestDriveRejectIncompleteOrAmbiguousListings(t *testing.T) {
	for _, tc := range []struct {
		body string
		code int
	}{
		{`{"incompleteSearch":true}`, 5},
		{`{"nextPageToken":"loop"}`, 5},
		{`{"files":[{"id":"dir1","name":"sync"},{"id":"dir2","name":"sync"}]}`, 3},
		{`{"files":[{"id":"dir","name":"sync","mimeType":"application/vnd.google-apps.folder","appProperties":{"fbackup_id":"bb"}}]}`, 3},
		{`{"files":[{"id":"dir","name":"sync","parents":["other"]}]}`, 3},
	} {
		f := mockDrive(t, func(w http.ResponseWriter, r *http.Request) {
			if namespaceResponse(w, r, "good") {
				return
			}
			fmt.Fprint(w, tc.body)
		}, nil)
		ns, err := f.VerifyNamespace(t.Context(), "aa")
		if err != nil {
			t.Fatal(err)
		}
		_, err = ns.ListFiles(t.Context(), "sync")
		requireCode(t, err, tc.code)
		ns.Close()
	}
}

func TestDrivePathProperties(t *testing.T) {
	const rel = "sync/assets/文件"
	want := digest(t, rel).SHA256
	for _, tc := range []struct {
		props map[string]string
		code  int
	}{
		{map[string]string{"fbackup_rel_path": rel}, 0},
		{map[string]string{"fbackup_rel_path": "other"}, 3},
		{map[string]string{"fbackup_rel_sha256": want}, 0},
		{map[string]string{"fbackup_rel_sha256": want, "fbackup_rel_path": "other"}, 0},
		{map[string]string{"fbackup_rel_sha256": "wrong", "fbackup_rel_path": rel}, 3},
		{map[string]string{"fbackup_rel_sha256": "", "fbackup_rel_path": rel}, 3},
	} {
		ns := driveNamespace{id: "aa", objects: make(map[string]string)}
		_, err := ns.object(driveFile{ID: "item", Name: "文件", Size: "1", Props: tc.props}, rel)
		requireCode(t, err, tc.code)
	}
}

func TestDriveFileDirectoryConflicts(t *testing.T) {
	for _, tc := range []struct {
		name           string
		folder, cached bool
	}{
		{"file blocks directory", false, false},
		{"directory blocks file", true, false},
		{"listed file blocks directory", false, true},
		{"listed directory blocks file", true, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var lookups atomic.Int32
			f := mockDrive(t, func(w http.ResponseWriter, r *http.Request) {
				if namespaceResponse(w, r, "good") {
					return
				}
				if r.Method != "GET" || r.URL.Path != drivePath {
					unexpected(t)(w, r)
					return
				}
				q := r.URL.Query().Get("q")
				if strings.Contains(q, "mimeType") || !strings.Contains(q, "trashed = false") {
					t.Error("unsafe name lookup", q)
				}
				switch {
				case strings.Contains(q, "'folder' in parents"):
					fmt.Fprintf(w, `{"files":[{"id":"s","name":"sync","mimeType":%q}]}`, folderMIME)
				case strings.Contains(q, "'s' in parents"):
					fmt.Fprintf(w, `{"files":[{"id":"p","name":"assets","mimeType":%q}]}`, folderMIME)
				case strings.Contains(q, "'p' in parents"):
					lookups.Add(1)
					if !tc.cached && !strings.Contains(q, "name = 'foo'") {
						t.Error("missing name filter")
					}
					mime := "text/plain"
					if tc.folder {
						mime = folderMIME
					}
					fmt.Fprintf(w, `{"files":[{"id":"foo","name":"foo","mimeType":%q,"size":"3"}]}`, mime)
				case strings.Contains(q, "'foo' in parents") && tc.folder:
					fmt.Fprint(w, `{"files":[{"id":"child","name":"bar.txt","size":"3"}]}`)
				default:
					t.Error("unexpected listing", q)
				}
			}, nil)
			ns, err := f.VerifyNamespace(t.Context(), "aa")
			requireCode(t, err, 0)
			defer ns.Close()
			if tc.cached {
				files, err := ns.ListFiles(t.Context(), "sync/assets")
				requireCode(t, err, 0)
				if len(files) != 1 {
					t.Fatal("missing existing entry")
				}
			}
			rel := "sync/assets/foo"
			if !tc.folder {
				rel += "/bar.txt"
			}
			_, err = ns.PutFile(t.Context(), rel, strings.NewReader("new"), digest(t, "new"), nil)
			if err != exitcode.ErrConflict && err != exitcode.ErrMismatch || lookups.Load() != 1 {
				t.Fatal("failed to reject name collision", err, lookups.Load())
			}
		})
	}
}

func TestDrivePendingFileConflict(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	started, release := make(chan struct{}), make(chan struct{})
	var checks atomic.Int32
	f := mockDrive(t, func(w http.ResponseWriter, r *http.Request) {
		if r.Method != "GET" || r.URL.Path != drivePath || !strings.Contains(r.URL.Query().Get("q"), "name = 'foo'") {
			unexpected(t)(w, r)
			return
		}
		if checks.Add(1) == 1 {
			close(started)
			select {
			case <-release:
			case <-r.Context().Done():
				return
			}
		}
		w.WriteHeader(400)
	}, nil)
	ns := driveNamespace{g: f.GoogleDriveTarget, id: "aa", dirs: map[string]string{".": "folder"}, objects: make(map[string]string)}
	d := digest(t, "new")
	put := func(rel string) error {
		_, err := ns.PutFile(ctx, rel, strings.NewReader("new"), d, nil)
		return err
	}
	done := make(chan error, 1)
	go func() { done <- put("foo") }()
	select {
	case <-started:
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	if err := put("foo/bar.txt"); err != exitcode.ErrMismatch {
		t.Error("pending file did not block directory creation", err)
	}
	close(release)
	if err := <-done; err != errDrive {
		t.Fatal("unexpected lookup result", err)
	}
	if err := put("foo"); err != errDrive || checks.Load() != 2 {
		t.Fatal("failed lookup retained the reservation", err)
	}
}

type writeFunc func([]byte) (int, error)

func (w writeFunc) Write(p []byte) (int, error) { return w(p) }

func TestDriveDownloadErrors(t *testing.T) {
	f := mockDrive(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != drivePath+"/item" || r.URL.Query().Get("alt") != "media" {
			unexpected(t)(w, r)
			return
		}
		w.Header().Set("Content-Length", "100")
		fmt.Fprint(w, "truncated")
	}, nil)
	obj := model.RemoteObject{ID: "item", RelPath: "blob"}
	ns := driveNamespace{g: f.GoogleDriveTarget, objects: map[string]string{"blob": "item"}}
	for _, want := range []error{io.ErrClosedPipe, exitcode.ErrIntegrity} {
		dst := writeFunc(func([]byte) (int, error) { return 0, want })
		if err := ns.Download(t.Context(), obj, dst); err != want {
			t.Fatalf("lost destination error: %v, want %v", err, want)
		}
	}
	requireCode(t, ns.Download(t.Context(), obj, io.Discard), 5)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	dst := writeFunc(func(p []byte) (int, error) { cancel(); return len(p), nil })
	if err := ns.Download(ctx, obj, dst); err != context.Canceled {
		t.Fatal("lost cancellation", err)
	}
}
