package config

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"testing"

	"github.com/georgebuilds/carlos/internal/frame"
	"github.com/georgebuilds/carlos/internal/mcp"
	"github.com/georgebuilds/carlos/internal/schedule"
)

func richTestConfig() *Config {
	return &Config{
		UserName:        "Boss",
		DefaultProvider: "anthropic",
		Providers: map[string]ProviderConfig{
			"anthropic": {APIKey: "sk-ant", DefaultModel: "claude-opus-4-8"},
		},
		Daemon: DaemonConfig{Enabled: true, UnitPath: "/tmp/unit"},
		Skills: SkillsConfig{Convention: SkillsConventionAgents},
		Schedules: []schedule.Schedule{
			{Name: "daily", Spec: "0 9 * * *", Prompt: "ping"},
		},
		Theme: ThemeConfig{Variant: "dark", Accent: "#ff8800"},
		Vault: VaultConfig{Path: "/tmp/vault", Format: VaultFormatOKF, Exclude: []string{"templates/**"}},
		Gateway: GatewayConfig{
			Enabled: true,
			Ntfy: NtfyGatewayConfig{
				Enabled:     true,
				PriorityMap: map[string]int{"high": 5},
				Headers:     map[string]string{"X-Test": "1"},
			},
			Telegram: TelegramConfig{AllowedChatIDs: []int64{42}},
			Routing: GatewayRouting{
				Notifications: []string{"ntfy"},
				Approvals:     []string{"telegram"},
				Conversations: []string{"ntfy"},
			},
		},
		Frames: frame.Config{
			Default: "personal",
			Active:  "personal",
			List: []frame.Frame{
				{
					Name:             "personal",
					Provider:         "anthropic",
					CwdHints:         []string{"/home/boss"},
					ProviderOverride: map[string]frame.ProviderOverride{"anthropic": {APIKey: "sk-override"}},
					Capabilities: map[string]map[string]any{
						"calendar": {
							"backend": "caldav",
							"tags":    []string{"home"},
							"nested":  map[string]any{"items": []any{"a", "b"}},
							"labels":  map[string]string{"k": "v"},
						},
						"empty": nil,
					},
				},
			},
		},
		Todos: TodosConfig{
			DefaultBackend: "obsidian",
			Backends:       map[string]TodoBackendConfig{"ext": {Type: "rest", BaseURL: "https://example.com"}},
		},
		MCP: mcp.Config{
			Servers: []mcp.ServerConfig{
				{
					Name:    "github",
					Command: "npx",
					Args:    []string{"-y", "server-github"},
					Env:     map[string]string{"TOKEN": "x"},
					Headers: map[string]string{"Authorization": "Bearer x"},
					Frames:  []string{"personal"},
					Tools:   []string{"list_issues"},
				},
			},
		},
		Formatter: FormatterConfig{
			Formatters: map[string]FormatterSpec{
				"gofmt": {Command: []string{"gofmt", "-w"}, Extensions: []string{".go"}},
			},
		},
	}
}

func TestNewStore_DefaultPathAndInitialIsolation(t *testing.T) {
	cfgPath := filepath.Join(t.TempDir(), "config.yaml")
	t.Setenv("CARLOS_CONFIG", cfgPath)

	initial := richTestConfig()
	store := NewStore("", initial)
	if store.Path() != cfgPath {
		t.Fatalf("Path() = %q, want %q", store.Path(), cfgPath)
	}

	// Mutating the caller's initial pointer after NewStore must not affect the store.
	initial.UserName = "Mutated"
	initial.Providers["extra"] = ProviderConfig{APIKey: "evil"}
	initial.Frames.List[0].CwdHints[0] = "/evil"
	initial.MCP.Servers[0].Tools[0] = "evil_tool"

	snap := store.Snapshot()
	if snap.UserName != "Boss" {
		t.Errorf("UserName leaked initial mutation: %q", snap.UserName)
	}
	if _, ok := snap.Providers["extra"]; ok {
		t.Error("Providers leaked initial mutation")
	}
	if snap.Frames.List[0].CwdHints[0] != "/home/boss" {
		t.Errorf("CwdHints leaked initial mutation: %v", snap.Frames.List[0].CwdHints)
	}
	if snap.MCP.Servers[0].Tools[0] != "list_issues" {
		t.Errorf("MCP Tools leaked initial mutation: %v", snap.MCP.Servers[0].Tools)
	}

	// Nil initial produces a usable non-nil Snapshot.
	emptyStore := NewStore(cfgPath, nil)
	if emptySnap := emptyStore.Snapshot(); emptySnap == nil || emptySnap.UserName != "" {
		t.Errorf("nil initial snapshot = %+v", emptySnap)
	}
}

