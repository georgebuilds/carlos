package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/georgebuilds/carlos/internal/config"
	"github.com/georgebuilds/carlos/internal/notes"
	"github.com/georgebuilds/knopher/okf"
)

func runNotes(args []string) error {
	return runNotesIO(args, os.Stdout, os.Stderr)
}

func runNotesIO(args []string, stdout, stderr io.Writer) error {
	if len(args) == 0 {
		printNotesUsage(stdout)
		return errors.New("notes: subcommand required (validate | migrate)")
	}
	switch args[0] {
	case "validate":
		return runNotesValidate(args[1:], stdout, stderr)
	case "migrate":
		return runNotesMigrate(args[1:], stdout, stderr)
	case "help", "-h", "--help":
		printNotesUsage(stdout)
		return nil
	default:
		printNotesUsage(stderr)
		return fmt.Errorf("notes: unknown subcommand %q (expected: validate | migrate)", args[0])
	}
}

func printNotesUsage(w io.Writer) {
	fmt.Fprintln(w, `Usage:
  carlos notes validate [flags]    validate an OKF v0.3 bundle in-process via knopher
  carlos notes migrate  [flags]    non-destructively migrate a legacy Obsidian vault to OKF v0.3

Validate flags:
  --path <dir>                     bundle directory (defaults to configured vault.path)
  --strict                         treat warnings as errors
  --check-stale                    flag expired stale_after concepts
  --check-orphans                  flag unreferenced concepts
  --check-index-coverage           flag concepts not linked from index.md
  --warn-non-concepts              warn on untyped Markdown files
  --json                           emit machine-readable JSON on stdout

Migrate flags:
  --from <dir>                     source Obsidian vault (defaults to configured vault.path)
  --to <dir>                       destination OKF v0.3 directory (must not exist or be empty)
  --dry-run                        Stage 1 inventory & blocker preview only (no destination writes)
  --switch                         Stage 4 atomic config.yaml cutover after validation succeeds
  --export-todos                   export legacy todos.md / ^todo-* tasks to ~/.carlos/todos/
  --todos-path <dir>               override local task directory for --export-todos / --switch
  --allow-ambiguous                resolve ambiguous wikilinks to shortest path with a warning
  --rollback [id-or-path]          restore config.yaml from a migration manifest (3-way diff check)
  --force                          allow --rollback even when exported OKF files were edited
  --json                           emit machine-readable JSON on stdout`)
}

type notesValidateReport struct {
	Path        string           `json:"path"`
	Format      string           `json:"format"`
	OKFVersion  string           `json:"okf_version,omitempty"`
	Documents   int              `json:"documents"`
	Concepts    int              `json:"concepts"`
	Errors      int              `json:"errors"`
	Warnings    int              `json:"warnings"`
	Valid       bool             `json:"valid"`
	Message     string           `json:"message,omitempty"`
	Diagnostics []okf.Diagnostic `json:"diagnostics"`
}

