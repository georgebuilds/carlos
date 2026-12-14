package config

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestLoad_VaultFormatAndTodosPathRoundTrip(t *testing.T) {
	dir := t.TempDir()
	cfgPath := filepath.Join(dir, "config.yaml")

	in := &Config{
		UserName: "Boss",
		Vault: VaultConfig{
			Path:   filepath.Join(dir, "notes"),
			Format: VaultFormatOKF,
		},
		Todos: TodosConfig{
			Path:  filepath.Join(dir, "todos"),
			Inbox: "inbox.md",
		},
	}
	if err := Save(cfgPath, in); err != nil {
		t.Fatalf("Save: %v", err)
	}
	got, err := Load(cfgPath)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if got.Vault.Format != VaultFormatOKF {
		t.Errorf("Vault.Format = %q, want %q", got.Vault.Format, VaultFormatOKF)
	}
	if got.Todos.Path != in.Todos.Path {
		t.Errorf("Todos.Path = %q, want %q", got.Todos.Path, in.Todos.Path)
	}
}

func TestLoad_InvalidVaultFormatFailsLoudly(t *testing.T) {
	dir := t.TempDir()
	cfgPath := filepath.Join(dir, "config.yaml")
	raw := "user_name: Boss\nvault:\n  path: /tmp/notes\n  format: notion\n"
	if err := os.WriteFile(cfgPath, []byte(raw), 0o600); err != nil {
		t.Fatal(err)
	}
	_, err := Load(cfgPath)
	if err == nil {
		t.Fatal("expected invalid vault.format to fail Load")
	}
	if !strings.Contains(err.Error(), "vault.format") {
		t.Errorf("expected error mentioning vault.format, got %v", err)
	}
}

func TestLoad_OmittingVaultFormatRoundTripsEmpty(t *testing.T) {
	dir := t.TempDir()
	cfgPath := filepath.Join(dir, "config.yaml")
	raw := "user_name: Boss\nvault:\n  path: /tmp/legacy\n"
	if err := os.WriteFile(cfgPath, []byte(raw), 0o600); err != nil {
		t.Fatal(err)
	}
	got, err := Load(cfgPath)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if got.Vault.Format != "" {
		t.Errorf("Vault.Format = %q, want empty for auto-detect", got.Vault.Format)
	}
}

func TestDefaultTodosAndMigrationsDirFollowConfigPath(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("CARLOS_CONFIG", filepath.Join(dir, "config.yaml"))

	if got, want := DefaultTodosDir(), filepath.Join(dir, "todos"); got != want {
		t.Errorf("DefaultTodosDir = %q, want %q", got, want)
	}
	if got, want := DefaultMigrationsDir(), filepath.Join(dir, "migrations"); got != want {
		t.Errorf("DefaultMigrationsDir = %q, want %q", got, want)
	}
}
