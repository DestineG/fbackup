package cli

import (
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"slices"
	"strings"

	"github.com/DestineG/fbackup/internal/auth"
	"github.com/DestineG/fbackup/internal/config"
	"github.com/DestineG/fbackup/internal/exitcode"
	"github.com/DestineG/fbackup/internal/model"
	"github.com/DestineG/fbackup/internal/service"
	"github.com/DestineG/fbackup/internal/target"
)

const usage = `fbackup commands (append --json for machine-readable output)
  init --id ID
  push --id ID --slot SLOT --file PATH [--meta KEY=VALUE ...]
  sync --id ID --prefix PREFIX --dir DIR [--concurrency 2]
  list --id ID [--slot SLOT | --sync-prefix PREFIX]
  verify --id ID --slot SLOT [--run-id RID | --latest] [--deep]
  prune --id ID --slot SLOT [--keep-daily 14] [--keep-monthly 12] [--min-keep 3] [--execute]
  pull --id ID --slot SLOT (--run-id RID | --latest) --out FILE
  pull --id ID --sync-prefix PREFIX --out-dir DIR
  doctor [--id ID]
  auth login --client-file PATH --out PATH
`

var errArgs = exitcode.New(exitcode.ExitGeneral, "invalid arguments, see fbackup --help")

type options struct {
	cmd, id, slot, run, file, dir, prefix, syncPrefix, out, outDir, clientFile string
	deep, latest, dryRun, json                                                 bool
	concurrency                                                                int
	meta                                                                       map[string]string
	retention                                                                  service.Retention
}

func (o *options) parse(args []string) error {
	if len(args) == 0 {
		return errArgs
	}
	o.cmd = args[0]
	args = args[1:]
	fs := flag.NewFlagSet(o.cmd, flag.ContinueOnError)
	// The flag package includes rejected input in diagnostics. Never echo it.
	fs.SetOutput(io.Discard)
	str := func(p *string, name string) { fs.StringVar(p, name, "", "") }
	if o.cmd != "auth" {
		str(&o.id, "id")
		fs.BoolVar(&o.json, "json", false, "")
	}
	switch o.cmd {
	case "init", "doctor":
	case "push":
		str(&o.slot, "slot")
		str(&o.file, "file")
		o.meta = map[string]string{}
		fs.Func("meta", "", func(v string) error {
			k, value, ok := strings.Cut(v, "=")
			if !ok || k == "" || config.Sensitive(v) {
				return errArgs
			}
			o.meta[k] = value
			return nil
		})
	case "sync":
		str(&o.prefix, "prefix")
		str(&o.dir, "dir")
		fs.IntVar(&o.concurrency, "concurrency", 2, "")
	case "list":
		str(&o.slot, "slot")
		str(&o.syncPrefix, "sync-prefix")
	case "pull", "verify":
		str(&o.slot, "slot")
		str(&o.run, "run-id")
		fs.BoolVar(&o.latest, "latest", false, "")
		if o.cmd == "verify" {
			fs.BoolVar(&o.deep, "deep", false, "")
		} else {
			str(&o.syncPrefix, "sync-prefix")
			str(&o.out, "out")
			str(&o.outDir, "out-dir")
		}
	case "prune":
		str(&o.slot, "slot")
		fs.IntVar(&o.retention.KeepDaily, "keep-daily", 14, "")
		fs.IntVar(&o.retention.KeepMonthly, "keep-monthly", 12, "")
		fs.IntVar(&o.retention.MinKeep, "min-keep", 3, "")
		fs.BoolVar(&o.retention.Execute, "execute", false, "")
		fs.BoolVar(&o.dryRun, "dry-run", false, "")
	case "auth":
		if len(args) == 0 || args[0] != "login" {
			return errArgs
		}
		args = args[1:]
		str(&o.clientFile, "client-file")
		str(&o.out, "out")
	default:
		return errArgs
	}
	if err := fs.Parse(args); err != nil {
		if err == flag.ErrHelp {
			return err
		}
		return errArgs
	}
	empty := false
	fs.Visit(func(f *flag.Flag) {
		if f.Name != "meta" && f.Value.String() == "" {
			empty = true
		}
	})
	if empty || fs.NArg() != 0 || o.latest && o.run != "" || o.slot != "" && o.syncPrefix != "" || o.dryRun && o.retention.Execute {
		return errArgs
	}
	if o.out != "" && !config.ValidOutputFile(o.out) {
		return errArgs
	}
	if o.cmd == "auth" {
		if o.clientFile == "" || o.out == "" {
			return errArgs
		}
		return nil
	}
	if o.cmd != "doctor" && o.id == "" {
		return errArgs
	}
	if o.id != "" && !config.ValidID(o.id) {
		return config.ErrID
	}
	if o.slot != "" && !config.ValidSlot(o.slot) || o.run != "" && !config.ValidRunID(o.run) ||
		o.syncPrefix != "" && !config.ValidRelPath(o.syncPrefix) {
		return errArgs
	}
	switch o.cmd {
	case "prune":
		if o.slot == "" {
			return errArgs
		}
		return o.retention.Validate()
	case "push":
		if o.file == "" || o.slot == "" {
			return errArgs
		}
	case "sync":
		if o.dir == "" || !config.ValidRelPath(o.prefix) || o.concurrency < 1 {
			return errArgs
		}
	case "verify":
		if o.slot == "" {
			return errArgs
		}
	case "pull":
		if o.syncPrefix != "" {
			if o.outDir == "" || o.out != "" || o.run != "" || o.latest {
				return errArgs
			}
		} else if o.slot == "" || o.out == "" || o.outDir != "" || !o.latest && o.run == "" {
			return errArgs
		}
	}
	return nil
}

