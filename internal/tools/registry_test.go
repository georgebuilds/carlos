package tools

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"testing"

	"github.com/georgebuilds/carlos/internal/config"
	"github.com/georgebuilds/carlos/internal/frame"
	"github.com/georgebuilds/carlos/internal/skills"
)

func TestRegistry_DefaultPopulated(t *testing.T) {
	r := NewRegistry(RegistryConfig{})
	want := []string{
		"bash", "read", "write", "edit", "grep", "glob",
		"git_status", "git_diff", "git_log", "git_blame", "git_show",
	}
	for _, name := range want {
		if _, ok := r.Get(name); !ok {
			t.Errorf("default registry missing tool %q", name)
		}
	}
}

func TestRegistry_AllSortedByName(t *testing.T) {
	r := NewRegistry(RegistryConfig{})
	all := r.All()
	names := make([]string, len(all))
	for i, tl := range all {
		names[i] = tl.Name()
	}
	if !sort.StringsAreSorted(names) {
		t.Errorf("All() must be sorted by name; got %v", names)
	}
}

func TestRegistry_AllSchemasValidJSON(t *testing.T) {
	r := NewRegistry(RegistryConfig{})
	for _, tl := range r.All() {
		var v any
		if err := json.Unmarshal(tl.Schema(), &v); err != nil {
			t.Errorf("%s: schema is not valid JSON: %v", tl.Name(), err)
		}
		if tl.Description() == "" {
			t.Errorf("%s: empty description", tl.Name())
		}
	}
}

type fakeBGShell struct{}

func (fakeBGShell) StartBackground(context.Context, string, string) (string, error) {
	return "bg-1", nil
}
func (fakeBGShell) Output(string) ([]byte, string, int, bool, error) {
	return nil, "running", 0, false, nil
}
func (fakeBGShell) Kill(string) error { return nil }

type customStubTool struct{ name string }

func (c customStubTool) Name() string        { return c.name }
func (c customStubTool) Description() string { return "stub" }
func (c customStubTool) Schema() []byte      { return []byte(`{"type":"object"}`) }
func (c customStubTool) Execute(context.Context, []byte) ([]byte, error) {
	return []byte(`{}`), nil
}

func TestNewRegistry_FullConfigAndNilGuards(t *testing.T) {
	var nilReg *Registry
	nilReg.Register(customStubTool{name: "x"})
	if _, ok := nilReg.Get("x"); ok {
		t.Fatal("nil Register/Get should be no-op")
	}
	if all := nilReg.All(); all != nil {
		t.Fatalf("nil All() = %v, want nil", all)
	}
	if cloned := nilReg.Clone(); cloned == nil || len(cloned.All()) != 0 {
		t.Fatalf("nil Clone() = %v, want empty non-nil registry", cloned)
	}
	if sub := nilReg.Subset([]string{"read"}); sub == nil || len(sub.All()) != 0 {
		t.Fatalf("nil Subset() = %v, want empty non-nil registry", sub)
	}
	nilReg.RemoveWhere(func(Tool) bool { return true })
	nilReg.Rebind(RegistryConfig{})
	EnableBackgroundShell(nilReg, fakeBGShell{})

	var zeroReg Registry
	zeroReg.Register(customStubTool{name: "y"})
	if _, ok := zeroReg.Get("y"); !ok {
		t.Fatal("zero Registry Register/Get failed")
	}
	var emptyToolsReg Registry
	emptyToolsReg.Rebind(RegistryConfig{MCPAllowedServers: map[string]bool{}})
	emptyToolsReg.RemoveWhere(func(t Tool) bool { return t.Name() == "missing" })
	emptyToolsReg.RemoveWhere(nil)
	EnableBackgroundShell(&Registry{}, fakeBGShell{})
	EnableFormatter(&Registry{}, fakeFoundFormatter())

	vaultDir := t.TempDir()
	baseDir := t.TempDir()
	lib := &skills.Library{
		Active: []*skills.Skill{
			{Name: "p-skill", Description: "personal skill", Body: "p body", Frames: []string{"personal"}},
			{Name: "w-skill", Description: "work skill", Body: "w body", Frames: []string{"work"}},
		},
	}
	frames := frame.Config{
		Active: "personal",
		List: []frame.Frame{
			{Name: "personal", VaultSubtree: "personal"},
			{Name: "work", VaultSubtree: "work"},
		},
	}
	cfg := RegistryConfig{
		BaseDir:         baseDir,
		Vault:           config.VaultConfig{Path: vaultDir, Format: "obsidian"},
		Frames:          frames,
		ActiveFrame:     "work",
		Providers:       map[string]ProviderSummary{"anthropic": {HasKey: true, DefaultModel: "claude-sonnet-4-6"}},
		UserName:        "George",
		Formatter:       fakeFoundFormatter(),
		BackgroundShell: fakeBGShell{},
		Skills:          lib,
	}
	r := NewRegistry(cfg)

	for _, name := range []string{"BashOutput", "KillShell", "skill_use", "carlos_about", "todo_list", "notes_get"} {
		if _, ok := r.Get(name); !ok {
			t.Fatalf("expected %s to be registered", name)
		}
	}
	if bt, _ := r.Get("bash"); bt.(*BashTool).BaseDir != baseDir || bt.(*BashTool).Background == nil {
		t.Fatalf("bash tool not wired with BaseDir + BackgroundShell")
	}
	if wt, _ := r.Get("write"); wt.(*WriteTool).Formatter == nil || wt.(*WriteTool).BaseDir != baseDir {
		t.Fatalf("write tool not wired with Formatter + BaseDir")
	}
	if et, _ := r.Get("edit"); et.(*EditTool).Formatter == nil || et.(*EditTool).BaseDir != baseDir {
		t.Fatalf("edit tool not wired with Formatter + BaseDir")
	}

	// Verify active frame = "work" wins over frames.Active = "personal" on skill_use & carlos_about.
	out, err := r.Execute(context.Background(), "skill_use", []byte(`{}`))
	if err != nil {
		t.Fatalf("skill_use list: %v", err)
	}
	if !strings.Contains(string(out), `"w-skill"`) || strings.Contains(string(out), `"p-skill"`) {
		t.Fatalf("skill_use list = %s, want only w-skill", out)
	}
	aboutOut, err := r.Execute(context.Background(), "carlos_about", []byte(`{"section":"active"}`))
	if err != nil {
		t.Fatalf("carlos_about: %v", err)
	}
	if !strings.Contains(string(aboutOut), `"name":"work"`) {
		t.Fatalf("carlos_about active = %s, want work", aboutOut)
	}
}

