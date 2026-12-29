package config

import (
	"encoding/json"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/DestineG/fbackup/internal/exitcode"
	"github.com/DestineG/fbackup/internal/model"
)

const (
	Local          = "local"
	GDrive         = "gdrive"
	GoogleTokenURL = "https://oauth2.googleapis.com/token"
)

var (
	idPattern    = regexp.MustCompile("^[a-z0-9][a-z0-9_-]{1,62}$")
	slotPattern  = regexp.MustCompile("^[a-z0-9][a-z0-9/_-]{0,62}$")
	runPattern   = regexp.MustCompile("^[0-9]{8}T[0-9]{6}Z-[0-9a-f]{8}$")
	drivePattern = regexp.MustCompile("^[a-zA-Z0-9_-]+$")
	ErrID        = exitcode.New(exitcode.ExitGeneral, "invalid backup id")
	ErrSlot      = exitcode.New(exitcode.ExitGeneral, "invalid slot")
	ErrPath      = exitcode.New(exitcode.ExitGeneral, "unsafe relative path")
)

func ValidID(id string) bool { return idPattern.MatchString(id) }
func ValidSlot(slot string) bool {
	return slotPattern.MatchString(slot) && !strings.HasSuffix(slot, "/") && !strings.Contains(slot, "//")
}
func ValidRunID(id string) bool   { return runPattern.MatchString(id) }
func ValidDriveID(id string) bool { return drivePattern.MatchString(id) }

// Validate before joining paths. Cleaning first would silently accept traversal.
func ValidRelPath(p string) bool {
	if p == "" || !utf8.ValidString(p) || strings.ContainsAny(p, "\\:") || strings.Contains(p, "..") ||
		strings.IndexFunc(p, unicode.IsControl) >= 0 || !filepath.IsLocal(filepath.FromSlash(p)) {
		return false
	}
	for part := range strings.SplitSeq(p, "/") {
		if part == "" || strings.TrimRight(part, " .") != part || strings.EqualFold(part, model.MetaName) ||
			strings.EqualFold(part, ".trash") || strings.EqualFold(part, ".fbackup-checksums") ||
			strings.HasPrefix(strings.ToLower(part), ".fbackup-tmp-") {
			return false
		}
	}
	return true
}

func ValidBasename(name string) bool { return !strings.Contains(name, "/") && ValidRelPath(name) }

// Split preserves an empty filename after a trailing separator, unlike Base.
func ValidOutputFile(name string) bool {
	_, file := filepath.Split(name)
	return ValidBasename(file)
}

// Sensitive identifies reserved keys and header names in user-supplied metadata.
func Sensitive(s string) bool {
	s = strings.NewReplacer("-", "", "_", "", " ", "").Replace(strings.ToLower(s))
	for _, key := range []string{"clientsecret", "refreshtoken", "accesstoken", "authorization"} {
		if strings.Contains(s, key) {
			return true
		}
	}
	return false
}

// OAuth credentials must only go to the provider or to a loopback test endpoint.
func ValidTokenURL(s string) bool {
	if s == GoogleTokenURL {
		return true
	}
	u, err := url.Parse(s)
	return err == nil && u.Scheme == "http" && u.User == nil && (u.Hostname() == "127.0.0.1" || u.Hostname() == "::1" || u.Hostname() == "localhost")
}

type Credentials struct {
	ClientID     string `json:"client_id"`
	ClientSecret string `json:"client_secret"`
	RefreshToken string `json:"refresh_token"`
	TokenURI     string `json:"token_uri"`
}

type Config struct {
	Provider      string
	Bindings      model.Bindings
	LocalRoot     string
	DriveRootID   string
	DriveRootName string
	Credentials   Credentials `json:"-"`
}

func readJSON(name string, dst any) error {
	inline, file := os.Getenv(name+"_JSON"), os.Getenv(name+"_FILE")
	if inline != "" && file != "" {
		return exitcode.New(exitcode.ExitGeneral, "choose either inline or file configuration")
	}
	if inline == "" && file == "" {
		return nil
	}
	data := []byte(inline)
	if file != "" {
		var err error
		if data, err = os.ReadFile(file); err != nil {
			return exitcode.New(exitcode.ExitGeneral, "cannot read configuration file")
		}
	}
	if json.Unmarshal(data, dst) != nil {
		return exitcode.New(exitcode.ExitGeneral, "invalid configuration JSON")
	}
	return nil
}

func Load() (Config, error) { return LoadFor("") }

// LoadFor checks the selected provider's binding before touching credentials.
// Initialization and the unscoped doctor pass an empty id.
func LoadFor(requiredID string) (Config, error) {
	c := Config{
		Provider:      os.Getenv("FBACKUP_PROVIDER"),
		LocalRoot:     os.Getenv("FBACKUP_LOCAL_ROOT"),
		DriveRootID:   os.Getenv("FBACKUP_GDRIVE_ROOT_FOLDER_ID"),
		DriveRootName: os.Getenv("FBACKUP_GDRIVE_ROOT_FOLDER_NAME"),
		Bindings:      make(model.Bindings),
	}
	if c.Provider != Local && c.Provider != GDrive {
		return c, exitcode.New(exitcode.ExitGeneral, "set FBACKUP_PROVIDER to local or gdrive")
	}
	if err := readJSON("FBACKUP_BINDINGS", &c.Bindings); err != nil {
		return c, err
	}
	for id := range c.Bindings {
		if !ValidID(id) {
			return c, ErrID
		}
	}
	if requiredID != "" {
		b := c.Bindings[requiredID]
		if c.Provider == Local && (b.Local == nil || b.Local.RootDir == "") ||
			c.Provider == GDrive && (b.GDrive == nil || !ValidDriveID(b.GDrive.FolderID) ||
				!ValidDriveID(b.GDrive.MetaFileID) || b.GDrive.MetaFileID == b.GDrive.FolderID) {
			return c, exitcode.ErrMismatch
		}
	}
	if c.Provider == GDrive {
		if err := readJSON("FBACKUP_GDRIVE_CREDENTIALS", &c.Credentials); err != nil {
			return c, err
		}
	}
	return c, nil
}
