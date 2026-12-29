package model

import "time"

const (
	MetaName      = ".fbackup-meta.json"
	SchemaVersion = 1
)

type NamespaceMeta struct {
	SchemaVersion int               `json:"schema_version"`
	BackupID      string            `json:"backup_id"`
	CreatedAt     time.Time         `json:"created_at"`
	AppProperties map[string]string `json:"appProperties"`
}

type DriveBinding struct {
	FolderID   string `json:"folder_id"`
	MetaFileID string `json:"meta_file_id"`
}

type LocalBinding struct {
	RootDir string `json:"root_dir"`
}

type ProviderBinding struct {
	GDrive *DriveBinding `json:"gdrive,omitempty"`
	Local  *LocalBinding `json:"local,omitempty"`
}

type Bindings map[string]ProviderBinding

type Digest struct {
	Size   int64  `json:"size"`
	SHA256 string `json:"sha256"`
	MD5    string `json:"md5"`
}

type RemoteObject struct {
	ID      string `json:"-"`
	RelPath string `json:"rel_path"`
	Digest
}

type RunManifest struct {
	SchemaVersion int               `json:"schema_version"`
	BackupID      string            `json:"backup_id"`
	Slot          string            `json:"slot"`
	RunID         string            `json:"run_id"`
	CreatedAt     time.Time         `json:"created_at"`
	Payload       RemoteObject      `json:"payload"`
	Meta          map[string]string `json:"meta,omitempty"`
}

type PrunePlan struct {
	DryRun bool     `json:"dry_run"`
	Keep   []string `json:"keep"`
	Delete []string `json:"delete"`
}

type SyncSummary struct {
	Uploaded int   `json:"uploaded"`
	Skipped  int   `json:"skipped"`
	Bytes    int64 `json:"uploaded_bytes"`
}

type SyncList struct {
	Files []RemoteObject `json:"files"`
	Count int            `json:"count"`
	Bytes int64          `json:"bytes"`
}

type PullSummary struct {
	Restored int   `json:"restored"`
	Bytes    int64 `json:"bytes"`
}