func TestStore_SnapshotIsolation(t *testing.T) {
	cfgPath := filepath.Join(t.TempDir(), "config.yaml")
	store := NewStore(cfgPath, richTestConfig())

	snap := store.Snapshot()
	snap.UserName = "Hacked"
	snap.Providers["anthropic"] = ProviderConfig{APIKey: "hacked"}
	snap.Schedules[0].Name = "hacked"
	snap.Vault.Exclude[0] = "hacked"
	snap.Gateway.Ntfy.PriorityMap["high"] = 99
	snap.Gateway.Ntfy.Headers["X-Test"] = "99"
	snap.Gateway.Telegram.AllowedChatIDs[0] = 999
	snap.Gateway.Routing.Notifications[0] = "hacked"
	snap.Frames.List[0].ProviderOverride["anthropic"] = frame.ProviderOverride{APIKey: "hacked"}
	snap.Frames.List[0].CwdHints[0] = "/hacked"
	snap.Frames.List[0].Capabilities["calendar"]["tags"].([]string)[0] = "hacked"
	snap.Frames.List[0].Capabilities["calendar"]["nested"].(map[string]any)["items"].([]any)[0] = "hacked"
	snap.Frames.List[0].Capabilities["calendar"]["labels"].(map[string]string)["k"] = "hacked"
	snap.Todos.Backends["ext"] = TodoBackendConfig{Type: "rest", BaseURL: "https://hacked"}
	snap.MCP.Servers[0].Args[0] = "hacked"
	snap.MCP.Servers[0].Env["TOKEN"] = "hacked"
	snap.MCP.Servers[0].Headers["Authorization"] = "hacked"
	snap.MCP.Servers[0].Frames[0] = "hacked"
	snap.MCP.Servers[0].Tools[0] = "hacked"
	snap.Formatter.Formatters["gofmt"].Command[0] = "hacked"
	snap.Formatter.Formatters["gofmt"].Extensions[0] = ".evil"

	clean := store.Snapshot()
	if clean.UserName != "Boss" ||
		clean.Providers["anthropic"].APIKey != "sk-ant" ||
		clean.Schedules[0].Name != "daily" ||
		clean.Vault.Exclude[0] != "templates/**" ||
		clean.Gateway.Ntfy.PriorityMap["high"] != 5 ||
		clean.Gateway.Ntfy.Headers["X-Test"] != "1" ||
		clean.Gateway.Telegram.AllowedChatIDs[0] != 42 ||
		clean.Gateway.Routing.Notifications[0] != "ntfy" ||
		clean.Frames.List[0].ProviderOverride["anthropic"].APIKey != "sk-override" ||
		clean.Frames.List[0].CwdHints[0] != "/home/boss" ||
		clean.Frames.List[0].Capabilities["calendar"]["tags"].([]string)[0] != "home" ||
		clean.Frames.List[0].Capabilities["calendar"]["nested"].(map[string]any)["items"].([]any)[0] != "a" ||
		clean.Frames.List[0].Capabilities["calendar"]["labels"].(map[string]string)["k"] != "v" ||
		clean.Todos.Backends["ext"].BaseURL != "https://example.com" ||
		clean.MCP.Servers[0].Args[0] != "-y" ||
		clean.MCP.Servers[0].Env["TOKEN"] != "x" ||
		clean.MCP.Servers[0].Headers["Authorization"] != "Bearer x" ||
		clean.MCP.Servers[0].Frames[0] != "personal" ||
		clean.MCP.Servers[0].Tools[0] != "list_issues" ||
		clean.Formatter.Formatters["gofmt"].Command[0] != "gofmt" ||
		clean.Formatter.Formatters["gofmt"].Extensions[0] != ".go" {
		t.Fatalf("Snapshot mutation leaked into Store: %+v", clean)
	}

	if (*Config)(nil).Clone() != nil {
		t.Error("nil Config.Clone should return nil")
	}
	var nilCfgStore Store
	if snap := nilCfgStore.Snapshot(); snap == nil {
		t.Error("Store with nil cfg should still return non-nil Snapshot")
	}
}

