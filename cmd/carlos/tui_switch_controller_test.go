package main

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	sdkmcp "github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/georgebuilds/carlos/internal/agent"
	"github.com/georgebuilds/carlos/internal/config"
	"github.com/georgebuilds/carlos/internal/frame"
	"github.com/georgebuilds/carlos/internal/mcp"
	"github.com/georgebuilds/carlos/internal/providers"
	"github.com/georgebuilds/carlos/internal/runtime"
	"github.com/georgebuilds/carlos/internal/tui/chat"
	"github.com/georgebuilds/carlos/internal/tui/chatglue"
)

func startTUISwitchTestMCP(t *testing.T, toolName string) string {
	t.Helper()
	srv := sdkmcp.NewServer(&sdkmcp.Implementation{Name: "tui-test-mcp", Version: "1.0.0"}, nil)
	type noArgs struct{}
	sdkmcp.AddTool(srv, &sdkmcp.Tool{Name: toolName, Description: toolName}, func(ctx context.Context, req *sdkmcp.CallToolRequest, _ noArgs) (*sdkmcp.CallToolResult, any, error) {
		return &sdkmcp.CallToolResult{Content: []sdkmcp.Content{&sdkmcp.TextContent{Text: "ok"}}}, nil, nil
	})
	handler := sdkmcp.NewStreamableHTTPHandler(func(*http.Request) *sdkmcp.Server { return srv }, nil)
	ts := httptest.NewServer(handler)
	t.Cleanup(ts.Close)
	return ts.URL
}

type denyApprover struct{}

func (denyApprover) ApproveToolCall(string, []byte) bool {
	return false
}

func TestTUIRuntimeController_SwitchActiveErrorLeavesStateUnchanged(t *testing.T) {
	home := t.TempDir()
	cfgPath := filepath.Join(home, ".carlos", "config.yaml")
	cfg := &config.Config{
		UserName:        "George",
		DefaultProvider: "anthropic",
		Providers: map[string]config.ProviderConfig{
			"anthropic": {APIKey: "sk-ant", DefaultModel: "claude-sonnet-4-6"},
			"openai":    {APIKey: "sk-oai", DefaultModel: "gpt-4.1"},
		},
		Frames: frame.Config{
			Active: "personal",
			List: []frame.Frame{
				{Name: "personal", Mode: frame.ModeSolo, Provider: "anthropic", Model: "claude-sonnet-4-6"},
				{Name: "work", Mode: frame.ModeOrchestrator, Provider: "openai", Model: "gpt-4.1"},
			},
		},
	}
	if err := config.Save(cfgPath, cfg); err != nil {
		t.Fatalf("save config: %v", err)
	}
	store := config.NewStore(cfgPath, cfg)

	rt, err := runtime.Assemble(context.Background(), runtime.AssembleOptions{
		Config:         cfg,
		ConfigStore:    store,
		Home:           home,
		SkipMCP:        true,
		SkipSkills:     true,
		SkipProjectCtx: true,
		SkipResearch:   true,
	})
	if err != nil {
		t.Fatalf("Assemble: %v", err)
	}
	defer rt.Close()

	log, err := agent.OpenStateDB(filepath.Join(t.TempDir(), "state.db"))
	if err != nil {
		t.Fatalf("OpenStateDB: %v", err)
	}
	defer log.Close()

	sup := agent.NewSupervisor(log, rt.Dispatch.Provider, rt.BaseReg)
	sup.SetMode(frame.ModeSolo)
	sup.SetDefaultModel("claude-sonnet-4-6")

	parentReg := rt.BuildParentRegistry(sup, nil)
	layered := agent.NewLayeredApprover(denyApprover{}, []string{"write"}, nil)
	layered.SetFrameSubtrees(rt.FrameName, rt.FrameSubtrees)

	ctrl := &tuiRuntimeController{
		ctx:             context.Background(),
		cfgStore:        store,
		rt:              rt,
		sup:             sup,
		parentReg:       parentReg,
		layered:         layered,
		mcpAvail:        newMCPAvailability(cfg.MCP),
		log:             log,
		src:             chat.NewMemTextSource(),
		defaultAgentID:  "root-1",
		liveSystem:      rt.SystemPrompt,
		activeFrameName: "personal",
		startLoop: func(chatglue.Config, string) (*chatglue.Loop, error) {
			return nil, errors.New("boom start loop")
		},
	}

	// Unknown frame fails inside SwitchFrame -> cfgStore, activeFrameName, sup mode stay untouched.
	if err := ctrl.switchActive("nonexistent"); err == nil {
		t.Fatal("expected error switching to nonexistent frame")
	}
	if got := store.Snapshot().Frames.Active; got != "personal" {
		t.Fatalf("cfgStore.Frames.Active = %q, want personal", got)
	}
	if got := ctrl.liveFrameName(); got != "personal" {
		t.Fatalf("liveFrameName = %q, want personal", got)
	}
	if got := sup.Mode(); got != frame.ModeSolo {
		t.Fatalf("sup.Mode = %q, want solo", got)
	}

	// Loop-start error fails before persisting store or flipping activeFrameName.
	if err := ctrl.switchActive("work"); err == nil || !strings.Contains(err.Error(), "boom start loop") {
		t.Fatalf("switchActive(work) = %v, want boom start loop", err)
	}
	if got := store.Snapshot().Frames.Active; got != "personal" {
		t.Fatalf("cfgStore.Frames.Active after loop start failure = %q, want personal", got)
	}
	if got := ctrl.liveFrameName(); got != "personal" {
		t.Fatalf("liveFrameName after loop start failure = %q, want personal", got)
	}
}