func runNotesValidate(args []string, stdout, stderr io.Writer) error {
	var (
		pathOverride string
		strict       bool
		jsonOut      bool
		policy       okf.Policy
	)
	for i := 0; i < len(args); i++ {
		switch args[i] {
		case "--path":
			if i+1 >= len(args) {
				return errors.New("notes validate: --path requires a directory")
			}
			i++
			pathOverride = args[i]
		case "--strict":
			strict = true
		case "--json":
			jsonOut = true
		case "--check-stale":
			policy.CheckStale = true
		case "--check-orphans":
			policy.CheckOrphans = true
		case "--check-index-coverage":
			policy.CheckIndexCoverage = true
		case "--warn-non-concepts":
			policy.WarnNonConcepts = true
		case "-h", "--help":
			printNotesUsage(stdout)
			return nil
		default:
			return fmt.Errorf("notes validate: unknown flag %q", args[i])
		}
	}

	var cfgVault config.VaultConfig
	if pathOverride == "" {
		cfg, err := config.Load(config.DefaultPath())
		if err != nil {
			return fmt.Errorf("notes validate: load config: %w (or pass --path <dir>)", err)
		}
		cfgVault = cfg.Vault
	} else {
		cfgVault.Path = pathOverride
	}

	absRoot, err := notes.ResolveVaultPath(cfgVault.Path, "")
	if err != nil {
		return fmt.Errorf("notes validate: %w", err)
	}
	format, err := notes.ResolveVaultFormat(cfgVault.Format, absRoot)
	if err != nil {
		return fmt.Errorf("notes validate: %w", err)
	}

	if format == notes.FormatObsidian {
		msg := "legacy Obsidian vault detected (deprecated); run `carlos notes migrate --dry-run` to preview migrating to OKF v0.3"
		rep := notesValidateReport{
			Path:        absRoot,
			Format:      format,
			Valid:       false,
			Message:     msg,
			Diagnostics: []okf.Diagnostic{},
		}
		if jsonOut {
			_ = writeJSON(stdout, rep)
		} else {
			fmt.Fprintf(stdout, "Vault: %s (format: obsidian)\n%s\n", absRoot, msg)
		}
		return errors.New("notes validate: vault is in legacy Obsidian format, not OKF v0.3")
	}

	bundle, err := okf.LoadContext(context.Background(), absRoot, okf.LoadOptions{
		Workers: 4,
		Policy:  policy,
		SkipPath: func(rel string, isDir bool) bool {
			return isVaultPathExcluded(rel, isDir, cfgVault.Exclude)
		},
	})
	if err != nil {
		return fmt.Errorf("notes validate: %w", err)
	}

	errCount, warnCount := bundle.DiagnosticCounts()
	valid := errCount == 0 && (!strict || warnCount == 0)
	diags := bundle.Diagnostics
	if diags == nil {
		diags = []okf.Diagnostic{}
	}

	rep := notesValidateReport{
		Path:        absRoot,
		Format:      format,
		OKFVersion:  bundle.Meta.OKFVersion,
		Documents:   len(bundle.Docs),
		Concepts:    len(bundle.Concepts),
		Errors:      errCount,
		Warnings:    warnCount,
		Valid:       valid,
		Diagnostics: diags,
	}

	if jsonOut {
		if err := writeJSON(stdout, rep); err != nil {
			return err
		}
	} else {
		ver := bundle.Meta.OKFVersion
		if ver == "" {
			ver = "unversioned"
		}
		fmt.Fprintf(stdout, "OKF bundle: %s (okf_version=%s, docs=%d, concepts=%d)\n",
			absRoot, ver, len(bundle.Docs), len(bundle.Concepts))
		for _, d := range diags {
			if d.Line > 0 {
				fmt.Fprintf(stdout, "  %s:%d [%s] %s: %s\n", d.Path, d.Line, d.Severity, d.Code, d.Message)
			} else {
				fmt.Fprintf(stdout, "  %s [%s] %s: %s\n", d.Path, d.Severity, d.Code, d.Message)
			}
		}
		fmt.Fprintf(stdout, "Summary: %d error(s), %d warning(s)\n", errCount, warnCount)
	}

	if !valid {
		return fmt.Errorf("notes validate: failed (%d error(s), %d warning(s))", errCount, warnCount)
	}
	return nil
}

type notesRollbackOutput struct {
	ManifestID   string              `json:"manifest_id"`
	ManifestPath string              `json:"manifest_path"`
	TargetBundle string              `json:"target_bundle"`
	Restored     bool                `json:"restored"`
	Forced       bool                `json:"forced,omitempty"`
	Check        notes.RollbackCheck `json:"check"`
}