func TestOpenStore_AndReload(t *testing.T) {
	cfgPath := filepath.Join(t.TempDir(), "config.yaml")
	t.Setenv("CARLOS_CONFIG", cfgPath)

	if _, err := OpenStore(""); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("OpenStore on missing file = %v, want os.ErrNotExist", err)
	}

	seed := richTestConfig()
	if err := Save(cfgPath, seed); err != nil {
		t.Fatalf("Save: %v", err)
	}

	store, err := OpenStore("")
	if err != nil {
		t.Fatalf("OpenStore: %v", err)
	}
	if store.Snapshot().UserName != "Boss" {
		t.Fatalf("UserName = %q, want Boss", store.Snapshot().UserName)
	}

	// Out-of-process edit on disk is picked up by Reload.
	seed.UserName = "OutOfProcess"
	if err := Save(cfgPath, seed); err != nil {
		t.Fatalf("Save: %v", err)
	}
	reloaded, err := store.Reload()
	if err != nil {
		t.Fatalf("Reload: %v", err)
	}
	if reloaded.UserName != "OutOfProcess" || store.Snapshot().UserName != "OutOfProcess" {
		t.Errorf("Reload did not refresh store: reloaded=%q snap=%q", reloaded.UserName, store.Snapshot().UserName)
	}

	// Corrupt YAML leaves cached snapshot intact on Reload.
	if err := os.WriteFile(cfgPath, []byte("frames:\n  list:\n    - name: INVALID!\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := store.Reload(); err == nil {
		t.Fatal("expected Reload error on invalid frame name")
	}
	if store.Snapshot().UserName != "OutOfProcess" {
		t.Error("failed Reload must not clobber cached snapshot")
	}
}