func (o options) execute(ctx context.Context, s service.Service) (any, error) {
	switch o.cmd {
	case "init":
		return s.Init(ctx, o.id)
	case "push":
		return s.Push(ctx, o.id, o.slot, o.file, o.meta)
	case "sync":
		return s.Sync(ctx, o.id, o.prefix, o.dir, o.concurrency)
	case "list":
		if o.syncPrefix != "" {
			return s.ListSync(ctx, o.id, o.syncPrefix)
		}
		return s.List(ctx, o.id, o.slot)
	case "verify":
		return s.Verify(ctx, o.id, o.slot, o.run, o.deep)
	case "prune":
		return s.Prune(ctx, o.id, o.slot, o.retention)
	case "pull":
		return s.Pull(ctx, o.id, service.PullOptions{Slot: o.slot, RunID: o.run, Out: o.out, SyncPrefix: o.syncPrefix, OutDir: o.outDir})
	case "doctor":
		return map[string]bool{"ok": true}, s.Doctor(ctx, o.id)
	}
	return nil, errArgs
}

func report(w io.Writer, err error, asJSON bool) int {
	code, msg := exitcode.Code(err), exitcode.Message(err)
	if asJSON {
		_ = json.NewEncoder(w).Encode(map[string]any{"error": msg, "exit_code": code})
	} else {
		fmt.Fprintln(w, "fbackup:", msg)
	}
	return code
}

func Run(ctx context.Context, args []string, stdout, stderr io.Writer) int {
	if len(args) > 0 && (args[0] == "--help" || args[0] == "help" || args[0] == "-h") {
		fmt.Fprint(stdout, usage)
		return exitcode.ExitOK
	}
	var o options
	if err := o.parse(args); err != nil {
		if err == flag.ErrHelp {
			fmt.Fprint(stdout, usage)
			return exitcode.ExitOK
		}
		return report(stderr, err, o.json || slices.Contains(args, "--json"))
	}
	if o.cmd == "auth" {
		if err := auth.Login(ctx, o.clientFile, o.out, stderr); err != nil {
			return report(stderr, err, false)
		}
		fmt.Fprintln(stdout, "Credentials saved.")
		return exitcode.ExitOK
	}
	requiredID := o.id
	if o.cmd == "init" {
		requiredID = ""
	}
	cfg, err := config.LoadFor(requiredID)
	if err != nil {
		return report(stderr, err, o.json)
	}
	var backend target.BackupTarget
	var drive *target.GoogleDriveTarget
	if cfg.Provider == config.Local {
		backend = &target.LocalDirTarget{Root: cfg.LocalRoot, Bindings: cfg.Bindings}
	} else {
		drive = target.NewGoogleDriveTarget(cfg, target.DriveOptions{})
		backend = drive
		for k, v := range o.meta {
			if drive.ContainsSecret(k) || drive.ContainsSecret(v) {
				return report(stderr, errArgs, o.json)
			}
		}
	}
	result, err := o.execute(ctx, service.Service{Target: backend})
	if err != nil {
		return report(stderr, err, o.json)
	}
	data, err := json.Marshal(result)
	if err != nil {
		return report(stderr, err, o.json)
	}
	if drive != nil && drive.ContainsSecret(string(data)) {
		return report(stderr, exitcode.New(exitcode.ExitGeneral, "sensitive output withheld"), o.json)
	}
	if o.json || o.cmd == "init" {
		_, err = fmt.Fprintln(stdout, string(data))
	} else {
		err = printText(stdout, result)
	}
	if err != nil {
		return report(stderr, err, o.json)
	}
	return exitcode.ExitOK
}

func printText(w io.Writer, result any) error {
	switch v := result.(type) {
	case model.RunManifest:
		_, err := fmt.Fprintf(w, "%s  %s  %s  %d bytes  %s\n", v.BackupID, v.Slot, v.RunID, v.Payload.Size, v.Payload.SHA256)
		return err
	case []model.RunManifest:
		for _, m := range v {
			if err := printText(w, m); err != nil {
				return err
			}
		}
		return nil
	case model.SyncList:
		for _, f := range v.Files {
			if _, err := fmt.Fprintf(w, "%d  %s\n", f.Size, f.RelPath); err != nil {
				return err
			}
		}
		_, err := fmt.Fprintf(w, "%d files, %d bytes\n", v.Count, v.Bytes)
		return err
	case map[string]bool:
		_, err := fmt.Fprintln(w, "OK")
		return err
	default:
		enc := json.NewEncoder(w)
		enc.SetIndent("", "  ")
		return enc.Encode(result)
	}
}