func runNotesMigrate(args []string, stdout, stderr io.Writer) error {
	var (
		fromDir        string
		toDir          string
		todosPath      string
		dryRun         bool
		doSwitch       bool
		exportTodos    bool
		allowAmbiguous bool
		doRollback     bool
		rollbackTarget string
		force          bool
		jsonOut        bool
	)
	for i := 0; i < len(args); i++ {
		switch args[i] {
		case "--from":
			if i+1 >= len(args) {
				return errors.New("notes migrate: --from requires a directory")
			}
			i++
			fromDir = args[i]
		case "--to":
			if i+1 >= len(args) {
				return errors.New("notes migrate: --to requires a directory")
			}
			i++
			toDir = args[i]
		case "--todos-path":
			if i+1 >= len(args) {
				return errors.New("notes migrate: --todos-path requires a directory")
			}
			i++
			todosPath = args[i]
		case "--dry-run":
			dryRun = true
		case "--switch":
			doSwitch = true
		case "--export-todos":
			exportTodos = true
		case "--allow-ambiguous":
			allowAmbiguous = true
		case "--rollback":
			doRollback = true
			if i+1 < len(args) && !strings.HasPrefix(args[i+1], "-") {
				i++
				rollbackTarget = args[i]
			}
		case "--force":
			force = true
		case "--json":
			jsonOut = true
		case "-h", "--help":
			printNotesUsage(stdout)
			return nil
		default:
			return fmt.Errorf("notes migrate: unknown flag %q", args[i])
		}
	}

	manifestDir := config.DefaultMigrationsDir()
	cfgPath := config.DefaultPath()

	if doRollback {
		return runNotesMigrateRollback(cfgPath, manifestDir, rollbackTarget, force, jsonOut, stdout)
	}

	cfg, cfgErr := config.Load(cfgPath)
	if fromDir == "" {
		if cfgErr != nil {
			return fmt.Errorf("notes migrate: load config: %w (or pass --from <dir>)", cfgErr)
		}
		fromDir = cfg.Vault.Path
	}
	if strings.TrimSpace(fromDir) == "" {
		return errors.New("notes migrate: no source vault configured (pass --from <dir>)")
	}

	if !dryRun && strings.TrimSpace(toDir) == "" {
		absFrom, err := notes.ResolveVaultPath(fromDir, "")
		if err != nil {
			return fmt.Errorf("notes migrate: resolve --from: %w", err)
		}
		defaultNotes := filepath.Join(config.DefaultDir(), "notes")
		if filepath.Clean(absFrom) == filepath.Clean(defaultNotes) {
			toDir = filepath.Clean(absFrom) + "-okf"
		} else {
			toDir = defaultNotes
		}
	}

	var (
		excludes     []string
		defaultFrame string
		prevSnap     *notes.MigrationConfigSnap
	)
	if cfg != nil {
		excludes = cfg.Vault.Exclude
		defaultFrame = cfg.Frames.Default
		prevSnap = &notes.MigrationConfigSnap{
			VaultPath:   cfg.Vault.Path,
			VaultFormat: cfg.Vault.Format,
			TodosPath:   cfg.Todos.Path,
		}
	}

	resolvedTodosDir := todosPath
	if resolvedTodosDir == "" {
		if cfg != nil && strings.TrimSpace(cfg.Todos.Path) != "" {
			resolvedTodosDir = cfg.Todos.Path
		} else {
			resolvedTodosDir = config.DefaultTodosDir()
		}
	}

	// Two-step cutover: if --switch is requested against a destination that
	// already has a pending (non-switched) export manifest, verify integrity
	// (3-way CheckRollback + in-process okf.LoadContext) and cut config.yaml
	// over atomically without re-running export.
	if !dryRun && doSwitch && strings.TrimSpace(toDir) != "" {
		absFrom, ferr := notes.ResolveVaultPath(fromDir, "")
		absTo, terr := notes.ResolveVaultPath(toDir, "")
		if ferr == nil && terr == nil {
			pending, pendingPath, perr := notes.FindPendingMigrationManifest(manifestDir, absFrom, absTo)
			if perr != nil {
				return perr
			}
			if pending != nil {
				return runNotesMigrateSwitchExisting(cfgPath, cfg, cfgErr, manifestDir, pending, pendingPath, todosPath, jsonOut, stdout)
			}
		}
	}

	manifest, manifestPath, err := notes.RunMigration(context.Background(), notes.MigrateOptions{
		SourceDir:      fromDir,
		TargetDir:      toDir,
		ManifestDir:    manifestDir,
		TodosDir:       resolvedTodosDir,
		ExportTodos:    exportTodos,
		DryRun:         dryRun,
		AllowAmbiguous: allowAmbiguous,
		Excludes:       excludes,
		DefaultFrame:   defaultFrame,
		PreviousConfig: prevSnap,
		Now:            time.Now().UTC(),
	})

	// Stage 4: Atomic config.yaml cutover when --switch is requested.
	if err == nil && !dryRun && doSwitch {
		if cfg == nil {
			return fmt.Errorf("notes migrate: --switch requires an existing config at %s (%v)", cfgPath, cfgErr)
		}
		cfg.Vault.Path = manifest.TargetBundle
		cfg.Vault.Format = config.VaultFormatOKF
		if strings.TrimSpace(todosPath) != "" {
			cfg.Todos.Path = todosPath
		}
		if serr := config.Save(cfgPath, cfg); serr != nil {
			return fmt.Errorf("notes migrate: save config for --switch: %w", serr)
		}
		manifest.Switched = true
		manifest.SwitchedAt = time.Now().UTC().Format(time.RFC3339)
		if mp, merr := notes.SaveMigrationManifest(manifestDir, manifest); merr == nil {
			manifestPath = mp
		}
	}

	if manifest != nil {
		if jsonOut {
			_ = writeJSON(stdout, struct {
				ManifestPath string                   `json:"manifest_path,omitempty"`
				Manifest     *notes.MigrationManifest `json:"manifest"`
			}{
				ManifestPath: manifestPath,
				Manifest:     manifest,
			})
		} else {
			printMigrationSummary(stdout, manifest, manifestPath)
		}
	}
	if err != nil {
		return err
	}
	if dryRun && len(manifest.Blockers) > 0 {
		fmt.Fprintf(stderr, "notes migrate: dry-run found %d blocker(s) to resolve before export\n", len(manifest.Blockers))
		return fmt.Errorf("notes migrate: dry-run found %d blocker(s)", len(manifest.Blockers))
	}
	return nil
}

