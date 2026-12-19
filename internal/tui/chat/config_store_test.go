package chat

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/georgebuilds/carlos/internal/config"
)

func newTestChatWithStore(t *testing.T, cfg *config.Config) (*Model, *config.Store, string) {
	t.Helper()
	path := filepath.Join(t.TempDir(), "config.yaml")
	if cfg != nil {
		if err := config.Save(path, cfg); err != nil {
			t.Fatalf("seed config: %v", err)
		}
	}
	store := config.NewStore(path, cfg)
	m := New(openTempLog(t), "test-agent", NewMemTextSource(),
		WithConfigStore(store),
		WithFrame(FrameUI{
			Active:    "work",
			Available: []string{"personal", "work"},
		}),
	)
	return m, store, path
}

func TestWithConfigStore_ConfigOverlayEdits(t *testing.T) {
	m, store, path := newTestChatWithStore(t, cfgWithFrames())

	if cmd := m.openConfig(); cmd != nil {
		t.Fatalf("openConfig returned unexpected cmd: %v", cmd())
	}
	if !m.configOv.active || m.configOv.cfg == nil {
		t.Fatal("openConfig did not open overlay")
	}

	_ = m.applyText("name", "George")
	_ = m.applyText("accent", "#112233")
	_ = m.applyText("vault", "/tmp/myvault")
	_ = m.applyEnum("skills", config.SkillsConventionClaude)
	_ = m.applyEnum("theme", "light")
	_ = m.applyEnum("default_provider", "openrouter")
	_ = m.applyEnum("default_provider", inheritLabel)
	_ = m.applyEnum("default_provider", "openrouter")
	_ = m.applyEnum("frame_provider", "anthropic")
	_ = m.applyText("frame_model", "claude-sonnet-4-6")
	_ = m.applyText("frame_override_key", "sk-work-override")
	_ = m.applyText("new_provider_name", "ollama")
	_ = m.applyText("pantry:ollama:baseurl", "http://localhost:11434")

	got, err := config.Load(path)
	if err != nil {
		t.Fatal(err)
	}
	if got.UserName != "George" ||
		got.Theme.Accent != "#112233" ||
		got.Vault.Path != "/tmp/myvault" ||
		got.Skills.Convention != config.SkillsConventionClaude ||
		got.Theme.Variant != "light" ||
		got.DefaultProvider != "openrouter" ||
		got.Frames.Find("work").Provider != "anthropic" ||
		got.Frames.Find("work").Model != "claude-sonnet-4-6" ||
		got.Frames.Find("work").ProviderOverride["anthropic"].APIKey != "sk-work-override" ||
		got.Providers["ollama"].BaseURL != "http://localhost:11434" {
		t.Fatalf("config overlay edits not persisted through store: %+v", got)
	}
	if snap := store.Snapshot(); snap.UserName != "George" || snap.Vault.Path != "/tmp/myvault" {
		t.Errorf("store snapshot out of sync: %+v", snap)
	}
	if m.configOv.cfg.UserName != "George" {
		t.Errorf("m.configOv.cfg not refreshed from store: %q", m.configOv.cfg.UserName)
	}
}

