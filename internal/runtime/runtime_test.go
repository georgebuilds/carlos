package runtime

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	sdkmcp "github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/georgebuilds/carlos/internal/agent"
	"github.com/georgebuilds/carlos/internal/config"
	"github.com/georgebuilds/carlos/internal/frame"
	"github.com/georgebuilds/carlos/internal/mcp"
	"github.com/georgebuilds/carlos/internal/providers"
	"github.com/georgebuilds/carlos/internal/providers/fake"
	"github.com/georgebuilds/carlos/internal/research"
	"github.com/georgebuilds/carlos/internal/skills"
	"github.com/georgebuilds/carlos/internal/tools"
)

type stubExposer struct {
	hidden map[string]bool
}

func (s stubExposer) ToolExposed(name string) bool { return !s.hidden[name] }

type stubTool struct{ name string }

func (s stubTool) Name() string        { return s.name }
func (s stubTool) Description() string { return "stub tool" }
func (s stubTool) Schema() []byte      { return []byte(`{"type":"object"}`) }
func (s stubTool) Execute(context.Context, []byte) ([]byte, error) {
	return []byte(`{}`), nil
}

type stubBGShell struct{}

func (stubBGShell) StartBackground(context.Context, string, string) (string, error) {
	return "job-1", nil
}
func (stubBGShell) Output(string) ([]byte, string, int, bool, error) {
	return nil, "running", 0, false, nil
}
func (stubBGShell) Kill(string) error { return nil }

func testRuntimeConfig(t *testing.T, vaultDir string) *config.Config {
	t.Helper()
	return &config.Config{
		UserName:        "George",
		DefaultProvider: "anthropic",
		Providers: map[string]config.ProviderConfig{
			"anthropic": {APIKey: "sk-ant", DefaultModel: "claude-sonnet-4-6"},
			"openai":    {APIKey: "sk-oai", DefaultModel: "gpt-4o"},
		},
		Vault: config.VaultConfig{Path: vaultDir, Format: "obsidian"},
		Frames: frame.Config{
			Active:  "personal",
			Default: "personal",
			List: []frame.Frame{
				{
					Name:               "personal",
					Mode:               frame.ModeSolo,
					VaultSubtree:       "personal",
					SystemPromptAppend: "Personal frame.",
				},
				{
					Name:               "work",
					Mode:               frame.ModeOrchestrator,
					Provider:           "openai",
					Model:              "gpt-4.1",
					VaultSubtree:       "work",
					CwdHints:           []string{filepath.Join(t.TempDir(), "workproj")},
					SystemPromptAppend: "Work frame.",
					Capabilities: map[string]map[string]any{
						"calendar": {"backend": "caldav"},
						"empty":    {"flag": true},
						"nilcap":   nil,
					},
				},
			},
		},
	}
}

func TestProviderFactoryAndDispatch(t *testing.T) {
	for _, name := range []string{"anthropic", "openai", "gemini", "openrouter", "ollama"} {
		p, err := BuildProviderFromResolved(frame.ResolvedProvider{
			Provider: name,
			APIKey:   "key",
			BaseURL:  "http://localhost:11434",
		})
		if err != nil {
			t.Fatalf("BuildProvider(%s): %v", name, err)
		}
		if p == nil {
			t.Fatalf("BuildProvider(%s) returned nil", name)
		}
		if ProviderDefaultModel(name) == "" {
			t.Errorf("ProviderDefaultModel(%s) is empty", name)
		}
	}
	if _, err := BuildProvider("unknown", "k", ""); err == nil {
		t.Fatal("expected error for unknown provider")
	}
	if got := ProviderDefaultModel("unknown"); got != "" {
		t.Errorf("ProviderDefaultModel(unknown) = %q, want empty", got)
	}

	if _, err := BuildDispatch(nil, DispatchOptions{}, nil); err == nil {
		t.Fatal("expected error for nil config")
	}
	if _, err := BuildDispatch(&config.Config{}, DispatchOptions{}, nil); err == nil {
		t.Fatal("expected error for empty config")
	}
	if _, err := BuildDispatch(&config.Config{DefaultProvider: "anthropic"}, DispatchOptions{}, nil); err == nil {
		t.Fatal("expected error for unconfigured provider")
	}

	// Deterministic first-configured fallback when DefaultProvider is empty.
	cfgFallback := &config.Config{
		Providers: map[string]config.ProviderConfig{
			"openai":    {APIKey: "sk-oai"},
			"anthropic": {APIKey: "sk-ant"},
		},
	}
	d, err := BuildDispatch(cfgFallback, DispatchOptions{}, nil)
	if err != nil {
		t.Fatalf("BuildDispatch fallback: %v", err)
	}
	if d.Name != "anthropic" || d.Model != ProviderDefaultModel("anthropic") {
		t.Errorf("fallback dispatch = (%q, %q), want (anthropic, %q)", d.Name, d.Model, ProviderDefaultModel("anthropic"))
	}

	// Provider override on frame overrides pantry credentials + default model.
	f := &frame.Frame{
		Name: "work",
		ProviderOverride: map[string]frame.ProviderOverride{
			"anthropic": {APIKey: "sk-work", BaseURL: "https://proxy.example", DefaultModel: "claude-opus-4-6"},
		},
	}
	key, base, defModel := ResolveProviderCreds(cfgFallback, "anthropic", f)
	if key != "sk-work" || base != "https://proxy.example" || defModel != "claude-opus-4-6" {
		t.Errorf("ResolveProviderCreds = (%q, %q, %q)", key, base, defModel)
	}
	if k2, _, _ := ResolveProviderCreds(nil, "anthropic", nil); k2 != "" {
		t.Errorf("nil ResolveProviderCreds = %q, want empty", k2)
	}

	// PersistModelChoice branches.
	PersistModelChoice(nil, nil, "openai", "gpt-4o")
	PersistModelChoice(cfgFallback, f, "openai", "gpt-4o")
	if f.Provider != "openai" || f.Model != "gpt-4o" {
		t.Errorf("frame pinned = (%q, %q)", f.Provider, f.Model)
	}
	PersistModelChoice(cfgFallback, nil, "openai", "gpt-4.1")
	if cfgFallback.DefaultProvider != "openai" || cfgFallback.Providers["openai"].DefaultModel != "gpt-4.1" {
		t.Errorf("global model persist = (%q, %q)", cfgFallback.DefaultProvider, cfgFallback.Providers["openai"].DefaultModel)
	}
}