func runNotesMigrateSwitchExisting(
	cfgPath string,
	cfg *config.Config,
	cfgErr error,
	manifestDir string,
	manifest *notes.MigrationManifest,
	manifestPath string,
	todosPath string,
	jsonOut bool,
	stdout io.Writer,
) error {
	if cfg == nil {
		return fmt.Errorf("notes migrate: --switch requires an existing config at %s (%v)", cfgPath, cfgErr)
	}
	check, err := notes.CheckRollback(manifest)
	if err != nil {
		return err
	}
	if !check.Clean {
		return fmt.Errorf(
			"notes migrate --switch: staged target %s drifted since export (modified=%d added=%d deleted=%d); re-export to a clean destination",
			manifest.TargetBundle, len(check.Modified), len(check.Added), len(check.Deleted),
		)
	}
	bundle, err := okf.LoadContext(context.Background(), manifest.TargetBundle, okf.LoadOptions{Workers: 4})
	if err != nil {
		return fmt.Errorf("notes migrate --switch: validate target bundle: %w", err)
	}
	if bundle.HasErrors() {
		errs, _ := bundle.DiagnosticCounts()
		return fmt.Errorf("notes migrate --switch: target bundle %s failed OKF validation with %d error(s)", manifest.TargetBundle, errs)
	}
	if manifest.PreviousConfig == nil {
		manifest.PreviousConfig = &notes.MigrationConfigSnap{
			VaultPath:   cfg.Vault.Path,
			VaultFormat: cfg.Vault.Format,
			TodosPath:   cfg.Todos.Path,
		}
	}
	cfg.Vault.Path = manifest.TargetBundle
	cfg.Vault.Format = config.VaultFormatOKF
	if strings.TrimSpace(todosPath) != "" {
		cfg.Todos.Path = todosPath
	}
	if err := config.Save(cfgPath, cfg); err != nil {
		return fmt.Errorf("notes migrate: save config for --switch: %w", err)
	}
	manifest.Switched = true
	manifest.SwitchedAt = time.Now().UTC().Format(time.RFC3339)
	if mp, merr := notes.SaveMigrationManifest(manifestDir, manifest); merr == nil {
		manifestPath = mp
	}
	if jsonOut {
		return writeJSON(stdout, struct {
			ManifestPath string                   `json:"manifest_path,omitempty"`
			Manifest     *notes.MigrationManifest `json:"manifest"`
		}{
			ManifestPath: manifestPath,
			Manifest:     manifest,
		})
	}
	printMigrationSummary(stdout, manifest, manifestPath)
	return nil
}

