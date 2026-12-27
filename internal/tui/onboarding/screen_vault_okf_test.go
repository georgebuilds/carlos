package onboarding

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	tea "charm.land/bubbletea/v2"
	"github.com/georgebuilds/carlos/internal/config"
	"github.com/georgebuilds/carlos/internal/notes"
	"github.com/georgebuilds/knopher/okf"
)

func TestVaultScreen_FreshDefaultScaffoldsOKFv03Bundle(t *testing.T) {
	tmp := t.TempDir()
	t.Setenv("HOME", tmp)

	m := newVaultModel()
	if !strings.Contains(m.View().Content, "OKF v0.3") {
		t.Errorf("expected OKF v0.3 badge in View, got:\n%s", m.View().Content)
	}

	next, cmd := m.Update(tea.KeyPressMsg{Code: tea.KeyEnter})
	if cmd == nil {
		t.Fatal("expected nextScreen cmd")
	}
	msg := cmd()
	nsm, ok := msg.(nextScreenMsg)
	if !ok {
		t.Fatalf("expected nextScreenMsg, got %T", msg)
	}
	vr, ok := nsm.payload.(vaultResult)
	if !ok {
		t.Fatalf("expected vaultResult payload, got %T", nsm.payload)
	}
	if vr.format != notes.FormatOKF {
		t.Errorf("format = %q, want okf", vr.format)
	}
	_ = next

	wantDir := filepath.Join(tmp, ".carlos", "notes")
	b, err := okf.Load(wantDir, okf.LoadOptions{})
	if err != nil {
		t.Fatalf("okf.Load scaffolded dir: %v", err)
	}
	if b.HasErrors() {
		t.Fatalf("scaffolded bundle has errors: %+v", b.Diagnostics)
	}
	if b.Meta.OKFVersion != "0.3" {
		t.Errorf("okf_version = %q, want 0.3", b.Meta.OKFVersion)
	}
	for _, rel := range []string{"index.md", "log.md", "personal/index.md"} {
		if _, ok := b.DocByPath[rel]; !ok {
			t.Errorf("missing scaffolded file %s", rel)
		}
	}
}

func TestVaultScreen_ExistingObsidianDetectedNonDestructively(t *testing.T) {
	obsDir := t.TempDir()
	if err := os.MkdirAll(filepath.Join(obsDir, ".obsidian"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(obsDir, "note.md"), []byte("# Legacy\n\n[[Other]]\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	m := newVaultModelWithInitial(obsDir)
	view := m.View().Content
	if !strings.Contains(view, "legacy Obsidian") || !strings.Contains(view, "carlos notes migrate") {
		t.Errorf("expected deprecation guidance in View, got:\n%s", view)
	}

	_, cmd := m.Update(tea.KeyPressMsg{Code: tea.KeyEnter})
	if cmd == nil {
		t.Fatal("expected nextScreen cmd")
	}
	vr := cmd().(nextScreenMsg).payload.(vaultResult)
	if vr.format != notes.FormatObsidian {
		t.Errorf("format = %q, want obsidian", vr.format)
	}
	// Must NOT scaffold index.md or log.md inside existing Obsidian vault.
	if _, err := os.Stat(filepath.Join(obsDir, "index.md")); !os.IsNotExist(err) {
		t.Errorf("must not write index.md into existing Obsidian vault")
	}
	if _, err := os.Stat(filepath.Join(obsDir, "log.md")); !os.IsNotExist(err) {
		t.Errorf("must not write log.md into existing Obsidian vault")
	}
}

func TestVaultScreen_ExistingOKFBundleAttachedWithoutOverwriting(t *testing.T) {
	okfDir := t.TempDir()
	customIndex := "---\nokf_version: \"0.3\"\ntitle: \"Existing Knowledge\"\n---\n\n# Existing Knowledge\n"
	if err := os.WriteFile(filepath.Join(okfDir, "index.md"), []byte(customIndex), 0o644); err != nil {
		t.Fatal(err)
	}

	m := newVaultModelWithInitial(okfDir)
	if !strings.Contains(m.View().Content, "existing bundle detected") {
		t.Errorf("expected existing OKF badge, got:\n%s", m.View().Content)
	}
	_, cmd := m.Update(tea.KeyPressMsg{Code: tea.KeyEnter})
	vr := cmd().(nextScreenMsg).payload.(vaultResult)
	if vr.format != notes.FormatOKF {
		t.Errorf("format = %q, want okf", vr.format)
	}
	got, _ := os.ReadFile(filepath.Join(okfDir, "index.md"))
	if string(got) != customIndex {
		t.Errorf("existing OKF index.md was modified:\n%s", got)
	}
}

func TestEnsurePersonalFrame_SeedsSubtreeOnlyForOKF(t *testing.T) {
	okfCfg := &config.Config{
		UserName:        "Boss",
		DefaultProvider: "anthropic",
		Providers: map[string]config.ProviderConfig{
			"anthropic": {APIKey: "sk-test", DefaultModel: "claude-opus-4-7"},
		},
		Vault: config.VaultConfig{
			Path:   "/tmp/notes",
			Format: config.VaultFormatOKF,
		},
	}
	ensurePersonalFrame(okfCfg)
	if len(okfCfg.Frames.List) != 1 || okfCfg.Frames.List[0].VaultSubtree != "personal" {
		t.Errorf("OKF fresh onboard should seed personal VaultSubtree=\"personal\", got %+v", okfCfg.Frames.List)
	}

	obsCfg := &config.Config{
		UserName:        "Boss",
		DefaultProvider: "anthropic",
		Providers: map[string]config.ProviderConfig{
			"anthropic": {APIKey: "sk-test", DefaultModel: "claude-opus-4-7"},
		},
		Vault: config.VaultConfig{
			Path:   "/tmp/obsidian",
			Format: config.VaultFormatObsidian,
		},
	}
	ensurePersonalFrame(obsCfg)
	if len(obsCfg.Frames.List) != 1 || obsCfg.Frames.List[0].VaultSubtree != "" {
		t.Errorf("Obsidian onboard should keep VaultSubtree=\"\", got %+v", obsCfg.Frames.List)
	}
}
