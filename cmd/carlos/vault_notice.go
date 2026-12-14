package main

import (
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/georgebuilds/carlos/internal/config"
	"github.com/georgebuilds/carlos/internal/farewell"
	"github.com/georgebuilds/carlos/internal/notes"
	"github.com/georgebuilds/carlos/internal/tools"
)

const (
	legacyNoticeInterval = 24 * time.Hour
	legacyNoticeFile     = ".obsidian-deprecation-notice"
)

// legacyObsidianNotice returns a single-line deprecation notice when cfg's
// vault resolves to legacy Obsidian mode, or "" for OKF v0.3 / unconfigured vaults.
func legacyObsidianNotice(cfg *config.Config) string {
	if cfg == nil || strings.TrimSpace(cfg.Vault.Path) == "" {
		return ""
	}
	if tools.ResolveVaultFormat(cfg.Vault) != notes.FormatObsidian {
		return ""
	}
	return fmt.Sprintf(
		"carlos: notice: legacy Obsidian vault at %s is deprecated; run `carlos notes migrate --dry-run` to preview migrating to OKF v0.3.",
		cfg.Vault.Path,
	)
}

// shouldEmitLegacyNotice gates automatic deprecation notices to at most once
// per 24 hours per state directory so repeated CLI or TUI runs stay quiet.
func shouldEmitLegacyNotice(stateDir string, now time.Time) bool {
	if os.Getenv("CARLOS_NO_DEPRECATION_NOTICE") == "1" {
		return false
	}
	if strings.TrimSpace(stateDir) == "" {
		return true
	}
	marker := filepath.Join(stateDir, legacyNoticeFile)
	if info, err := os.Stat(marker); err == nil {
		if now.Sub(info.ModTime()) < legacyNoticeInterval {
			return false
		}
	}
	return true
}

func recordLegacyNoticeShown(stateDir string, now time.Time) {
	if strings.TrimSpace(stateDir) == "" {
		return
	}
	_ = os.MkdirAll(stateDir, 0o700)
	marker := filepath.Join(stateDir, legacyNoticeFile)
	_ = os.WriteFile(marker, []byte(now.UTC().Format(time.RFC3339)+"\n"), 0o600)
	_ = os.Chtimes(marker, now, now)
}

// maybeEmitLegacyObsidianNotice writes the deprecation notice to w at most
// once per 24h when cfg points to a legacy Obsidian vault.
func maybeEmitLegacyObsidianNotice(w io.Writer, cfg *config.Config, stateDir string, now time.Time) bool {
	msg := legacyObsidianNotice(cfg)
	if msg == "" || w == nil {
		return false
	}
	if !shouldEmitLegacyNotice(stateDir, now) {
		return false
	}
	fmt.Fprintln(w, msg)
	recordLegacyNoticeShown(stateDir, now)
	return true
}

func warnLegacyObsidianVault(cfg *config.Config) {
	maybeEmitLegacyObsidianNotice(os.Stderr, cfg, config.DefaultDir(), time.Now())
}

// queueLegacyObsidianVault surfaces the same throttled deprecation guidance on
// the TUI farewell panel so interactive users see it cleanly without alt-screen
// stderr clobbering.
func queueLegacyObsidianVault(cfg *config.Config, panel *farewell.Panel) {
	if panel == nil {
		return
	}
	if legacyObsidianNotice(cfg) == "" {
		return
	}
	now := time.Now()
	stateDir := config.DefaultDir()
	if !shouldEmitLegacyNotice(stateDir, now) {
		return
	}
	panel.AddWithDetail(
		"note",
		"legacy Obsidian vault is deprecated (OKF v0.3 is now the default)",
		"run `carlos notes migrate --dry-run` to preview migrating "+cfg.Vault.Path,
	)
	recordLegacyNoticeShown(stateDir, now)
}
