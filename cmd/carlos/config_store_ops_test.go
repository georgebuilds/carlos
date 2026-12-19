package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	tea "github.com/charmbracelet/bubbletea"

	"github.com/georgebuilds/carlos/internal/agent"
	"github.com/georgebuilds/carlos/internal/config"
	"github.com/georgebuilds/carlos/internal/frame"
	"github.com/georgebuilds/carlos/internal/mcp"
	"github.com/georgebuilds/carlos/internal/tools"
	"github.com/georgebuilds/carlos/internal/tui/chat"
)

func seedRuntimeStore(t *testing.T) (*config.Store, string, *config.Config) {
	t.Helper()
	path := filepath.Join(t.TempDir(), "config.yaml")
	cfg := &config.Config{
		UserName:        "Boss",
		DefaultProvider: "anthropic",
		Providers: map[string]config.ProviderConfig{
			"anthropic":  {APIKey: "sk-ant", DefaultModel: "claude-opus-4-8"},
			"openrouter": {APIKey: "sk-or", DefaultModel: "google/gemini-3.5-flash"},
		},
		Frames: frame.Config{
			Default: "personal",
			Active:  "personal",
			List: []frame.Frame{
				{Name: "personal", Provider: "anthropic"},
				{Name: "work", Provider: "openrouter", Model: "anthropic/claude-opus-4-8"},
			},
		},
		MCP: mcp.Config{
			Servers: []mcp.ServerConfig{
				{Name: "digitalocean", Command: "npx", Tools: []string{"droplet_list", "database_create"}},
			},
		},
	}
	if err := config.Save(path, cfg); err != nil {
		t.Fatalf("seed config: %v", err)
	}
	return config.NewStore(path, cfg), path, cfg
}

func typeKeys(m *chat.Model, text string) {
	for _, r := range text {
		if r == ' ' {
			_, _ = m.Update(tea.KeyMsg{Type: tea.KeySpace, Runes: []rune{' '}})
			continue
		}
		_, _ = m.Update(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune{r}})
	}
}

func pressKey(m *chat.Model, k tea.KeyType) tea.Cmd {
	_, cmd := m.Update(tea.KeyMsg{Type: k})
	return cmd
}

func submitChatLine(t *testing.T, m *chat.Model, line string) {
	t.Helper()
	typeKeys(m, line)
	cmd := pressKey(m, tea.KeyEnter)
	if cmd != nil {
		if msg := cmd(); msg != nil {
			_, _ = m.Update(msg)
		}
	}
}