func TestRegistry_CloneAndRebind(t *testing.T) {
	vaultDir := t.TempDir()
	for _, sub := range []string{"personal", "work"} {
		if err := os.MkdirAll(filepath.Join(vaultDir, sub), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(vaultDir, "personal", "pnote.md"), []byte("# Personal Note\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(vaultDir, "work", "wnote.md"), []byte("# Work Note\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	lib := &skills.Library{
		Active: []*skills.Skill{
			{Name: "p-skill", Description: "p", Body: "p body", Frames: []string{"personal"}},
			{Name: "w-skill", Description: "w", Body: "w body", Frames: []string{"work"}},
		},
	}
	frames := frame.Config{
		Active: "personal",
		List: []frame.Frame{
			{Name: "personal", VaultSubtree: "personal"},
			{Name: "work", VaultSubtree: "work"},
		},
	}
	base := NewRegistry(RegistryConfig{
		Vault:       config.VaultConfig{Path: vaultDir, Format: "obsidian"},
		Frames:      frames,
		ActiveFrame: "personal",
		UserName:    "George",
		Skills:      lib,
	})

	parent := base.Clone()
	parent.Register(customStubTool{name: "agent"})
	parent.Register(customStubTool{name: "mcp__srv__tool"})
	if aboutTool, ok := parent.Get("carlos_about"); ok {
		aboutTool.(*CarlosAboutTool).SetLiveDispatch(func() (string, string) {
			return "openrouter", "google/gemini-3.5-flash"
		})
	}

	// Rebind parent to work frame with a different Exclude list so cache rebuild branch is exercised too.
	workFrames := frames
	workFrames.Active = "work"
	parent.Rebind(RegistryConfig{
		Vault:       config.VaultConfig{Path: vaultDir, Format: "obsidian", Exclude: []string{".git"}},
		Frames:      workFrames,
		ActiveFrame: "work",
		UserName:    "Boss",
		Formatter:   fakeFoundFormatter(),
	})

	// Non-frame tools and liveDispatch must survive Rebind.
	if _, ok := parent.Get("agent"); !ok {
		t.Fatal("agent tool lost on Rebind")
	}
	if _, ok := parent.Get("mcp__srv__tool"); !ok {
		t.Fatal("mcp tool lost on Rebind")
	}
	aboutOut, err := parent.Execute(context.Background(), "carlos_about", []byte(`{}`))
	if err != nil {
		t.Fatalf("carlos_about: %v", err)
	}
	if !strings.Contains(string(aboutOut), `"name":"work"`) ||
		!strings.Contains(string(aboutOut), `"google/gemini-3.5-flash"`) ||
		!strings.Contains(string(aboutOut), `"user":"Boss"`) {
		t.Fatalf("carlos_about after Rebind = %s", aboutOut)
	}
	skillOut, err := parent.Execute(context.Background(), "skill_use", []byte(`{}`))
	if err != nil {
		t.Fatalf("skill_use: %v", err)
	}
	if !strings.Contains(string(skillOut), `"w-skill"`) {
		t.Fatalf("skill_use after Rebind = %s, want w-skill", skillOut)
	}
	notesOut, err := parent.Execute(context.Background(), "notes_get", []byte(`{"note":"wnote"}`))
	if err != nil {
		t.Fatalf("notes_get: %v", err)
	}
	if !strings.Contains(string(notesOut), "work/wnote.md") {
		t.Fatalf("parent notes_get after Rebind = %s, want work/wnote.md", notesOut)
	}
	todoOut, err := parent.Execute(context.Background(), "todo_add", []byte(`{"text":"ship pr 2"}`))
	if err != nil {
		t.Fatalf("todo_add: %v", err)
	}
	if !strings.Contains(string(todoOut), "work/todos.md") {
		t.Fatalf("parent todo_add after Rebind = %s, want work/todos.md", todoOut)
	}

	// Original base registry must STILL be bound to personal (running children isolation).
	baseSkillOut, err := base.Execute(context.Background(), "skill_use", []byte(`{}`))
	if err != nil {
		t.Fatalf("base skill_use: %v", err)
	}
	if !strings.Contains(string(baseSkillOut), `"p-skill"`) {
		t.Fatalf("base skill_use = %s, want p-skill unchanged", baseSkillOut)
	}
	baseNotesOut, err := base.Execute(context.Background(), "notes_get", []byte(`{"note":"pnote"}`))
	if err != nil {
		t.Fatalf("base notes_get: %v", err)
	}
	if !strings.Contains(string(baseNotesOut), "personal/pnote.md") {
		t.Fatalf("base notes_get = %s, want personal/pnote.md", baseNotesOut)
	}
}

func TestRegistry_CloneSubsetIsolatesMutableToolsAndConcurrentRebind(t *testing.T) {
	base := NewRegistry(RegistryConfig{})
	parent := base.Clone()
	EnableBackgroundShell(parent, fakeBGShell{})

	if bt, _ := parent.Get("bash"); bt.(*BashTool).Background == nil {
		t.Fatal("expected parent bash tool to have BackgroundShell")
	}
	if bt, _ := base.Get("bash"); bt.(*BashTool).Background != nil {
		t.Fatal("EnableBackgroundShell on cloned parent leaked Background into base")
	}
	if child := base.Subset([]string{"bash", "write", "edit"}); func() bool {
		cbt, ok := child.Get("bash")
		if !ok {
			t.Fatal("expected child Subset to include bash")
		}
		return cbt.(*BashTool).Background != nil
	}() {
		t.Fatal("child Subset inherited Background from parent")
	}

	dir := t.TempDir()
	seed := filepath.Join(dir, "seed.go")
	if err := os.WriteFile(seed, []byte("package p // A\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	frames := frame.Config{
		Active: "personal",
		List:   []frame.Frame{{Name: "personal"}, {Name: "work"}},
	}
	var wg sync.WaitGroup
	wg.Add(3)
	go func() {
		defer wg.Done()
		for i := 0; i < 40; i++ {
			f := fakeFoundFormatter()
			if i%2 == 1 {
				f = nil
			}
			active := "personal"
			if i%2 == 1 {
				active = "work"
			}
			parent.Rebind(RegistryConfig{
				Frames:      frames,
				ActiveFrame: active,
				Formatter:   f,
			})
		}
	}()
	go func() {
		defer wg.Done()
		for i := 0; i < 40; i++ {
			p := filepath.Join(dir, fmt.Sprintf("f%d.go", i))
			in, _ := json.Marshal(map[string]any{"path": p, "content": "package p\n"})
			if wt, ok := parent.Get("write"); ok {
				_, _ = wt.Execute(context.Background(), in)
			}
			sub := base.Subset([]string{"bash", "write", "edit"})
			if sbt, ok := sub.Get("bash"); ok && sbt.(*BashTool).Background != nil {
				t.Errorf("concurrent Subset saw BackgroundShell")
			}
		}
	}()
	go func() {
		defer wg.Done()
		for i := 0; i < 40; i++ {
			p := filepath.Join(dir, fmt.Sprintf("e%d.go", i))
			_ = os.WriteFile(p, []byte("package p // A\n"), 0o644)
			in, _ := json.Marshal(map[string]any{"path": p, "search": "// A", "replace": "// B"})
			if et, ok := parent.Get("edit"); ok {
				_, _ = et.Execute(context.Background(), in)
			}
		}
	}()
	wg.Wait()
}

func TestRegistry_RebindSyncsAndFiltersMCPTools(t *testing.T) {
	r := NewRegistry(RegistryConfig{})
	r.Register(customStubTool{name: "alpha__t1"})
	r.Register(customStubTool{name: "beta__t1"})

	// MCPAllowedServers removes disallowed servers when SyncMCPTools is false.
	r.Rebind(RegistryConfig{
		MCPAllowedServers: map[string]bool{"beta": true},
	})
	if _, ok := r.Get("alpha__t1"); ok {
		t.Fatal("expected alpha__t1 removed by MCPAllowedServers")
	}
	if _, ok := r.Get("beta__t1"); !ok {
		t.Fatal("expected beta__t1 preserved by MCPAllowedServers")
	}

	// SyncMCPTools replaces "__" tools atomically with cfg.MCPTools.
	r.Rebind(RegistryConfig{
		SyncMCPTools: true,
		MCPTools:     []Tool{customStubTool{name: "alpha__t1"}},
	})
	if _, ok := r.Get("beta__t1"); ok {
		t.Fatal("expected beta__t1 removed by SyncMCPTools")
	}
	if _, ok := r.Get("alpha__t1"); !ok {
		t.Fatal("expected alpha__t1 restored by SyncMCPTools")
	}
}
