package main

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/georgebuilds/carlos/internal/config"
	"github.com/georgebuilds/carlos/internal/farewell"
	"github.com/georgebuilds/carlos/internal/notes"
	"github.com/georgebuilds/carlos/internal/theme"
)

func TestLegacyObsidianDeprecationNotice_ThrottledAndSilentForOKF(t *testing.T) {
	t.Setenv("CARLOS_NO_DEPRECATION_NOTICE", "")

	// OKF bundle: never emits deprecation notice.
	okfDir := filepath.Join(t.TempDir(), "okf-notes")
	if _, err := notes.ScaffoldOKFBundle(okfDir); err != nil {
		t.Fatal(err)
	}
	okfCfg := &config.Config{Vault: config.VaultConfig{Path: okfDir}}
	stateDir := t.TempDir()
	now := time.Date(2026, 12, 14, 10, 0, 0, 0, time.UTC)

	var buf bytes.Buffer
	if emitted := maybeEmitLegacyObsidianNotice(&buf, okfCfg, stateDir, now); emitted || buf.Len() > 0 {
		t.Fatalf("OKF bundle should not emit legacy notice, got %q", buf.String())
	}

	// Legacy Obsidian vault (format omitted, auto-detected via .md file).
	obsDir := t.TempDir()
	if err := os.WriteFile(filepath.Join(obsDir, "note.md"), []byte("# Legacy\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	obsCfg := &config.Config{Vault: config.VaultConfig{Path: obsDir}}

	// First call emits once.
	if emitted := maybeEmitLegacyObsidianNotice(&buf, obsCfg, stateDir, now); !emitted {
		t.Fatal("expected first call to emit deprecation notice")
	}
	if !strings.Contains(buf.String(), "carlos notes migrate --dry-run") {
		t.Errorf("notice missing migration command: %q", buf.String())
	}

	// Second call 1 hour later is suppressed (non-spammy).
	buf.Reset()
	if emitted := maybeEmitLegacyObsidianNotice(&buf, obsCfg, stateDir, now.Add(time.Hour)); emitted || buf.Len() > 0 {
		t.Errorf("expected notice suppressed within 24h, got %q", buf.String())
	}

	// Call after 25 hours emits again.
	if emitted := maybeEmitLegacyObsidianNotice(&buf, obsCfg, stateDir, now.Add(25*time.Hour)); !emitted {
		t.Error("expected notice re-emitted after 24h window")
	}

	// Opt-out env suppresses notice.
	t.Setenv("CARLOS_NO_DEPRECATION_NOTICE", "1")
	buf.Reset()
	if emitted := maybeEmitLegacyObsidianNotice(&buf, obsCfg, t.TempDir(), now); emitted || buf.Len() > 0 {
		t.Errorf("expected CARLOS_NO_DEPRECATION_NOTICE=1 to suppress notice, got %q", buf.String())
	}
}

func TestQueueLegacyObsidianVault_AddsPanelItem(t *testing.T) {
	t.Setenv("CARLOS_NO_DEPRECATION_NOTICE", "")
	t.Setenv("CARLOS_CONFIG", filepath.Join(t.TempDir(), "config.yaml"))

	obsDir := t.TempDir()
	if err := os.WriteFile(filepath.Join(obsDir, "old.md"), []byte("# Old\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	cfg := &config.Config{Vault: config.VaultConfig{Path: obsDir}}
	panel := farewell.New()
	queueLegacyObsidianVault(cfg, panel)
	rendered := panel.Render(80, theme.Load(theme.Options{}))
	if !strings.Contains(rendered, "carlos notes migrate") {
		t.Errorf("expected farewell panel to include migration guidance, got:\n%s", rendered)
	}
}