func TestConfigStoreOps_PreservesChatEditsAcrossRuntimeMutations(t *testing.T) {
	store, path, _ := seedRuntimeStore(t)

	reg := tools.NewEmptyRegistry()
	for _, n := range []string{"read", "digitalocean__droplet_list", "digitalocean__database_create"} {
		reg.Register(ftool{n})
	}
	avail := newMCPAvailability(store.Snapshot().MCP)
	reapproved := false
	mm := &mcpManager{
		store:     store,
		reg:       reg,
		connected: map[string]bool{"digitalocean": true},
		avail:     avail,
		dispatch:  func() (string, string) { return "anthropic", "claude-opus-4-8" },
		reapprove: func() { reapproved = true },
	}

	log, err := agent.OpenSQLiteEventLog(filepath.Join(t.TempDir(), "state.db"))
	if err != nil {
		t.Fatalf("open event log: %v", err)
	}
	t.Cleanup(func() { _ = log.Close() })

	m := chat.New(log, "agent-1", chat.NewMemTextSource(),
		chat.WithConfigStore(store),
		chat.WithMCPManager(mm),
		chat.WithFrame(chat.FrameUI{
			Active:    "personal",
			Available: []string{"personal", "work"},
		}),
	)
	_, _ = m.Update(tea.WindowSizeMsg{Width: 120, Height: 40})

	// 1. User opens /config overlay, edits "your name" ("Boss" -> "George"), and closes with Esc.
	submitChatLine(t, m, "/config")
	if !strings.Contains(m.View(), "settings") {
		t.Fatalf("expected /config overlay to open, view:\n%s", m.View())
	}
	_ = pressKey(m, tea.KeyEnter) // start editing first focusable row ("name")
	for range 10 {
		_ = pressKey(m, tea.KeyBackspace)
	}
	typeKeys(m, "George")
	_ = pressKey(m, tea.KeyEnter) // commit name edit via ConfigStore
	_ = pressKey(m, tea.KeyEsc)   // close /config overlay

	// 2. User runs /schedule add and /mcp add through the chat TUI.
	submitChatLine(t, m, `/schedule add "every weekday at 9am" review open prs`)
	submitChatLine(t, m, `/mcp add docs --http https://example.com/mcp`)

	// 3. Subsequent runtime_tui.go mutations (SwitchActive, SwitchMode, AddFrame,
	// swapModel, and mcpManager) must preserve all chat-side edits.
	if _, err := switchActiveFrameInStore(store, "work"); err != nil {
		t.Fatalf("switchActiveFrameInStore: %v", err)
	}
	if _, err := switchFrameModeInStore(store, "work", frame.ModeOrchestrator); err != nil {
		t.Fatalf("switchFrameModeInStore: %v", err)
	}
	if _, err := addFrameInStore(store, frame.Frame{Name: "research", Mode: frame.ModeTight}); err != nil {
		t.Fatalf("addFrameInStore: %v", err)
	}
	if _, err := persistModelChoiceInStore(store, "anthropic", "claude-sonnet-4-6"); err != nil {
		t.Fatalf("persistModelChoiceInStore: %v", err)
	}
	if err := mm.SetAllow("digitalocean", []string{"droplet_list"}); err != nil {
		t.Fatalf("mm.SetAllow: %v", err)
	}
	if err := mm.SetAutoApprove("digitalocean", true); err != nil {
		t.Fatalf("mm.SetAutoApprove: %v", err)
	}
	if !reapproved {
		t.Error("expected reapprove callback after SetAutoApprove")
	}

	// 4. Reload from disk and assert every single edit survived.
	got, err := config.Load(path)
	if err != nil {
		t.Fatal(err)
	}
	if got.UserName != "George" {
		t.Errorf("/config UserName clobbered: got %q, want George", got.UserName)
	}
	if len(got.Schedules) != 1 || got.Schedules[0].Spec != "0 9 * * 1-5" {
		t.Errorf("/schedule edit clobbered: %+v", got.Schedules)
	}
	if got.MCP.Find("docs") == nil {
		t.Errorf("/mcp add server clobbered: %+v", got.MCP.Servers)
	}
	if got.Frames.Active != "work" {
		t.Errorf("SwitchActive lost: got %q, want work", got.Frames.Active)
	}
	if wf := got.Frames.Find("work"); wf == nil || wf.Mode != frame.ModeOrchestrator || wf.Provider != "anthropic" || wf.Model != "claude-sonnet-4-6" {
		t.Errorf("SwitchMode/swapModel lost on work frame: %+v", wf)
	}
	if rf := got.Frames.Find("research"); rf == nil || rf.Mode != frame.ModeTight {
		t.Errorf("AddFrame lost: %+v", rf)
	}
	if dof := got.MCP.Find("digitalocean"); dof == nil || !dof.AutoApprove || strings.Join(dof.Tools, ",") != "droplet_list" {
		t.Errorf("mcpManager edits lost: %+v", dof)
	}
	if avail.ToolExposed("digitalocean__database_create") {
		t.Error("live availability did not update on SetAllow")
	}
	if servers := mm.Servers(); len(servers) != 2 {
		t.Errorf("mm.Servers() len = %d, want 2 (digitalocean + docs)", len(servers))
	}
	if model, _, exposed := mm.CapStatus(); model != "claude-opus-4-8" || exposed != 2 {
		t.Errorf("CapStatus = (%q, %d), want (claude-opus-4-8, 2)", model, exposed)
	}
}

func TestConfigStoreOps_ErrorPaths(t *testing.T) {
	store, _, _ := seedRuntimeStore(t)

	if _, err := switchActiveFrameInStore(store, "ghost"); err == nil {
		t.Error("expected error for unknown frame")
	}
	if _, err := switchFrameModeInStore(store, "ghost", frame.ModeSolo); err == nil {
		t.Error("expected error for vanished active frame")
	}
	if _, err := addFrameInStore(store, frame.Frame{Name: "personal"}); err == nil {
		t.Error("expected error for duplicate frame")
	}

	reg := tools.NewEmptyRegistry()
	mm := &mcpManager{store: store, reg: reg}
	if err := mm.SetAllow("ghost", []string{"x"}); err == nil {
		t.Error("expected error for unknown server in SetAllow")
	}
	if err := mm.SetAutoApprove("ghost", true); err == nil {
		t.Error("expected error for unknown server in SetAutoApprove")
	}

	// Store save failure surfaces cleanly.
	blocker := filepath.Join(t.TempDir(), "blocker")
	_ = os.WriteFile(blocker, []byte("x"), 0o600)
	badStore := config.NewStore(filepath.Join(blocker, "config.yaml"), store.Snapshot())
	mmBad := &mcpManager{store: badStore, reg: reg}
	if err := mmBad.SetAllow("digitalocean", []string{"droplet_list"}); err == nil {
		t.Error("expected save error in SetAllow")
	}
	if err := mmBad.SetAutoApprove("digitalocean", true); err == nil {
		t.Error("expected save error in SetAutoApprove")
	}
}