func TestWithConfigStore_ConfigOverlayErrorPaths(t *testing.T) {
	// openConfig on missing file fails cleanly.
	absentPath := filepath.Join(t.TempDir(), "absent.yaml")
	absentStore := config.NewStore(absentPath, nil)
	m := New(openTempLog(t), "test-agent", NewMemTextSource(), WithConfigStore(absentStore))
	if cmd := m.openConfig(); cmd == nil {
		t.Fatal("expected warning status cmd when store file does not exist")
	}

	// commitConfigEdit error with store: unknown frame returns error in configErr.
	m2, _, _ := newTestChatWithStore(t, cfgWithFrames())
	m2.configOv.frame = "ghost"
	_ = m2.applyText("frame_model", "x")
	if m2.configOv.err == "" {
		t.Error("expected configOv.err when updating missing frame via store")
	}

	// commitConfigEdit with nil configOv.cfg in fallback (store==nil) mode.
	m3 := &Model{}
	if m3.commitConfigEdit(func(*config.Config) error { return nil }) {
		t.Error("expected commitConfigEdit to fail when both store and configOv.cfg are nil")
	}
	if m3.configOv.err == "" {
		t.Error("expected configOv.err when configOv.cfg is nil")
	}

	// Store save failure surfaces across enum and text edits.
	blocker := filepath.Join(t.TempDir(), "blocker")
	_ = os.WriteFile(blocker, []byte("x"), 0o600)
	badStore := config.NewStore(filepath.Join(blocker, "config.yaml"), cfgWithFrames())
	m4 := New(openTempLog(t), "bad4", NewMemTextSource(), WithConfigStore(badStore))
	_ = m4.applyEnum("skills", config.SkillsConventionClaude)
	_ = m4.applyEnum("theme", "dark")
	_ = m4.applyEnum("default_provider", "openrouter")
	_ = m4.applyText("accent", "#000000")
	if m4.configOv.err == "" {
		t.Error("expected configOv.err on save failure")
	}

	// Fallback updateConfigWithStore(nil, ...) load failure when CARLOS_CONFIG is absent.
	t.Setenv("CARLOS_CONFIG", absentPath)
	if _, err := updateConfigWithStore(nil, func(*config.Config) error { return nil }); err == nil {
		t.Error("expected load error from updateConfigWithStore on absent config")
	}
}

func TestWithConfigStore_ScheduleAndMCPSlashes(t *testing.T) {
	m, store, path := newTestChatWithStore(t, cfgWithFrames())

	// /schedule add, list, rm, and error paths through store.
	if got := m.handleScheduleSlash(`add "every weekday at 9am" check inbox`); !strings.Contains(got, "added") {
		t.Fatalf("schedule add = %q", got)
	}
	if got := m.handleScheduleSlash("list"); !strings.Contains(got, "0 9 * * 1-5") {
		t.Fatalf("schedule list = %q", got)
	}
	if got := m.handleScheduleSlash("rm missing-name"); !strings.Contains(got, "no schedule named") {
		t.Fatalf("schedule rm missing = %q", got)
	}
	schedName := store.Snapshot().Schedules[0].Name
	if got := m.handleScheduleSlash("rm " + schedName); !strings.Contains(got, "removed") {
		t.Fatalf("schedule rm = %q", got)
	}
	if got := m.handleScheduleSlash(`add "blursday at 9am" bad`); !strings.Contains(got, "schedule add:") {
		t.Fatalf("expected schedule add error, got %q", got)
	}

	// /mcp add, duplicate, list, remove, missing through store.
	msg := m.mcpSlash("add github npx -y server-github")().(statusMsg)
	if msg.kind != statusInfo {
		t.Fatalf("mcp add: kind=%v text=%q", msg.kind, msg.text)
	}
	dup := m.mcpSlash("add github npx -y server-github")().(statusMsg)
	if dup.kind != statusWarn || !strings.Contains(dup.text, "already exists") {
		t.Fatalf("mcp duplicate: kind=%v text=%q", dup.kind, dup.text)
	}
	listMsg := m.mcpSlash("list")().(statusMsg)
	if listMsg.kind != statusInfo || !strings.Contains(listMsg.text, "1 configured") {
		t.Fatalf("mcp list: kind=%v text=%q", listMsg.kind, listMsg.text)
	}
	rmMissing := m.mcpSlash("remove nope")().(statusMsg)
	if rmMissing.kind != statusWarn || !strings.Contains(rmMissing.text, "no server") {
		t.Fatalf("mcp remove missing: kind=%v text=%q", rmMissing.kind, rmMissing.text)
	}
	rmOK := m.mcpSlash("remove github")().(statusMsg)
	if rmOK.kind != statusInfo {
		t.Fatalf("mcp remove: kind=%v text=%q", rmOK.kind, rmOK.text)
	}

	// /model status line through store.
	if line := m.modelStatusLine(); !strings.Contains(line, "anthropic=claude-opus-4-8") {
		t.Errorf("modelStatusLine through store = %q", line)
	}

	// Verify store and disk agree.
	onDisk, err := config.Load(path)
	if err != nil {
		t.Fatal(err)
	}
	if len(onDisk.Schedules) != 0 || len(onDisk.MCP.Servers) != 0 {
		t.Errorf("expected empty schedules and mcp after rm, got %+v", onDisk)
	}

	// Error paths when store points at an unreadable/missing file.
	blocker := filepath.Join(t.TempDir(), "blocker")
	_ = os.WriteFile(blocker, []byte("x"), 0o600)
	badStore := config.NewStore(filepath.Join(blocker, "config.yaml"), cfgWithFrames())
	mBad := New(openTempLog(t), "bad", NewMemTextSource(), WithConfigStore(badStore))
	if got := mBad.handleScheduleSlash("list"); !strings.Contains(got, "load config") {
		t.Errorf("bad store schedule list = %q", got)
	}
	if got := mBad.handleScheduleSlash(`add "daily at 8am" test`); !strings.Contains(got, "schedule add:") {
		t.Errorf("bad store schedule add = %q", got)
	}
	if got := mBad.handleScheduleSlash("rm foo"); !strings.Contains(got, "schedule rm:") {
		t.Errorf("bad store schedule rm = %q", got)
	}
	if msg := mBad.mcpAdd("github npx x")().(statusMsg); msg.kind != statusWarn || !strings.Contains(msg.text, "mcp add:") {
		t.Errorf("bad store mcpAdd = %+v", msg)
	}
	if msg := mBad.mcpRemove("github")().(statusMsg); msg.kind != statusWarn || !strings.Contains(msg.text, "mcp remove:") {
		t.Errorf("bad store mcpRemove = %+v", msg)
	}
}