func TestStore_UpdateRollbackAndErrors(t *testing.T) {
	cfgPath := filepath.Join(t.TempDir(), "config.yaml")
	seed := richTestConfig()
	if err := Save(cfgPath, seed); err != nil {
		t.Fatal(err)
	}
	store := NewStore(cfgPath, seed)

	if _, err := store.Update(nil); err == nil {
		t.Fatal("nil fn should error")
	}

	boom := errors.New("boom")
	if _, err := store.Update(func(c *Config) error {
		c.UserName = "ShouldRollBack"
		return boom
	}); !errors.Is(err, boom) {
		t.Fatalf("Update err = %v, want boom", err)
	}

	if got := store.Snapshot().UserName; got != "Boss" {
		t.Errorf("in-memory snapshot mutated on rollback: %q", got)
	}
	onDisk, err := Load(cfgPath)
	if err != nil {
		t.Fatal(err)
	}
	if onDisk.UserName != "Boss" {
		t.Errorf("on-disk config mutated on rollback: %q", onDisk.UserName)
	}

	// Save failure leaves cached snapshot intact.
	blocker := filepath.Join(t.TempDir(), "blocker")
	if err := os.WriteFile(blocker, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	badStore := NewStore(filepath.Join(blocker, "config.yaml"), richTestConfig())
	if _, err := badStore.Update(func(c *Config) error {
		c.UserName = "ShouldNotStick"
		return nil
	}); err == nil {
		t.Fatal("expected Save error when parent path is a file")
	}
	if badStore.Snapshot().UserName != "Boss" {
		t.Errorf("snapshot mutated despite Save error: %q", badStore.Snapshot().UserName)
	}

	// Corrupt YAML on disk refuses to overwrite.
	if err := os.WriteFile(cfgPath, []byte("vault:\n  format: invalid\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := store.Update(func(c *Config) error {
		c.UserName = "OverwriteCorrupt"
		return nil
	}); err == nil {
		t.Fatal("expected Load error on invalid vault format")
	}
}

func TestStore_UpdateMissingFileAndPreservesOutOfProcessEdits(t *testing.T) {
	dir := t.TempDir()
	cfgPath := filepath.Join(dir, "config.yaml")

	// Missing file on disk: Update initializes from Store's initial config.
	initial := &Config{
		UserName:        "Boss",
		DefaultProvider: "anthropic",
		Providers: map[string]ProviderConfig{
			"anthropic": {APIKey: "sk-ant"},
		},
	}
	store := NewStore(cfgPath, initial)
	updated, err := store.Update(func(c *Config) error {
		c.Theme.Variant = "light"
		return nil
	})
	if err != nil {
		t.Fatalf("Update on missing file: %v", err)
	}
	if updated.UserName != "Boss" || updated.Theme.Variant != "light" {
		t.Errorf("unexpected updated config: %+v", updated)
	}

	// Missing file + nil s.cfg edge case.
	barePath := filepath.Join(dir, "bare.yaml")
	bareStore := &Store{path: barePath}
	if _, err := bareStore.Update(func(c *Config) error {
		c.UserName = "FromScratch"
		return nil
	}); err != nil {
		t.Fatalf("Update on bare Store: %v", err)
	}
	if loaded, err := Load(barePath); err != nil || loaded.UserName != "FromScratch" {
		t.Fatalf("bare Store Load = (%+v, %v)", loaded, err)
	}

	// Out-of-process edit adds a schedule and an MCP server; Store.Update
	// reloads from disk under lock and preserves them when editing UserName.
	diskCfg, err := Load(cfgPath)
	if err != nil {
		t.Fatal(err)
	}
	diskCfg.Schedules = append(diskCfg.Schedules, schedule.Schedule{Name: "ext-sched", Spec: "0 8 * * *", Prompt: "hi"})
	diskCfg.MCP.Servers = append(diskCfg.MCP.Servers, mcp.ServerConfig{Name: "ext-mcp", Command: "npx"})
	if err := Save(cfgPath, diskCfg); err != nil {
		t.Fatal(err)
	}

	after, err := store.Update(func(c *Config) error {
		c.UserName = "George"
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if after.UserName != "George" || len(after.Schedules) != 1 || len(after.MCP.Servers) != 1 {
		t.Fatalf("out-of-process edits were clobbered: %+v", after)
	}
	reloaded, err := Load(cfgPath)
	if err != nil {
		t.Fatal(err)
	}
	if reloaded.UserName != "George" || reloaded.Theme.Variant != "light" ||
		len(reloaded.Schedules) != 1 || reloaded.Schedules[0].Name != "ext-sched" ||
		len(reloaded.MCP.Servers) != 1 || reloaded.MCP.Servers[0].Name != "ext-mcp" {
		t.Fatalf("on-disk config lost unrelated fields: %+v", reloaded)
	}
}

func TestStore_ConcurrentUpdatesRace(t *testing.T) {
	cfgPath := filepath.Join(t.TempDir(), "config.yaml")
	seed := &Config{
		UserName: "Boss",
		Providers: map[string]ProviderConfig{
			"anthropic": {APIKey: "sk-ant"},
		},
	}
	if err := Save(cfgPath, seed); err != nil {
		t.Fatal(err)
	}
	store := NewStore(cfgPath, seed)

	const workers = 16
	var wg sync.WaitGroup
	errs := make(chan error, workers)
	for i := range workers {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			name := fmt.Sprintf("sched-%02d", idx)
			if _, err := store.Update(func(c *Config) error {
				c.Schedules = append(c.Schedules, schedule.Schedule{
					Name:   name,
					Spec:   "0 9 * * *",
					Prompt: "check " + name,
				})
				return nil
			}); err != nil {
				errs <- err
				return
			}
			_ = store.Snapshot()
		}(i)
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Fatalf("concurrent Update failed: %v", err)
	}

	final, err := Load(cfgPath)
	if err != nil {
		t.Fatal(err)
	}
	if len(final.Schedules) != workers {
		t.Fatalf("lost updates: got %d schedules, want %d", len(final.Schedules), workers)
	}
	if len(store.Snapshot().Schedules) != workers {
		t.Fatalf("snapshot out of sync: got %d schedules, want %d", len(store.Snapshot().Schedules), workers)
	}
}