func TestFrameAndMCPHelpers(t *testing.T) {
	if f, _, ok := ResolveFrame(nil, FrameInput{}); ok || f != nil {
		t.Fatal("nil config should not resolve frame")
	}
	if f, _, ok := ResolveFrame(&config.Config{}, FrameInput{}); ok || f != nil {
		t.Fatal("empty frames should not resolve frame")
	}

	cfg := testRuntimeConfig(t, t.TempDir())
	af, res, ok := ResolveFrame(cfg, FrameInput{Env: "work"})
	if !ok || af == nil || af.Name != "work" || res.Reason != frame.ReasonEnv {
		t.Fatalf("ResolveFrame env = (%v, %+v, %v)", af, res, ok)
	}

	if SummariseSkills(nil, "work") != nil {
		t.Fatal("nil lib should return nil")
	}
	lib := &skills.Library{
		Active: []*skills.Skill{
			nil,
			{Name: "only-personal", Description: "p", Frames: []string{"personal"}},
		},
	}
	if got := SummariseSkills(lib, "work"); got != nil {
		t.Fatalf("expected nil skills for work, got %+v", got)
	}
	if got := SummariseSkills(lib, "personal"); len(got) != 1 || got[0].Name != "only-personal" {
		t.Fatalf("personal skills = %+v", got)
	}

	if BuildFrameInfo(nil, nil, nil).Name != "" {
		t.Fatal("expected empty FrameInfo for nil args")
	}
	if ExtractCapabilityBackends(frame.Frame{}) != nil {
		t.Fatal("expected nil for empty capabilities")
	}
	if ExtractCapabilityBackends(frame.Frame{Capabilities: map[string]map[string]any{"x": nil}}) != nil {
		t.Fatal("expected nil when no backend key present")
	}
	if FrameSubtrees("", cfg.Frames) != nil {
		t.Fatal("empty home should yield nil subtrees")
	}
	subtrees := FrameSubtrees("/tmp/home", cfg.Frames)
	if len(subtrees) != 2 || subtrees["work"] == "" {
		t.Fatalf("subtrees = %+v", subtrees)
	}

	// MCP helpers.
	var buf bytes.Buffer
	reg := tools.NewEmptyRegistry()
	reg.Register(stubTool{name: "read"})
	reg.Register(stubTool{name: "srv__a"})
	reg.Register(stubTool{name: "srv__b"})
	servers, closer, count := WireMCP(context.Background(), nil, mcp.Config{
		Servers: []mcp.ServerConfig{{Name: "bad", Command: "/nonexistent-carlos-mcp-bin"}},
	}, "personal", reg)
	closer()
	if len(servers) != 0 || count != 0 {
		t.Errorf("expected failed server to warn and skip, got servers=%d count=%d", len(servers), count)
	}

	exposer := stubExposer{hidden: map[string]bool{"srv__b": true}}
	provName := "openrouter"
	sel := NewToolSelectorDynamic(exposer, func() string { return provName }, &buf)
	specs := make([]providers.ToolSpec, 0, 210)
	specs = append(specs, providers.ToolSpec{Name: "srv__a"}, providers.ToolSpec{Name: "srv__b"})
	for i := 0; i < 205; i++ {
		specs = append(specs, providers.ToolSpec{Name: "t" + string(rune('a'+i%26)) + string(rune('0'+i/26))})
	}
	kept := sel(specs, "x-ai/grok-4")
	for _, s := range kept {
		if s.Name == "srv__b" {
			t.Fatal("hidden MCP tool leaked through selector")
		}
	}
	if len(kept) > 200 || !strings.Contains(buf.String(), "dropped") {
		t.Errorf("expected grok 200-tool cap notice, kept=%d buf=%q", len(kept), buf.String())
	}

	staticSel := NewToolSelector(nil, "anthropic", nil)
	if len(staticSel([]providers.ToolSpec{{Name: "read"}}, "claude-sonnet-4-6")) != 1 {
		t.Fatal("static selector failed")
	}

	if MCPAutoApproveSet(mcp.Config{}) != nil {
		t.Fatal("expected nil auto-approve set when none configured")
	}
	auto := MCPAutoApproveSet(mcp.Config{Servers: []mcp.ServerConfig{{Name: "s1", AutoApprove: true}, {Name: "s2"}}})
	if !auto["s1"] || auto["s2"] {
		t.Fatalf("MCPAutoApproveSet = %+v", auto)
	}
	if ExposedToolCount(nil, mcp.Config{}) != 0 {
		t.Fatal("nil reg ExposedToolCount should be 0")
	}
	mcpCfg := mcp.Config{Servers: []mcp.ServerConfig{{Name: "srv", Tools: []string{"a"}}}}
	if got := ExposedToolCount(reg, mcpCfg); got != 2 {
		t.Errorf("ExposedToolCount = %d, want 2", got)
	}
	if CapNotice("anthropic", "claude-sonnet-4-6", 10) != "" {
		t.Fatal("anthropic should have no cap notice")
	}
	if msg := CapNotice("openrouter", "x-ai/grok-4", 205); !strings.Contains(msg, "205 exposed") {
		t.Errorf("CapNotice = %q", msg)
	}
}