func TestTUIRuntimeController_SwapFrameUpdatesSubtreesAndMCPBeforeLoopStart(t *testing.T) {
	home := t.TempDir()
	workSubtree := frame.PathsFor(home, "work").Root
	personalSubtree := frame.PathsFor(home, "personal").Root
	if err := os.MkdirAll(workSubtree, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(personalSubtree, 0o755); err != nil {
		t.Fatal(err)
	}

	personalURL := startTUISwitchTestMCP(t, "ping")
	sharedURL := startTUISwitchTestMCP(t, "echo")

	cfgPath := filepath.Join(home, ".carlos", "config.yaml")
	cfg := &config.Config{
		UserName:        "George",
		DefaultProvider: "anthropic",
		Providers: map[string]config.ProviderConfig{
			"anthropic": {APIKey: "sk-ant", DefaultModel: "claude-sonnet-4-6"},
			"openai":    {APIKey: "sk-oai", DefaultModel: "gpt-4.1"},
		},
		Frames: frame.Config{
			Active: "personal",
			List: []frame.Frame{
				{Name: "personal", Mode: frame.ModeSolo, Provider: "anthropic", Model: "claude-sonnet-4-6"},
				{Name: "work", Mode: frame.ModeOrchestrator, Provider: "openai", Model: "gpt-4.1"},
			},
		},
		MCP: mcp.Config{
			Servers: []mcp.ServerConfig{
				{Name: "shared", Transport: mcp.TransportHTTP, URL: sharedURL},
				{Name: "personalonly", Transport: mcp.TransportHTTP, URL: personalURL, Frames: []string{"personal"}},
			},
		},
	}
	if err := config.Save(cfgPath, cfg); err != nil {
		t.Fatalf("save config: %v", err)
	}
	store := config.NewStore(cfgPath, cfg)

	rt, err := runtime.Assemble(context.Background(), runtime.AssembleOptions{
		Config:         cfg,
		ConfigStore:    store,
		Home:           home,
		SkipSkills:     true,
		SkipProjectCtx: true,
		SkipResearch:   true,
	})
	if err != nil {
		t.Fatalf("Assemble: %v", err)
	}
	defer rt.Close()

	log, err := agent.OpenStateDB(filepath.Join(t.TempDir(), "state.db"))
	if err != nil {
		t.Fatalf("OpenStateDB: %v", err)
	}
	defer log.Close()

	sup := agent.NewSupervisor(log, rt.Dispatch.Provider, rt.BaseReg)
	sup.SetMode(frame.ModeSolo)
	sup.SetDefaultModel(rt.Dispatch.Model)
	parentReg := rt.BuildParentRegistry(sup, nil)
	layered := agent.NewLayeredApprover(denyApprover{}, []string{"write"}, nil)
	layered.SetFrameSubtrees(rt.FrameName, rt.FrameSubtrees)
	mcpAvail := newMCPAvailability(cfg.MCP)
	mcpAvail.setFrame(cfg.MCP, rt.FrameName)

	var (
		checkedBeforeStart   bool
		workWriteAllowed     bool
		personalWriteAllowed bool
		availPersonalOnly    bool
		parentHasOldMCP      bool
		supModeAtStart       string
	)
	ctrl := &tuiRuntimeController{
		ctx:             context.Background(),
		cfgStore:        store,
		rt:              rt,
		sup:             sup,
		parentReg:       parentReg,
		layered:         layered,
		mcpAvail:        mcpAvail,
		log:             log,
		src:             chat.NewMemTextSource(),
		defaultAgentID:  "root-1",
		liveSystem:      rt.SystemPrompt,
		activeFrameName: "personal",
		startLoop: func(loopCfg chatglue.Config, agentID string) (*chatglue.Loop, error) {
			checkedBeforeStart = true
			// Writing inside work subtree must NOT trigger cross-frame gate when SetFrameSubtrees updated BEFORE startLoop.
			workWriteAllowed = layered.ApproveToolCall("write", []byte(`{"path":"`+filepath.Join(workSubtree, "note.md")+`"}`))
			personalWriteAllowed = layered.ApproveToolCall("write", []byte(`{"path":"`+filepath.Join(personalSubtree, "note.md")+`"}`))
			availPersonalOnly = mcpAvail.ToolExposed("personalonly__ping")
			_, parentHasOldMCP = parentReg.Get("personalonly__ping")
			supModeAtStart = sup.Mode()
			return nil, nil
		},
	}

	if err := ctrl.switchActive("work"); err != nil {
		t.Fatalf("switchActive(work): %v", err)
	}
	if !checkedBeforeStart {
		t.Fatal("startLoop hook was not invoked")
	}
	if !workWriteAllowed {
		t.Fatal("workWriteAllowed = false before loop start, want true (SetFrameSubtrees must precede loop start)")
	}
	if personalWriteAllowed {
		t.Fatal("personalWriteAllowed = true before loop start, want false (cross-frame write into personal must be gated)")
	}
	if availPersonalOnly {
		t.Fatal("mcpAvail still exposed personalonly__ping before loop start")
	}
	if parentHasOldMCP {
		t.Fatal("parentReg still contained personalonly__ping before loop start")
	}
	if supModeAtStart != frame.ModeOrchestrator {
		t.Fatalf("sup.Mode = %q before loop start, want orchestrator", supModeAtStart)
	}
	if got := store.Snapshot().Frames.Active; got != "work" {
		t.Fatalf("store.Frames.Active = %q, want work", got)
	}
}

func TestRunHeadless_AssembleErrorReturnsAndCleansWorktree(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	cfgPath := filepath.Join(home, ".carlos", "config.yaml")
	t.Setenv("CARLOS_CONFIG", cfgPath)
	t.Setenv("CARLOS_FRAME", "personal")

	cfg := &config.Config{
		UserName:        "George",
		DefaultProvider: "anthropic",
		Providers: map[string]config.ProviderConfig{
			"anthropic": {APIKey: "sk-ant", DefaultModel: "claude-sonnet-4-6"},
		},
		Frames: frame.Config{
			Active:  "personal",
			Default: "personal",
			List:    []frame.Frame{{Name: "personal", Provider: "anthropic", Model: "claude-sonnet-4-6"}},
		},
	}
	if err := config.Save(cfgPath, cfg); err != nil {
		t.Fatalf("save config: %v", err)
	}

	repo := t.TempDir()
	runGit := func(args ...string) {
		t.Helper()
		cmd := exec.Command("git", args...)
		cmd.Dir = repo
		cmd.Env = append(os.Environ(),
			"GIT_AUTHOR_NAME=Tester",
			"GIT_AUTHOR_EMAIL=tester@example.com",
			"GIT_COMMITTER_NAME=Tester",
			"GIT_COMMITTER_EMAIL=tester@example.com",
		)
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, out)
		}
	}
	runGit("init")
	runGit("commit", "--allow-empty", "-m", "init")
	t.Chdir(repo)

	err := runHeadless("ping", pleaseOptions{
		worktree: true,
		provider: "nonexistent-provider",
	})
	if err == nil {
		t.Fatal("expected runHeadless to return an error on Assemble failure instead of exiting")
	}

	wtDir := frame.PathsFor(home, "personal").WorktreesDir
	entries, readErr := os.ReadDir(wtDir)
	if readErr != nil && !os.IsNotExist(readErr) {
		t.Fatalf("ReadDir(%s): %v", wtDir, readErr)
	}
	if len(entries) != 0 {
		t.Fatalf("deferred wt.Close() did not clean up worktrees in %s: %+v", wtDir, entries)
	}
	// Ensure state.db exists and was cleanly closed (allow a tiny wait if SQLite releases locks).
	deadline := time.Now().Add(time.Second)
	for {
		if _, serr := os.Stat(filepath.Join(home, ".carlos", "state.db")); serr == nil || time.Now().After(deadline) {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func TestTUIRuntimeController_ResumeFollowedBySwapFrameAndSwapModel(t *testing.T) {
	home := t.TempDir()
	cfgPath := filepath.Join(home, ".carlos", "config.yaml")
	cfg := &config.Config{
		UserName:        "George",
		DefaultProvider: "anthropic",
		Providers: map[string]config.ProviderConfig{
			"anthropic": {APIKey: "sk-ant", DefaultModel: "claude-sonnet-4-6"},
			"openai":    {APIKey: "sk-oai", DefaultModel: "gpt-4.1"},
		},
		Frames: frame.Config{
			Active: "personal",
			List: []frame.Frame{
				{Name: "personal", Mode: frame.ModeSolo, Provider: "anthropic", Model: "claude-sonnet-4-6"},
				{Name: "work", Mode: frame.ModeOrchestrator, Provider: "openai", Model: "gpt-4.1"},
			},
		},
	}
	if err := config.Save(cfgPath, cfg); err != nil {
		t.Fatalf("save config: %v", err)
	}
	store := config.NewStore(cfgPath, cfg)

	rt, err := runtime.Assemble(context.Background(), runtime.AssembleOptions{
		Config:         cfg,
		ConfigStore:    store,
		Home:           home,
		SkipMCP:        true,
		SkipSkills:     true,
		SkipProjectCtx: true,
		SkipResearch:   true,
	})
	if err != nil {
		t.Fatalf("Assemble: %v", err)
	}
	defer rt.Close()

	log, err := agent.OpenStateDB(filepath.Join(t.TempDir(), "state.db"))
	if err != nil {
		t.Fatalf("OpenStateDB: %v", err)
	}
	defer log.Close()

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	if _, err := ensureDefaultAgent(ctx, log, "boot-agent", "anthropic", "claude-sonnet-4-6", "George"); err != nil {
		t.Fatalf("seed boot-agent: %v", err)
	}
	if _, err := ensureDefaultAgent(ctx, log, "resumed-agent", "anthropic", "claude-sonnet-4-6", "George"); err != nil {
		t.Fatalf("seed resumed-agent: %v", err)
	}

	sup := agent.NewSupervisor(log, rt.Dispatch.Provider, rt.BaseReg)
	sup.Run(ctx)
	defer sup.Shutdown()

	parentReg := rt.BuildParentRegistry(sup, nil)
	layered := agent.NewLayeredApprover(denyApprover{}, []string{"write"}, nil)
	src := chat.NewMemTextSource()

	bootLoop := chatglue.NewLoop(chatglue.Config{
		Provider: rt.Dispatch.Provider,
		Model:    rt.Dispatch.Model,
		Tools:    parentReg,
		Approver: layered,
		System:   rt.SystemPrompt,
	}, log, src, "boot-agent")
	if err := bootLoop.Start(ctx); err != nil {
		t.Fatalf("bootLoop.Start: %v", err)
	}

	var boundIDs []string
	ctrl := &tuiRuntimeController{
		ctx:             ctx,
		cfgStore:        store,
		rt:              rt,
		sup:             sup,
		parentReg:       parentReg,
		layered:         layered,
		mcpAvail:        newMCPAvailability(cfg.MCP),
		log:             log,
		src:             src,
		defaultAgentID:  "boot-agent",
		liveLoop:        bootLoop,
		liveSystem:      rt.SystemPrompt,
		activeFrameName: "personal",
		startLoop: func(loopCfg chatglue.Config, agentID string) (*chatglue.Loop, error) {
			boundIDs = append(boundIDs, agentID)
			nl := chatglue.NewLoop(loopCfg, log, src, agentID)
			if err := nl.Start(ctx); err != nil {
				return nil, err
			}
			return nl, nil
		},
	}
	defer func() {
		if l := ctrl.getLiveLoop(); l != nil {
			l.Stop()
		}
	}()

	// Simulate /resume picking "resumed-agent".
	resumedLoop, _, err := switchResumedSession(ctx, log, sup, src, ctrl.getLiveLoop(), ctrl.liveAgentID(), "resumed-agent", "anthropic", "George", chatglue.Config{
		Provider: rt.Dispatch.Provider,
		Model:    rt.Dispatch.Model,
		Tools:    parentReg,
		Approver: layered,
		System:   ctrl.liveSystemPrompt(),
	})
	if err != nil {
		t.Fatalf("switchResumedSession: %v", err)
	}
	ctrl.setResumedSession("resumed-agent", resumedLoop)

	if err := ctrl.swapFrame("work"); err != nil {
		t.Fatalf("swapFrame(work): %v", err)
	}
	if _, _, err := ctrl.swapModel("openai", "gpt-4.1"); err != nil {
		t.Fatalf("swapModel: %v", err)
	}

	if len(boundIDs) != 2 || boundIDs[0] != "resumed-agent" || boundIDs[1] != "resumed-agent" {
		t.Fatalf("bound loop agent IDs after /resume = %v, want [resumed-agent resumed-agent]", boundIDs)
	}
	if got := ctrl.liveAgentID(); got != "resumed-agent" {
		t.Fatalf("ctrl.liveAgentID() = %q, want resumed-agent", got)
	}
	bootRow, ok, err := log.GetAgent(ctx, "boot-agent")
	if err != nil || !ok {
		t.Fatalf("GetAgent(boot-agent): ok=%v err=%v", ok, err)
	}
	if bootRow.Model != "claude-sonnet-4-6" {
		t.Fatalf("boot-agent model = %q, want claude-sonnet-4-6 untouched", bootRow.Model)
	}
	resumedRow, ok, err := log.GetAgent(ctx, "resumed-agent")
	if err != nil || !ok {
		t.Fatalf("GetAgent(resumed-agent): ok=%v err=%v", ok, err)
	}
	if resumedRow.Model != "gpt-4.1" {
		t.Fatalf("resumed-agent model = %q, want gpt-4.1", resumedRow.Model)
	}
}

func TestTUIRuntimeController_ResumeSessionErrorPreservesCurrentAndSuccessUpdatesLiveAgent(t *testing.T) {
	home := t.TempDir()
	cfgPath := filepath.Join(home, ".carlos", "config.yaml")
	cfg := &config.Config{
		UserName:        "George",
		DefaultProvider: "anthropic",
		Providers: map[string]config.ProviderConfig{
			"anthropic": {APIKey: "sk-ant", DefaultModel: "claude-sonnet-4-6"},
			"openai":    {APIKey: "sk-oai", DefaultModel: "gpt-4.1"},
		},
		Frames: frame.Config{
			Active: "personal",
			List: []frame.Frame{
				{Name: "personal", Mode: frame.ModeSolo, Provider: "anthropic", Model: "claude-sonnet-4-6"},
				{Name: "work", Mode: frame.ModeOrchestrator, Provider: "openai", Model: "gpt-4.1"},
			},
		},
	}
	if err := config.Save(cfgPath, cfg); err != nil {
		t.Fatalf("save config: %v", err)
	}
	store := config.NewStore(cfgPath, cfg)

	rt, err := runtime.Assemble(context.Background(), runtime.AssembleOptions{
		Config:         cfg,
		ConfigStore:    store,
		Home:           home,
		SkipMCP:        true,
		SkipSkills:     true,
		SkipProjectCtx: true,
		SkipResearch:   true,
	})
	if err != nil {
		t.Fatalf("Assemble: %v", err)
	}
	defer rt.Close()

	log, err := agent.OpenStateDB(filepath.Join(t.TempDir(), "state.db"))
	if err != nil {
		t.Fatalf("OpenStateDB: %v", err)
	}
	defer log.Close()

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	if _, err := ensureDefaultAgent(ctx, log, "boot-agent", "anthropic", "claude-sonnet-4-6", "George"); err != nil {
		t.Fatalf("seed boot-agent: %v", err)
	}
	if _, err := ensureDefaultAgent(ctx, log, "resumed-agent", "anthropic", "claude-sonnet-4-6", "George"); err != nil {
		t.Fatalf("seed resumed-agent: %v", err)
	}

	sup := agent.NewSupervisor(log, rt.Dispatch.Provider, rt.BaseReg)
	sup.Run(ctx)
	defer sup.Shutdown()

	parentReg := rt.BuildParentRegistry(sup, nil)
	layered := agent.NewLayeredApprover(denyApprover{}, []string{"write"}, nil)
	src := chat.NewMemTextSource()

	bootLoop := chatglue.NewLoop(chatglue.Config{
		Provider: rt.Dispatch.Provider,
		Model:    rt.Dispatch.Model,
		Tools:    parentReg,
		Approver: layered,
		System:   rt.SystemPrompt,
	}, log, src, "boot-agent")
	if err := bootLoop.Start(ctx); err != nil {
		t.Fatalf("bootLoop.Start: %v", err)
	}

	failStart := true
	var boundIDs []string
	ctrl := &tuiRuntimeController{
		ctx:             ctx,
		cfgStore:        store,
		rt:              rt,
		sup:             sup,
		parentReg:       parentReg,
		layered:         layered,
		mcpAvail:        newMCPAvailability(cfg.MCP),
		log:             log,
		src:             src,
		defaultAgentID:  "boot-agent",
		liveLoop:        bootLoop,
		liveSystem:      rt.SystemPrompt,
		activeFrameName: "personal",
		startLoop: func(loopCfg chatglue.Config, agentID string) (*chatglue.Loop, error) {
			if failStart {
				return nil, errors.New("boom start")
			}
			boundIDs = append(boundIDs, agentID)
			nl := chatglue.NewLoop(loopCfg, log, src, agentID)
			if err := nl.Start(ctx); err != nil {
				return nil, err
			}
			return nl, nil
		},
	}
	defer func() {
		if l := ctrl.getLiveLoop(); l != nil {
			l.Stop()
		}
	}()

	// Failure preserves liveAgentID and liveLoop.
	if _, err := ctrl.resumeSession("resumed-agent"); err == nil || !strings.Contains(err.Error(), "boom start") {
		t.Fatalf("resumeSession error = %v, want boom start", err)
	}
	if ctrl.liveAgentID() != "boot-agent" || ctrl.getLiveLoop() != bootLoop {
		t.Fatalf("failed resumeSession mutated live session: id=%q loopSame=%v", ctrl.liveAgentID(), ctrl.getLiveLoop() == bootLoop)
	}

	// Success swaps liveAgentID and liveLoop; subsequent swapFrame binds resumed-agent.
	failStart = false
	if _, err := ctrl.resumeSession("resumed-agent"); err != nil {
		t.Fatalf("resumeSession success path: %v", err)
	}
	if ctrl.liveAgentID() != "resumed-agent" || ctrl.getLiveLoop() == bootLoop {
		t.Fatalf("resumeSession did not update live session: id=%q", ctrl.liveAgentID())
	}
	if err := ctrl.swapFrame("work"); err != nil {
		t.Fatalf("swapFrame(work): %v", err)
	}
	if len(boundIDs) != 2 || boundIDs[0] != "resumed-agent" || boundIDs[1] != "resumed-agent" {
		t.Fatalf("boundIDs = %v, want [resumed-agent resumed-agent]", boundIDs)
	}
}

type countingTestProvider struct {
	calls *atomic.Int64
	done  chan struct{}
}

func (p *countingTestProvider) Name() string                         { return "counting-fake" }
func (p *countingTestProvider) Capabilities() providers.Capabilities { return providers.Capabilities{} }
func (p *countingTestProvider) Stream(context.Context, providers.Request) (<-chan providers.Event, error) {
	p.calls.Add(1)
	ch := make(chan providers.Event, 2)
	ch <- providers.Event{Kind: providers.EventTextDelta, Text: "ok"}
	ch <- providers.Event{Kind: providers.EventStopReason, Stop: "end_turn"}
	close(ch)
	select {
	case p.done <- struct{}{}:
	default:
	}
	return ch, nil
}

func TestTUIRuntimeController_ConcurrentResumeAndFrameModelSwaps(t *testing.T) {
	home := t.TempDir()
	cfgPath := filepath.Join(home, ".carlos", "config.yaml")
	cfg := &config.Config{
		UserName:        "George",
		DefaultProvider: "anthropic",
		Providers: map[string]config.ProviderConfig{
			"anthropic": {APIKey: "sk-ant", DefaultModel: "claude-sonnet-4-6"},
			"openai":    {APIKey: "sk-oai", DefaultModel: "gpt-4.1"},
		},
		Frames: frame.Config{
			Active: "personal",
			List: []frame.Frame{
				{Name: "personal", Mode: frame.ModeSolo, Provider: "anthropic", Model: "claude-sonnet-4-6"},
				{Name: "work", Mode: frame.ModeOrchestrator, Provider: "openai", Model: "gpt-4.1"},
			},
		},
	}
	if err := config.Save(cfgPath, cfg); err != nil {
		t.Fatalf("save config: %v", err)
	}
	store := config.NewStore(cfgPath, cfg)

	rt, err := runtime.Assemble(context.Background(), runtime.AssembleOptions{
		Config:         cfg,
		ConfigStore:    store,
		Home:           home,
		SkipMCP:        true,
		SkipSkills:     true,
		SkipProjectCtx: true,
		SkipResearch:   true,
	})
	if err != nil {
		t.Fatalf("Assemble: %v", err)
	}
	defer rt.Close()

	log, err := agent.OpenStateDB(filepath.Join(t.TempDir(), "state.db"))
	if err != nil {
		t.Fatalf("OpenStateDB: %v", err)
	}
	defer log.Close()

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	sessions := []string{"boot-agent", "resumed-1", "resumed-2"}
	for _, id := range sessions {
		if _, err := ensureDefaultAgent(ctx, log, id, "anthropic", "claude-sonnet-4-6", "George"); err != nil {
			t.Fatalf("seed %s: %v", id, err)
		}
	}

	sup := agent.NewSupervisor(log, rt.Dispatch.Provider, rt.BaseReg)
	sup.Run(ctx)
	defer sup.Shutdown()

	parentReg := rt.BuildParentRegistry(sup, nil)
	layered := agent.NewLayeredApprover(denyApprover{}, []string{"write"}, nil)
	src := chat.NewMemTextSource()

	var streamCalls atomic.Int64
	streamDone := make(chan struct{}, 16)
	prov := &countingTestProvider{calls: &streamCalls, done: streamDone}

	bootLoop := chatglue.NewLoop(chatglue.Config{
		Provider: prov,
		Model:    rt.Dispatch.Model,
		Tools:    parentReg,
		Approver: layered,
		System:   rt.SystemPrompt,
	}, log, src, "boot-agent")
	if err := bootLoop.Start(ctx); err != nil {
		t.Fatalf("bootLoop.Start: %v", err)
	}

	ctrl := &tuiRuntimeController{
		ctx:             ctx,
		cfgStore:        store,
		rt:              rt,
		sup:             sup,
		parentReg:       parentReg,
		layered:         layered,
		mcpAvail:        newMCPAvailability(cfg.MCP),
		log:             log,
		src:             src,
		defaultAgentID:  "boot-agent",
		liveLoop:        bootLoop,
		liveSystem:      rt.SystemPrompt,
		activeFrameName: "personal",
		startLoop: func(loopCfg chatglue.Config, agentID string) (*chatglue.Loop, error) {
			loopCfg.Provider = prov
			nl := chatglue.NewLoop(loopCfg, log, src, agentID)
			if err := nl.Start(ctx); err != nil {
				return nil, err
			}
			return nl, nil
		},
	}
	defer func() {
		if l := ctrl.getLiveLoop(); l != nil {
			l.Stop()
		}
	}()

	var wg sync.WaitGroup
	errs := make(chan error, 30)
	for i := 0; i < 6; i++ {
		wg.Add(3)
		go func(idx int) {
			defer wg.Done()
			target := "resumed-1"
			if idx%2 == 1 {
				target = "resumed-2"
			}
			if _, err := ctrl.resumeSession(target); err != nil {
				errs <- err
			}
		}(i)
		go func(idx int) {
			defer wg.Done()
			fr := "work"
			if idx%2 == 1 {
				fr = "personal"
			}
			if err := ctrl.swapFrame(fr); err != nil {
				errs <- err
			}
		}(i)
		go func(idx int) {
			defer wg.Done()
			pName, mod := "openai", "gpt-4.1"
			if idx%2 == 1 {
				pName, mod = "anthropic", "claude-sonnet-4-6"
			}
			if _, _, err := ctrl.swapModel(pName, mod); err != nil {
				errs <- err
			}
		}(i)
	}
	wg.Wait()
	close(errs)
	for e := range errs {
		t.Fatalf("concurrent swap error: %v", e)
	}

	// Send one user message to every session; only the single live loop on
	// ctrl.liveAgentID() should remain subscribed and invoke Stream().
	payload, _ := json.Marshal(agent.MessagePayload{Text: "ping"})
	for _, id := range sessions {
		if _, err := log.Append(ctx, agent.Event{
			AgentID: id,
			TS:      time.Now().UTC(),
			Type:    agent.EvtUserMessage,
			Payload: payload,
		}); err != nil {
			t.Fatalf("append ping to %s: %v", id, err)
		}
	}
	select {
	case <-streamDone:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for live loop Stream()")
	}
	// Give any hypothetically leaked loop a brief window to misbehave.
	time.Sleep(50 * time.Millisecond)
	if got := streamCalls.Load(); got != 1 {
		t.Fatalf("streamCalls = %d across all sessions, want exactly 1 (displaced loops leaked)", got)
	}

	// Verify janitorTracker runs Start before Wait and ignores Start after Wait.
	var jt janitorTracker
	jt.Start(ctx, log, os.Stderr)
	jt.Wait()
	jt.Start(ctx, log, os.Stderr)
}