func runNotesMigrateRollback(cfgPath, manifestDir, idOrPath string, force, jsonOut bool, stdout io.Writer) error {
	manifest, manifestPath, err := notes.LoadMigrationManifest(manifestDir, idOrPath)
	if err != nil {
		return err
	}
	if manifest.DryRun {
		return fmt.Errorf("notes migrate --rollback: manifest %s is a dry-run snapshot (nothing was migrated)", manifest.ID)
	}
	if manifest.PreviousConfig == nil {
		return fmt.Errorf("notes migrate --rollback: manifest %s has no previous_config snapshot", manifest.ID)
	}
	check, err := notes.CheckRollback(manifest)
	if err != nil {
		return err
	}
	out := notesRollbackOutput{
		ManifestID:   manifest.ID,
		ManifestPath: manifestPath,
		TargetBundle: manifest.TargetBundle,
		Check:        check,
		Forced:       force,
	}
	if !check.Clean && !force {
		if jsonOut {
			_ = writeJSON(stdout, out)
		} else {
			fmt.Fprintf(stdout, "Rollback refused for manifest %s: post-migration edits detected in %s\n", manifest.ID, manifest.TargetBundle)
			for _, p := range check.Modified {
				fmt.Fprintf(stdout, "  modified: %s\n", p)
			}
			for _, p := range check.Added {
				fmt.Fprintf(stdout, "  added:    %s\n", p)
			}
			for _, p := range check.Deleted {
				fmt.Fprintf(stdout, "  deleted:  %s\n", p)
			}
			fmt.Fprintln(stdout, "Re-run with --force to revert config.yaml while keeping the edited OKF directory on disk.")
		}
		return errors.New("notes migrate --rollback: post-migration edits detected (re-run with --force to override)")
	}

	cfg, err := config.Load(cfgPath)
	if err != nil {
		return fmt.Errorf("notes migrate --rollback: load config %s: %w", cfgPath, err)
	}
	cfg.Vault.Path = manifest.PreviousConfig.VaultPath
	cfg.Vault.Format = manifest.PreviousConfig.VaultFormat
	cfg.Todos.Path = manifest.PreviousConfig.TodosPath
	if err := config.Save(cfgPath, cfg); err != nil {
		return fmt.Errorf("notes migrate --rollback: save config: %w", err)
	}

	out.Restored = true
	if jsonOut {
		return writeJSON(stdout, out)
	}
	fmt.Fprintf(stdout, "Rolled back %s to vault.path=%s (format=%q).\n",
		cfgPath, cfg.Vault.Path, cfg.Vault.Format)
	fmt.Fprintf(stdout, "Exported OKF directory kept intact at %s.\n", manifest.TargetBundle)
	return nil
}

