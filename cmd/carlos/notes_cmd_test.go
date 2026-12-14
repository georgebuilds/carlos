package main

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/georgebuilds/carlos/internal/config"
	"github.com/georgebuilds/carlos/internal/notes"
)

func TestNotesValidateCLI_OKFAndLegacyObsidian(t *testing.T) {
	// Valid OKF bundle passes with --json.
	okfDir := filepath.Join(t.TempDir(), "notes")
	if _, err := notes.ScaffoldOKFBundle(okfDir); err != nil {
		t.Fatal(err)
	}
	var out, errBuf bytes.Buffer
	if err := runNotesIO([]string{"validate", "--path", okfDir, "--json"}, &out, &errBuf); err != nil {
		t.Fatalf("validate valid OKF bundle failed: %v\n%s", err, out.String())
	}
	var rep notesValidateReport
	if err := json.Unmarshal(out.Bytes(), &rep); err != nil {
		t.Fatalf("decode validate JSON: %v\n%s", err, out.String())
	}
	if !rep.Valid || rep.Format != "okf" || rep.OKFVersion != "0.3" {
		t.Errorf("unexpected validate report: %+v", rep)
	}

	// Invalid OKF bundle (frontmatter in log.md) fails validation.
	if err := os.WriteFile(filepath.Join(okfDir, "log.md"), []byte("---\ntype: \"Note\"\n---\n# Log\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	out.Reset()
	if err := runNotesIO([]string{"validate", "--path", okfDir}, &out, &errBuf); err == nil {
		t.Fatalf("expected invalid OKF bundle to fail validate:\n%s", out.String())
	}
	if !strings.Contains(out.String(), "okf/log-frontmatter") {
		t.Errorf("expected okf/log-frontmatter diagnostic, got:\n%s", out.String())
	}

	// Legacy Obsidian vault prints deprecation + migration guidance.
	obsDir := t.TempDir()
	if err := os.WriteFile(filepath.Join(obsDir, "legacy.md"), []byte("# Legacy\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	out.Reset()
	if err := runNotesIO([]string{"validate", "--path", obsDir}, &out, &errBuf); err == nil {
		t.Fatal("expected validate on legacy Obsidian vault to return non-nil error")
	}
	if !strings.Contains(out.String(), "carlos notes migrate --dry-run") {
		t.Errorf("expected migration guidance, got:\n%s", out.String())
	}
}

func TestNotesMigrateCLI_FourStageSwitchAndThreeWayRollback(t *testing.T) {
	home := t.TempDir()
	cfgPath := filepath.Join(home, ".carlos", "config.yaml")
	t.Setenv("CARLOS_CONFIG", cfgPath)

	obsDir := filepath.Join(home, "old-vault")
	if err := os.MkdirAll(obsDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(obsDir, "alpha.md"), []byte("# Alpha\n\nLinks to [[beta]].\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(obsDir, "beta.md"), []byte("# Beta\n\nTarget note.\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(obsDir, "todos.md"), []byte("- [ ] ship okf ^todo-111111\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	initialCfg := &config.Config{
		UserName: "Boss",
		Vault: config.VaultConfig{
			Path: obsDir,
		},
	}
	if err := config.Save(cfgPath, initialCfg); err != nil {
		t.Fatal(err)
	}

	targetDir := filepath.Join(home, ".carlos", "notes")
	var out, errBuf bytes.Buffer

	// Stage 1: Dry-run.
	if err := runNotesIO([]string{"migrate", "--dry-run", "--to", targetDir}, &out, &errBuf); err != nil {
		t.Fatalf("dry-run failed: %v\n%s", err, out.String())
	}
	if _, err := os.Stat(targetDir); !os.IsNotExist(err) {
		t.Fatal("dry-run must not create target dir")
	}

	// Stages 2-4: Export + export todos + atomic config cutover (--switch).
	out.Reset()
	if err := runNotesIO([]string{"migrate", "--to", targetDir, "--export-todos", "--switch"}, &out, &errBuf); err != nil {
		t.Fatalf("migrate --switch failed: %v\n%s", err, out.String())
	}
	switchedCfg, err := config.Load(cfgPath)
	if err != nil {
		t.Fatal(err)
	}
	if switchedCfg.Vault.Path != targetDir || switchedCfg.Vault.Format != config.VaultFormatOKF {
		t.Fatalf("config after --switch = %+v, want path=%s format=okf", switchedCfg.Vault, targetDir)
	}

	// Validate the newly switched OKF bundle via `carlos notes validate` (using config default!).
	out.Reset()
	if err := runNotesIO([]string{"validate"}, &out, &errBuf); err != nil {
		t.Fatalf("validate after switch failed: %v\n%s", err, out.String())
	}

	// Introduce a post-migration edit -> --rollback MUST refuse without --force.
	if err := os.WriteFile(filepath.Join(targetDir, "new-note.md"), []byte("---\ntype: \"Note\"\n---\nEdited.\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	out.Reset()
	if err := runNotesIO([]string{"migrate", "--rollback"}, &out, &errBuf); err == nil {
		t.Fatalf("expected rollback refusal on post-migration edit:\n%s", out.String())
	}
	if !strings.Contains(out.String(), "added:    new-note.md") {
		t.Errorf("expected 3-way diff listing added file, got:\n%s", out.String())
	}

	// --rollback --force restores config.yaml while keeping the edited OKF dir intact.
	out.Reset()
	if err := runNotesIO([]string{"migrate", "--rollback", "--force"}, &out, &errBuf); err != nil {
		t.Fatalf("rollback --force failed: %v\n%s", err, out.String())
	}
	restoredCfg, err := config.Load(cfgPath)
	if err != nil {
		t.Fatal(err)
	}
	if restoredCfg.Vault.Path != obsDir || restoredCfg.Vault.Format != "" {
		t.Errorf("restored config = %+v, want path=%s format=\"\"", restoredCfg.Vault, obsDir)
	}
	if _, err := os.Stat(filepath.Join(targetDir, "new-note.md")); err != nil {
		t.Errorf("rollback must keep edited OKF directory intact on disk: %v", err)
	}
}

func TestNotesMigrateCLI_TwoStepExportThenSwitch(t *testing.T) {
	home := t.TempDir()
	cfgPath := filepath.Join(home, ".carlos", "config.yaml")
	t.Setenv("CARLOS_CONFIG", cfgPath)

	obsDir := filepath.Join(home, "legacy-vault")
	if err := os.MkdirAll(obsDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(obsDir, "note.md"), []byte("# Note\n\nBody.\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := config.Save(cfgPath, &config.Config{
		UserName: "Boss",
		Vault:    config.VaultConfig{Path: obsDir},
	}); err != nil {
		t.Fatal(err)
	}

	targetDir := filepath.Join(home, ".carlos", "notes")
	var out, errBuf bytes.Buffer

	// Step 1: Export without --switch.
	if err := runNotesIO([]string{"migrate", "--to", targetDir}, &out, &errBuf); err != nil {
		t.Fatalf("step 1 export failed: %v\n%s", err, out.String())
	}
	cfgBefore, err := config.Load(cfgPath)
	if err != nil {
		t.Fatal(err)
	}
	if cfgBefore.Vault.Path != obsDir {
		t.Fatalf("config should stay on source before --switch, got %+v", cfgBefore.Vault)
	}

	// Step 2: Re-run with --switch against the already-exported target.
	out.Reset()
	if err := runNotesIO([]string{"migrate", "--to", targetDir, "--switch"}, &out, &errBuf); err != nil {
		t.Fatalf("step 2 --switch failed: %v\n%s", err, out.String())
	}
	cfgAfter, err := config.Load(cfgPath)
	if err != nil {
		t.Fatal(err)
	}
	if cfgAfter.Vault.Path != targetDir || cfgAfter.Vault.Format != config.VaultFormatOKF {
		t.Fatalf("config after two-step --switch = %+v, want path=%s format=okf", cfgAfter.Vault, targetDir)
	}

	// Verify drifted target refuses two-step --switch.
	targetDir2 := filepath.Join(home, ".carlos", "notes2")
	out.Reset()
	if err := config.Save(cfgPath, &config.Config{UserName: "Boss", Vault: config.VaultConfig{Path: obsDir}}); err != nil {
		t.Fatal(err)
	}
	if err := runNotesIO([]string{"migrate", "--to", targetDir2}, &out, &errBuf); err != nil {
		t.Fatalf("second export failed: %v", err)
	}
	if err := os.WriteFile(filepath.Join(targetDir2, "tampered.md"), []byte("---\ntype: \"Note\"\n---\nTampered.\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	out.Reset()
	if err := runNotesIO([]string{"migrate", "--to", targetDir2, "--switch"}, &out, &errBuf); err == nil {
		t.Fatalf("expected --switch to refuse drifted target")
	} else if !strings.Contains(err.Error(), "drifted") {
		t.Errorf("expected drift error, got %v", err)
	}
}

func TestNotesMigrateCLI_RollbackRejectsDryRunManifest(t *testing.T) {
	home := t.TempDir()
	cfgPath := filepath.Join(home, ".carlos", "config.yaml")
	t.Setenv("CARLOS_CONFIG", cfgPath)

	obsDir := filepath.Join(home, "legacy-vault")
	if err := os.MkdirAll(obsDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(obsDir, "note.md"), []byte("# Note\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := config.Save(cfgPath, &config.Config{
		UserName: "Boss",
		Vault:    config.VaultConfig{Path: obsDir},
	}); err != nil {
		t.Fatal(err)
	}

	var out, errBuf bytes.Buffer
	if err := runNotesIO([]string{"migrate", "--dry-run", "--json"}, &out, &errBuf); err != nil {
		t.Fatalf("dry-run failed: %v", err)
	}
	var payload struct {
		ManifestPath string `json:"manifest_path"`
	}
	if err := json.Unmarshal(out.Bytes(), &payload); err != nil {
		t.Fatalf("unmarshal dry-run JSON: %v", err)
	}
	out.Reset()
	err := runNotesIO([]string{"migrate", "--rollback", payload.ManifestPath}, &out, &errBuf)
	if err == nil {
		t.Fatal("expected rollback of dry-run manifest to fail")
	}
	if !strings.Contains(err.Error(), "dry-run") {
		t.Errorf("expected dry-run rejection message, got %v", err)
	}
}
