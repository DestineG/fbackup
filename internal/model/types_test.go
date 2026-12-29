package model

import (
	"encoding/json"
	"strings"
	"testing"
)

func TestBindingWireFormat(t *testing.T) {
	b := Bindings{"aa": {Local: &LocalBinding{RootDir: "/backups/aa"}}, "bb": {GDrive: &DriveBinding{FolderID: "folder", MetaFileID: "file"}}}
	data, err := json.Marshal(b)
	if err != nil || string(data) != `{"aa":{"local":{"root_dir":"/backups/aa"}},"bb":{"gdrive":{"folder_id":"folder","meta_file_id":"file"}}}` {
		t.Fatal("binding is not ready for direct use in configuration")
	}
}

func TestObjectIDIsNotPersisted(t *testing.T) {
	m := RunManifest{Payload: RemoteObject{ID: "opaque-id", RelPath: "p", Digest: Digest{Size: 12}}}
	data, err := json.Marshal(m)
	if err != nil || strings.Contains(string(data), "opaque-id") || !strings.Contains(string(data), `"rel_path":"p","size":12`) {
		t.Fatal("unexpected manifest format")
	}
	var f RemoteObject
	if json.Unmarshal([]byte(`{"id":"untrusted","rel_path":"p"}`), &f) != nil || f.ID != "" {
		t.Fatal("object ID must not come from manifest data")
	}
}