func TestAssemble_ResolvesFrameFirstAndComposesWithStore(t *testing.T) {
	if _, err := Assemble(context.Background(), AssembleOptions{}); err == nil {
		t.Fatal("expected error for nil config and nil store")
	}

	vaultDir := t.TempDir()
	for _, sub := range []string{"personal", "work"} {
		if err := os.MkdirAll(filepath.Join(vaultDir, sub), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(vaultDir, "personal", "pnote.md"), []byte("# Personal\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(vaultDir, "work", "wnote.md"), []byte("# Work\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	cfg := testRuntimeConfig(t, vaultDir)
	// Seed a cwd AGENTS.md so ProjectCtx loading is exercised.
	projDir := cfg.Frames.List[1].CwdHints[0]
	if err := os.MkdirAll(projDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(projDir, "AGENTS.md"), []byte("House rules here.\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	store := config.NewStore(filepath.Join(t.TempDir(), "config.yaml"), cfg)
	lib := &skills.Library{
		Active: []*skills.Skill{
			{Name: "p-skill", Description: "personal", Body: "p body", Frames: []string{"personal"}},
			{Name: "w-skill", Description: "work", Body: "w body", Frames: []string{"work"}},
		},
	}

	log, err := agent.OpenStateDB(filepath.Join(t.TempDir(), "state.db"))
	if err != nil {
		t.Fatalf("open db: %v", err)
	}
	t.Cleanup(func() { agent.CloseStateDB(log) })

	// Persisted active is "personal", but cwd_hints matches "work" -> MUST resolve "work" BEFORE constructing tools!
	rt, err := Assemble(context.Background(), AssembleOptions{
		ConfigStore: store,
		Cwd:         projDir,
		Home:        t.TempDir(),
		Skills:      lib,
		Log:         log,
		SkipMCP:     true,
	})
	if err != nil {
		t.Fatalf("Assemble: %v", err)
	}
	defer rt.Close()
	rt.Close() // idempotent

	if rt.FrameName != "work" || rt.Dispatch.Name != "openai" || rt.Dispatch.Model != "gpt-4.1" {
		t.Fatalf("unexpected resolved frame/dispatch: frame=%q dispatch=%+v", rt.FrameName, rt.Dispatch)
	}
	if !strings.Contains(rt.SystemPrompt, "Frame: work (orchestrator mode)") || !strings.Contains(rt.SystemPrompt, "House rules here.") {
		t.Fatalf("SystemPrompt missing work frame or projectctx:\n%s", rt.SystemPrompt)
	}
	if rt.ResearchEngine == nil || rt.ResearchEngine.SkillProposer == nil {
		t.Fatal("expected ResearchEngine with SkillProposer when Log is wired")
	}

	// Verify skill_use, carlos_about, notes_get, and todo_add are bound to "work", NOT cfg.Frames.Active ("personal").
	skillOut, err := rt.BaseReg.Execute(context.Background(), "skill_use", []byte(`{}`))
	if err != nil || !strings.Contains(string(skillOut), `"w-skill"`) || strings.Contains(string(skillOut), `"p-skill"`) {
		t.Fatalf("skill_use = %s (err=%v), want w-skill only", skillOut, err)
	}
	aboutOut, err := rt.BaseReg.Execute(context.Background(), "carlos_about", []byte(`{"section":"active"}`))
	if err != nil || !strings.Contains(string(aboutOut), `"name":"work"`) {
		t.Fatalf("carlos_about = %s (err=%v)", aboutOut, err)
	}
	notesOut, err := rt.BaseReg.Execute(context.Background(), "notes_get", []byte(`{"note":"wnote"}`))
	if err != nil || !strings.Contains(string(notesOut), "work/wnote.md") {
		t.Fatalf("notes_get(wnote) = %s (err=%v)", notesOut, err)
	}
	todoOut, err := rt.BaseReg.Execute(context.Background(), "todo_add", []byte(`{"text":"work todo"}`))
	if err != nil || !strings.Contains(string(todoOut), "work/todos.md") {
		t.Fatalf("todo_add = %s (err=%v)", todoOut, err)
	}

	// BuildParentRegistry adds agent + background shell tools without mutating BaseReg.
	sup := agent.NewSupervisor(log, rt.Dispatch.Provider, rt.BaseReg)
	t.Cleanup(sup.Shutdown)
	parent := rt.BuildParentRegistry(sup, stubBGShell{})
	if _, ok := parent.Get("agent"); !ok {
		t.Fatal("parent registry missing agent tool")
	}
	if _, ok := parent.Get("BashOutput"); !ok {
		t.Fatal("parent registry missing BashOutput tool")
	}
	if _, ok := rt.BaseReg.Get("agent"); ok {
		t.Fatal("BaseReg must not gain agent tool")
	}

	// Verify EnvFrame (CARLOS_FRAME) and FlagFrame (-f) both resolve BEFORE tools.
	for _, tc := range []struct {
		name string
		opts AssembleOptions
	}{
		{
			name: "CARLOS_FRAME",
			opts: AssembleOptions{Config: cfg, EnvFrame: "work", Skills: lib, SkipMCP: true, SkipProjectCtx: true},
		},
		{
			name: "FlagFrame",
			opts: AssembleOptions{Config: cfg, EnvFrame: "personal", FlagFrame: "work", Skills: lib, SkipMCP: true, SkipProjectCtx: true},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if tc.name == "FlagFrame" {
				// Env wins over flag per frame.ResolveActive; pass empty EnvFrame to test FlagFrame.
				tc.opts.EnvFrame = ""
			}
			r2, err := Assemble(context.Background(), tc.opts)
			if err != nil {
				t.Fatalf("Assemble: %v", err)
			}
			defer r2.Close()
			if r2.FrameName != "work" {
				t.Fatalf("FrameName = %q, want work", r2.FrameName)
			}
			sOut, err := r2.BaseReg.Execute(context.Background(), "skill_use", []byte(`{}`))
			if err != nil || !strings.Contains(string(sOut), `"w-skill"`) {
				t.Fatalf("skill_use = %s (err=%v)", sOut, err)
			}
			nOut, err := r2.BaseReg.Execute(context.Background(), "notes_get", []byte(`{"note":"wnote"}`))
			if err != nil || !strings.Contains(string(nOut), "work/wnote.md") {
				t.Fatalf("notes_get = %s (err=%v)", nOut, err)
			}
		})
	}
}

func TestSwitchFrameAndSwitchModel_UpdatesLiveAccessors(t *testing.T) {
	vaultDir := t.TempDir()
	cfg := testRuntimeConfig(t, vaultDir)
	lib := &skills.Library{
		Active: []*skills.Skill{
			{Name: "p-skill", Description: "personal", Body: "p body", Frames: []string{"personal"}},
			{Name: "w-skill", Description: "work", Body: "w body", Frames: []string{"work"}},
		},
	}

	rt, err := Assemble(context.Background(), AssembleOptions{
		Config:         cfg,
		Home:           t.TempDir(),
		Skills:         lib,
		SkipMCP:        true,
		SkipProjectCtx: true,
	})
	if err != nil {
		t.Fatalf("Assemble: %v", err)
	}
	// Inject a fake MCP tool to verify SwitchFrame carries connected MCP tools into new BaseReg.
	mcpTool := stubTool{name: "github__list_issues"}
	rt.MCPTools = []tools.Tool{mcpTool}
	rt.BaseReg.Register(mcpTool)

	if p, m := rt.LiveIdentity(); p != "anthropic" || m != "claude-sonnet-4-6" {
		t.Fatalf("initial LiveIdentity = (%q, %q)", p, m)
	}
	if rt.LiveProviderName() != "anthropic" || rt.LiveProvider() == nil {
		t.Fatalf("LiveProvider = (%q, %v)", rt.LiveProviderName(), rt.LiveProvider())
	}
	if !rt.LiveCapabilities().Vision {
		// Anthropic supports Vision by default.
		t.Fatal("expected initial anthropic provider to report Vision=true")
	}
	if rt.LivePreflight().Model != "claude-sonnet-4-6" {
		t.Fatalf("initial LivePreflight.Model = %q", rt.LivePreflight().Model)
	}

	// Error cases on SwitchFrame / SwitchModel.
	if _, err := rt.SwitchFrame(nil, "work"); err == nil {
		t.Fatal("expected error for nil config")
	}
	if _, err := rt.SwitchFrame(cfg, "ghost"); err == nil {
		t.Fatal("expected error for unknown frame")
	}
	if _, err := rt.SwitchModel(nil, "openai", "gpt-4o", nil); err == nil {
		t.Fatal("expected error for nil config")
	}
	if _, err := rt.SwitchModel(cfg, "openai", "   ", nil); err == nil {
		t.Fatal("expected error for empty model")
	}

	// SwitchFrame to "work".
	sw, err := rt.SwitchFrame(cfg, "work")
	if err != nil {
		t.Fatalf("SwitchFrame(work): %v", err)
	}
	if sw.FrameName != "work" || sw.Dispatch.Name != "openai" || sw.Dispatch.Model != "gpt-4.1" {
		t.Fatalf("SwitchFrame result = %+v", sw)
	}
	if _, ok := sw.BaseReg.Get("github__list_issues"); !ok {
		t.Fatal("SwitchFrame dropped connected MCP tool from new BaseReg")
	}
	if p, m := rt.LiveIdentity(); p != "openai" || m != "gpt-4.1" {
		t.Fatalf("post-SwitchFrame LiveIdentity = (%q, %q)", p, m)
	}
	if rt.LivePreflight().Model != "gpt-4.1" {
		t.Fatalf("post-SwitchFrame LivePreflight.Model = %q", rt.LivePreflight().Model)
	}
	if rt.LiveResearchEngine().Engine().Model != "gpt-4.1" {
		t.Fatalf("post-SwitchFrame ResearchEngine.Model = %q", rt.LiveResearchEngine().Engine().Model)
	}

	// SwitchModel preserving current provider ("openai").
	sm, err := rt.SwitchModel(cfg, "", "gpt-4o-mini", nil)
	if err != nil {
		t.Fatalf("SwitchModel: %v", err)
	}
	if sm.Dispatch.Name != "openai" || sm.Dispatch.Model != "gpt-4o-mini" {
		t.Fatalf("SwitchModel result = %+v", sm.Dispatch)
	}
	if p, m := rt.LiveIdentity(); p != "openai" || m != "gpt-4o-mini" {
		t.Fatalf("post-SwitchModel LiveIdentity = (%q, %q)", p, m)
	}
	if rt.LivePreflight().Model != "gpt-4o-mini" {
		t.Fatalf("post-SwitchModel LivePreflight.Model = %q", rt.LivePreflight().Model)
	}

	// Drive LiveSummarizer and LiveResearchEngine against a fake provider.
	fakeProv := fake.New("fake", fake.Script{
		{Kind: providers.EventTextDelta, Text: "summary text"},
		{Kind: providers.EventStopReason, Stop: "end_turn"},
	})
	rt.mu.Lock()
	rt.Dispatch.Provider = fakeProv
	rt.Summarizer = fakeSummarizerForTest{prov: fakeProv}
	rt.mu.Unlock()
	sumText, _, err := rt.LiveSummarizer().Summarize(context.Background(), []providers.Message{
		{Role: "user", Content: []providers.Block{{Kind: "text", Text: "hi"}}},
	})
	if err != nil || sumText != "summary text" {
		t.Fatalf("LiveSummarizer = (%q, %v)", sumText, err)
	}

	// Nil Runtime safety on Live* methods.
	var nilRT *Runtime
	nilRT.Close()
	if p, m := nilRT.LiveIdentity(); p != "" || m != "" {
		t.Fatalf("nilRT.LiveIdentity = (%q, %q)", p, m)
	}
	if nilRT.LiveProvider() != nil {
		t.Fatal("nilRT.LiveProvider should be nil")
	}
	if nilRT.LiveCapabilities() != (providers.Capabilities{}) {
		t.Fatal("nilRT.LiveCapabilities should be zero")
	}
	if nilRT.LivePreflight() != (research.Preflight{}) {
		t.Fatal("nilRT.LivePreflight should be zero")
	}
	if _, _, err := nilRT.LiveSummarizer().Summarize(context.Background(), nil); err == nil {
		t.Fatal("expected error from nilRT.LiveSummarizer")
	}
	if _, err := nilRT.LiveResearchEngine().Run(context.Background(), "q"); err == nil {
		t.Fatal("expected error from nilRT.LiveResearchEngine.Run")
	}
	if _, _, err := nilRT.LiveResearchEngine().Spawn(context.Background(), nil, "q"); err == nil {
		t.Fatal("expected error from nilRT.LiveResearchEngine.Spawn")
	}

	// BuildResearchEngine edge cases.
	if BuildResearchEngine(nil, "m", tools.NewEmptyRegistry()) != nil {
		t.Fatal("expected nil for nil provider")
	}
	if BuildResearchEngine(fakeProv, "m", tools.NewEmptyRegistry()) != nil {
		t.Fatal("expected nil when web_search missing")
	}
	badReg := tools.NewEmptyRegistry()
	badReg.Register(stubTool{name: "web_search"})
	if BuildResearchEngine(fakeProv, "m", badReg) != nil {
		t.Fatal("expected nil when web_search is wrong type")
	}
	badReg2 := tools.NewEmptyRegistry()
	ws := tools.NewWebSearchTool()
	ws.Backend = stubSearchBackend{}
	badReg2.Register(ws)
	if BuildResearchEngine(fakeProv, "m", badReg2) != nil {
		t.Fatal("expected nil when web_fetch missing")
	}
	badReg2.Register(stubTool{name: "web_fetch"})
	if BuildResearchEngine(fakeProv, "m", badReg2) != nil {
		t.Fatal("expected nil when web_fetch wrong type")
	}

	// Verify json import is used for sanity.
	_ = json.Valid
}

type switchSeqProvider struct {
	models []string
}

func (*switchSeqProvider) Name() string                         { return "seq" }
func (*switchSeqProvider) Capabilities() providers.Capabilities { return providers.Capabilities{} }
func (p *switchSeqProvider) Stream(_ context.Context, req providers.Request) (<-chan providers.Event, error) {
	p.models = append(p.models, req.Model)
	ch := make(chan providers.Event, 2)
	go func() {
		defer close(ch)
		ch <- providers.Event{Kind: providers.EventTextDelta, Text: "ok"}
		ch <- providers.Event{Kind: providers.EventStopReason, Stop: "end_turn"}
	}()
	return ch, nil
}

func TestSwitchFrameAndRebind_WithSupervisorAndRunningChild(t *testing.T) {
	vaultDir := t.TempDir()
	for _, sub := range []string{"personal", "work"} {
		if err := os.MkdirAll(filepath.Join(vaultDir, sub), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(vaultDir, "personal", "pnote.md"), []byte("# P\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(vaultDir, "work", "wnote.md"), []byte("# W\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	cfg := testRuntimeConfig(t, vaultDir)
	cfg.Frames.List[0].Mode = frame.ModeOrchestrator
	lib := &skills.Library{
		Active: []*skills.Skill{
			{Name: "p-skill", Description: "p", Body: "p", Frames: []string{"personal"}},
			{Name: "w-skill", Description: "w", Body: "w", Frames: []string{"work"}},
		},
	}
	log, err := agent.OpenStateDB(filepath.Join(t.TempDir(), "state.db"))
	if err != nil {
		t.Fatalf("open db: %v", err)
	}
	t.Cleanup(func() { agent.CloseStateDB(log) })

	rt, err := Assemble(context.Background(), AssembleOptions{
		Config:         cfg,
		Home:           t.TempDir(),
		Skills:         lib,
		Log:            log,
		SkipMCP:        true,
		SkipProjectCtx: true,
	})
	if err != nil {
		t.Fatalf("Assemble: %v", err)
	}
	defer rt.Close()

	oldChildProv := &switchSeqProvider{}
	sup := agent.NewSupervisor(log, oldChildProv, rt.BaseReg)
	sup.SetMode(frame.ModeOrchestrator)
	sup.SetDefaultModel(rt.Dispatch.Model)
	t.Cleanup(sup.Shutdown)

	parentReg := rt.BuildParentRegistry(sup, nil)

	// Spawn a child before SwitchFrame.
	_, chBefore, err := sup.Spawn(context.Background(), "", agent.SpawnContract{
		Objective:     "before switch",
		ToolAllowlist: []string{"notes_get"},
		MaxTurns:      2,
	})
	if err != nil {
		t.Fatalf("Spawn before switch: %v", err)
	}

	sw, err := rt.SwitchFrame(cfg, "work")
	if err != nil {
		t.Fatalf("SwitchFrame: %v", err)
	}
	parentReg.Rebind(rt.RegistryConfig(cfg, "work"))

	newChildProv := &switchSeqProvider{}
	sup.SetMode(frame.EffectiveMode(*sw.ActiveFrame))
	sup.SetProvider(newChildProv)
	sup.SetBaseRegistry(sw.BaseReg)
	sup.SetDefaultModel(sw.Dispatch.Model)

	// Post-switch parentReg sees work frame tools.
	nOut, err := parentReg.Execute(context.Background(), "notes_get", []byte(`{"note":"wnote"}`))
	if err != nil || !strings.Contains(string(nOut), "work/wnote.md") {
		t.Fatalf("parentReg notes_get = %s (err=%v)", nOut, err)
	}
	sOut, err := parentReg.Execute(context.Background(), "skill_use", []byte(`{}`))
	if err != nil || !strings.Contains(string(sOut), `"w-skill"`) {
		t.Fatalf("parentReg skill_use = %s (err=%v)", sOut, err)
	}

	// Spawn a child after SwitchFrame; uses new provider/model/registry while old finishes cleanly.
	_, chAfter, err := sup.Spawn(context.Background(), "", agent.SpawnContract{
		Objective:     "after switch",
		ToolAllowlist: []string{"notes_get"},
		MaxTurns:      2,
	})
	if err != nil {
		t.Fatalf("Spawn after switch: %v", err)
	}

	if r1 := <-chBefore; r1.Err != nil {
		t.Fatalf("child before switch failed: %v", r1.Err)
	}
	if r2 := <-chAfter; r2.Err != nil {
		t.Fatalf("child after switch failed: %v", r2.Err)
	}
	if len(oldChildProv.models) == 0 || oldChildProv.models[0] != "claude-sonnet-4-6" {
		t.Errorf("old child models = %v, want claude-sonnet-4-6", oldChildProv.models)
	}
	if len(newChildProv.models) == 0 || newChildProv.models[0] != "gpt-4.1" {
		t.Errorf("new child models = %v, want gpt-4.1", newChildProv.models)
	}
}

type fakeSummarizerForTest struct {
	prov providers.Provider
}

func (f fakeSummarizerForTest) Summarize(ctx context.Context, msgs []providers.Message) (string, int, error) {
	ch, err := f.prov.Stream(ctx, providers.Request{Messages: msgs})
	if err != nil {
		return "", 0, err
	}
	var out string
	for ev := range ch {
		if ev.Kind == providers.EventTextDelta {
			out += ev.Text
		}
	}
	return out, len(out), nil
}

type stubSearchBackend struct{}

func (stubSearchBackend) Name() string { return "stub" }
func (stubSearchBackend) Search(context.Context, string, int) ([]tools.SearchResult, error) {
	return nil, nil
}

func startRuntimeTestMCP(t *testing.T, toolNames ...string) string {
	t.Helper()
	srv := sdkmcp.NewServer(&sdkmcp.Implementation{Name: "rt-mcp", Version: "1.0.0"}, nil)
	type noArgs struct{}
	for _, tn := range toolNames {
		name := tn
		sdkmcp.AddTool(srv, &sdkmcp.Tool{Name: name, Description: name}, func(ctx context.Context, req *sdkmcp.CallToolRequest, _ noArgs) (*sdkmcp.CallToolResult, any, error) {
			return &sdkmcp.CallToolResult{Content: []sdkmcp.Content{&sdkmcp.TextContent{Text: "ok:" + name}}}, nil, nil
		})
	}
	handler := sdkmcp.NewStreamableHTTPHandler(func(*http.Request) *sdkmcp.Server { return srv }, nil)
	ts := httptest.NewServer(handler)
	t.Cleanup(ts.Close)
	return ts.URL
}

func TestRuntime_SwitchFrameFiltersFrameScopedMCPAndWiresAboutLiveIdentity(t *testing.T) {
	sharedURL := startRuntimeTestMCP(t, "ping")
	workOnlyURL := startRuntimeTestMCP(t, "secret")
	cfg := &config.Config{
		UserName:        "George",
		DefaultProvider: "anthropic",
		Providers: map[string]config.ProviderConfig{
			"anthropic": {APIKey: "sk-ant", DefaultModel: "claude-sonnet-4-6"},
			"openai":    {APIKey: "sk-oai", DefaultModel: "gpt-4.1"},
		},
		Frames: frame.Config{
			Active: "work",
			List: []frame.Frame{
				{Name: "work", Provider: "openai", Model: "gpt-4.1"},
				{Name: "personal", Provider: "anthropic", Model: "claude-sonnet-4-6"},
			},
		},
		MCP: mcp.Config{
			Servers: []mcp.ServerConfig{
				{Name: "shared", Transport: mcp.TransportHTTP, URL: sharedURL},
				{Name: "workonly", Transport: mcp.TransportHTTP, URL: workOnlyURL, Frames: []string{"work"}},
			},
		},
	}

	rt, err := Assemble(context.Background(), AssembleOptions{
		Config:         cfg,
		FlagFrame:      "work",
		SkipSkills:     true,
		SkipProjectCtx: true,
		SkipResearch:   true,
	})
	if err != nil {
		t.Fatalf("Assemble: %v", err)
	}
	defer rt.Close()

	parentReg := rt.BuildParentRegistry(nil, nil)
	if _, ok := parentReg.Get("workonly__secret"); !ok {
		t.Fatal("expected workonly__secret at boot in work frame")
	}

	// Switching work -> personal must strip workonly__secret from both new BaseReg and parentReg.
	swPersonal, err := rt.SwitchFrame(cfg, "personal")
	if err != nil {
		t.Fatalf("SwitchFrame(personal): %v", err)
	}
	parentReg.Rebind(rt.RegistryConfig(cfg, "personal"))

	if _, ok := swPersonal.BaseReg.Get("shared__ping"); !ok {
		t.Fatal("expected shared__ping on personal BaseReg")
	}
	if _, ok := swPersonal.BaseReg.Get("workonly__secret"); ok {
		t.Fatal("workonly__secret leaked into personal BaseReg")
	}
	if _, ok := parentReg.Get("shared__ping"); !ok {
		t.Fatal("expected shared__ping on parentReg")
	}
	if _, ok := parentReg.Get("workonly__secret"); ok {
		t.Fatal("workonly__secret leaked into parentReg after Rebind")
	}

	// swPersonal.BaseReg's carlos_about must observe live identity after SwitchModel.
	if _, err := rt.SwitchModel(cfg, "openai", "gpt-4.1", swPersonal.ActiveFrame); err != nil {
		t.Fatalf("SwitchModel: %v", err)
	}
	aboutOut, err := swPersonal.BaseReg.Execute(context.Background(), "carlos_about", []byte(`{"section":"active"}`))
	if err != nil || !strings.Contains(string(aboutOut), `"gpt-4.1"`) {
		t.Fatalf("newBaseReg carlos_about = %s (err=%v), want live gpt-4.1", aboutOut, err)
	}

	// Switching back personal -> work must restore workonly__secret.
	swWork, err := rt.SwitchFrame(cfg, "work")
	if err != nil {
		t.Fatalf("SwitchFrame(work): %v", err)
	}
	parentReg.Rebind(rt.RegistryConfig(cfg, "work"))
	if _, ok := swWork.BaseReg.Get("workonly__secret"); !ok {
		t.Fatal("expected workonly__secret restored in work BaseReg")
	}
	if _, ok := parentReg.Get("workonly__secret"); !ok {
		t.Fatal("expected workonly__secret restored in parentReg")
	}
}

func TestFilterRegistryMCP_RespectsToolExposedAndCapTools(t *testing.T) {
	if got := FilterRegistryMCP(nil, mcp.Config{}, "work", "", "", nil); got != 0 {
		t.Fatalf("nil FilterRegistryMCP = %d, want 0", got)
	}
	reg := tools.NewRegistry(tools.RegistryConfig{})
	reg.Register(stubTool{name: "srv__allow"})
	reg.Register(stubTool{name: "srv__hidden"})
	reg.Register(stubTool{name: "other__tool"})
	for i := 0; i < 210; i++ {
		reg.Register(stubTool{name: fmt.Sprintf("zbulk__t%03d", i)})
	}
	cfg := mcp.Config{
		Servers: []mcp.ServerConfig{
			{Name: "srv", Tools: []string{"allow"}, Frames: []string{"work"}},
			{Name: "other", Frames: []string{"personal"}},
			{Name: "zbulk"},
		},
	}
	var buf bytes.Buffer
	kept := FilterRegistryMCP(reg, cfg, "work", "openrouter", "x-ai/grok-4", &buf)
	if _, ok := reg.Get("srv__hidden"); ok {
		t.Fatal("expected srv__hidden removed by ToolExposed")
	}
	if _, ok := reg.Get("other__tool"); ok {
		t.Fatal("expected other__tool removed as wrong frame")
	}
	if _, ok := reg.Get("srv__allow"); !ok {
		t.Fatal("expected srv__allow retained")
	}
	if len(reg.All()) > 200 {
		t.Fatalf("expected total tools capped <= 200 for grok-4, got %d", len(reg.All()))
	}
	if kept == 0 || !strings.Contains(buf.String(), "dropped") {
		t.Fatalf("expected cap log notice and positive kept MCP tools, kept=%d log=%q", kept, buf.String())
	}
}