func printMigrationSummary(w io.Writer, m *notes.MigrationManifest, manifestPath string) {
	mode := "Export"
	if m.DryRun {
		mode = "Dry-run"
	}
	fmt.Fprintf(w, "Migration %s (id=%s)\n", mode, m.ID)
	fmt.Fprintf(w, "  source:   %s (untouched)\n", m.SourceVault)
	if m.TargetBundle != "" {
		fmt.Fprintf(w, "  target:   %s\n", m.TargetBundle)
	}
	fmt.Fprintf(w, "  snapshot: %s\n", m.BaseSnapshot)
	fmt.Fprintf(w, "  files:    %d source (%d markdown, %d concepts, %d assets, %d todos.md skipped)\n",
		m.Summary.SourceFiles, m.Summary.MarkdownFiles, m.Summary.ConceptsExported,
		m.Summary.AssetsCopied, m.Summary.TodoFilesSkipped)
	fmt.Fprintf(w, "  links:    %d wikilinks rewritten (%d ambiguous, %d unresolved)\n",
		m.Summary.WikilinksRewritten, m.Summary.AmbiguousWikilinks, m.Summary.UnresolvedLinks)
	if m.Summary.TasksDetected > 0 {
		fmt.Fprintf(w, "  tasks:    %d task line(s) detected", m.Summary.TasksDetected)
		if m.TodosExported > 0 {
			fmt.Fprintf(w, " (%d exported to %s)", m.TodosExported, m.TodosDir)
		}
		fmt.Fprintln(w)
	}
	if len(m.Blockers) > 0 {
		fmt.Fprintf(w, "Blockers (%d):\n", len(m.Blockers))
		for _, b := range m.Blockers {
			if b.Line > 0 {
				fmt.Fprintf(w, "  %s:%d [%s] %s\n", b.Path, b.Line, b.Code, b.Message)
			} else {
				fmt.Fprintf(w, "  %s [%s] %s\n", b.Path, b.Code, b.Message)
			}
		}
	}
	if len(m.Warnings) > 0 {
		fmt.Fprintf(w, "Warnings (%d):\n", len(m.Warnings))
		for _, warn := range m.Warnings {
			if warn.Line > 0 {
				fmt.Fprintf(w, "  %s:%d [%s] %s\n", warn.Path, warn.Line, warn.Code, warn.Message)
			} else {
				fmt.Fprintf(w, "  %s [%s] %s\n", warn.Path, warn.Code, warn.Message)
			}
		}
	}
	if manifestPath != "" {
		fmt.Fprintf(w, "Manifest: %s\n", manifestPath)
	}
	if m.Switched {
		fmt.Fprintf(w, "Config switched to %s (format: okf). Run `carlos notes migrate --rollback %s` to revert.\n", m.TargetBundle, m.ID)
	} else if !m.DryRun && len(m.Blockers) == 0 {
		fmt.Fprintf(w, "Export validated cleanly. Re-run with --switch (or update config.yaml) when ready to cut over.\n")
	}
}

func writeJSON(w io.Writer, v any) error {
	enc := json.NewEncoder(w)
	enc.SetIndent("", "  ")
	return enc.Encode(v)
}

func isVaultPathExcluded(rel string, isDir bool, patterns []string) bool {
	if len(patterns) == 0 {
		return false
	}
	check := filepath.ToSlash(rel)
	if isDir && !strings.HasSuffix(check, "/") {
		check += "/"
	}
	for _, p := range patterns {
		p = filepath.ToSlash(strings.TrimSpace(p))
		if p == "" {
			continue
		}
		if strings.HasSuffix(p, "/**") {
			prefix := strings.TrimSuffix(p, "/**") + "/"
			if strings.HasPrefix(check, prefix) {
				return true
			}
		}
		if matched, _ := filepath.Match(p, check); matched {
			return true
		}
		if !isDir {
			if matched, _ := filepath.Match(p, filepath.Base(check)); matched {
				return true
			}
		}
	}
	return false
}