func TestWithConfigStore_PreservesEditsAcrossOverlays(t *testing.T) {
	m, store, path := newTestChatWithStore(t, cfgWithFrames())

	// 1. Open /config and edit UserName while overlay stays open with its snapshot.
	if cmd := m.openConfig(); cmd != nil {
		t.Fatalf("openConfig: %v", cmd())
	}
	_ = m.applyText("name", "Alice")

	// 2. While /config was open, add a schedule and an MCP server via slash commands.
	if got := m.handleScheduleSlash(`add "every weekday at 9am" review prs`); !strings.Contains(got, "added") {
		t.Fatalf("schedule add failed: %q", got)
	}
	if msg := m.mcpSlash("add docs --http https://example.com/mcp")().(statusMsg); msg.kind != statusInfo {
		t.Fatalf("mcp add failed: %+v", msg)
	}

	// 3. Edit /config again! Without ConfigStore, m.configCfg would clobber the
	// schedule and MCP server added in step 2.
	_ = m.applyText("vault", "/tmp/knowledge")

	onDisk, err := config.Load(path)
	if err != nil {
		t.Fatal(err)
	}
	if onDisk.UserName != "Alice" || onDisk.Vault.Path != "/tmp/knowledge" {
		t.Fatalf("/config edits lost: %+v", onDisk)
	}
	if len(onDisk.Schedules) != 1 || onDisk.Schedules[0].Spec != "0 9 * * 1-5" {
		t.Fatalf("/schedule edit clobbered by /config: %+v", onDisk.Schedules)
	}
	if len(onDisk.MCP.Servers) != 1 || onDisk.MCP.Servers[0].Name != "docs" {
		t.Fatalf("/mcp add edit clobbered by /config: %+v", onDisk.MCP.Servers)
	}
	if snap := store.Snapshot(); len(snap.Schedules) != 1 || len(snap.MCP.Servers) != 1 || snap.Vault.Path != "/tmp/knowledge" {
		t.Fatalf("store snapshot missed edits: %+v", snap)
	}
}
