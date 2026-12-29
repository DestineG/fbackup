package config

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestValidation(t *testing.T) {
	for _, s := range []string{"ab", "a-", "0_id", strings.Repeat("1", 63)} {
		if !ValidID(s) {
			t.Errorf("id rejected %q", s)
		}
	}
	for _, s := range []string{"", "a", "-b", "A0", "/a", "id\n", "a/b", "x..", strings.Repeat("b", 64)} {
		if ValidID(s) {
			t.Errorf("id accepted %q", s)
		}
	}
	for _, s := range []string{"a", "0/full-backup", "s/d_1", strings.Repeat("x", 63)} {
		if !ValidSlot(s) {
			t.Errorf("slot rejected %q", s)
		}
	}
	for _, s := range []string{"", "X", "-s", "/a", "a/", "a//b", "a/../b", "a\\b", "a.b", "a/b\n", strings.Repeat("x", 64)} {
		if ValidSlot(s) {
			t.Errorf("slot accepted %q", s)
		}
	}
	for _, s := range []string{"a", "sub/中文.txt", "a/.hidden", "abc/d e/f.tgz", "quote's"} {
		if !ValidRelPath(s) {
			t.Errorf("path rejected %q", s)
		}
	}
	for _, s := range []string{"", ".", "./x", "/a", "a/", "a//b", "a/../b", "x..y", "a\\b", "C:/abc", "a\x00", "x\n", "a\u0085", "x\x7f", ".fbackup-meta.json", "dir/.FBACKUP-META.json", "d/.trash/a", "b/hi. ", "dir/.fbackup-tmp-a"} {
		if ValidRelPath(s) {
			t.Errorf("path accepted %q", s)
		}
	}
	if ValidRunID("../x") || !ValidRunID("20250301T010212Z-eabcd091") {
		t.Fatal("run id validation")
	}
	if ValidTokenURL("http://example.org") || ValidTokenURL("https://example.org") || !ValidTokenURL(GoogleTokenURL) {
		t.Fatal("token endpoint validation")
	}
}

func TestLoad(t *testing.T) {
	for _, s := range []string{"BINDINGS_FILE", "BINDINGS_JSON", "GDRIVE_CREDENTIALS_FILE", "GDRIVE_CREDENTIALS_JSON"} {
		t.Setenv("FBACKUP_"+s, "")
	}
	t.Setenv("FBACKUP_PROVIDER", "other")
	if _, err := Load(); err == nil {
		t.Fatal("unknown provider")
	}
	t.Setenv("FBACKUP_PROVIDER", GDrive)
	t.Setenv("FBACKUP_GDRIVE_ROOT_FOLDER_ID", "rootid")
	t.Setenv("FBACKUP_GDRIVE_ROOT_FOLDER_NAME", "rootname")
	dir := t.TempDir()
	b := `{"ab":{"gdrive":{"folder_id":"fid","meta_file_id":"mid"},"local":{"root_dir":"foo"}}}`
	c := `{"client_id":"id","client_secret":"secret","refresh_token":"refresh"}`
	for _, pair := range [][2]string{{"BINDINGS", b}, {"GDRIVE_CREDENTIALS", c}} {
		name := filepath.Join(dir, pair[0])
		if err := os.WriteFile(name, []byte(pair[1]), 0600); err != nil {
			t.Fatal(err)
		}
		t.Setenv("FBACKUP_"+pair[0]+"_FILE", name)
	}
	for i := 0; i < 2; i++ {
		cfg, err := Load()
		if err != nil || cfg.Bindings["ab"].GDrive.FolderID != "fid" || cfg.Bindings["ab"].Local.RootDir != "foo" ||
			cfg.Credentials.ClientID != "id" || cfg.Credentials.RefreshToken != "refresh" || cfg.DriveRootName != "rootname" || cfg.DriveRootID != "rootid" {
			t.Fatal("invalid config", err)
		}
		t.Setenv("FBACKUP_BINDINGS_JSON", b)
		if i == 0 {
			if _, err := Load(); err == nil {
				t.Fatal("conflicting config")
			}
			t.Setenv("FBACKUP_BINDINGS_FILE", "")
			t.Setenv("FBACKUP_GDRIVE_CREDENTIALS_FILE", "")
			t.Setenv("FBACKUP_GDRIVE_CREDENTIALS_JSON", c)
		}
	}
	for _, bad := range []string{`{"x":{}}`, `{`} {
		t.Setenv("FBACKUP_BINDINGS_JSON", bad)
		if _, err := Load(); err == nil {
			t.Error("bad config accepted")
		}
	}
	t.Setenv("FBACKUP_BINDINGS_JSON", "")
	t.Setenv("FBACKUP_GDRIVE_CREDENTIALS_FILE", filepath.Join(dir, "missing"))
	t.Setenv("FBACKUP_GDRIVE_CREDENTIALS_JSON", "")
	if _, err := Load(); err == nil {
		t.Fatal("missing file")
	}
}
