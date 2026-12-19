package runtime

import (
	"context"
	"errors"
	"fmt"
	"io"
	"strings"
	"sync"

	"github.com/georgebuilds/carlos/internal/agent"
	"github.com/georgebuilds/carlos/internal/config"
	"github.com/georgebuilds/carlos/internal/frame"
	"github.com/georgebuilds/carlos/internal/mcp"
	"github.com/georgebuilds/carlos/internal/memory"
	"github.com/georgebuilds/carlos/internal/projectctx"
	"github.com/georgebuilds/carlos/internal/providers"
	"github.com/georgebuilds/carlos/internal/research"
	"github.com/georgebuilds/carlos/internal/skills"
	"github.com/georgebuilds/carlos/internal/skills/skillwire"
	"github.com/georgebuilds/carlos/internal/tools"
)

// AssembleOptions configures unified session/runtime assembly across TUI,
// headless, web, and daemon entry points.
type AssembleOptions struct {
	Config         *config.Config
	ConfigStore    *config.Store
	EnvFrame       string
	FlagFrame      string
	Cwd            string
	Home           string
	BaseDir        string
	Provider       string
	Model          string
	Skills         *skills.Library
	Log            *agent.SQLiteEventLog
	DiagWriter     io.Writer
	SkipMCP        bool
	SkipSkills     bool
	SkipProjectCtx bool
	SkipResearch   bool
	SkipDispatch   bool
}

// SwitchResult captures the refreshed artifacts produced by SwitchFrame or
// SwitchModel.
type SwitchResult struct {
	FrameName     string
	ActiveFrame   *frame.Frame
	Dispatch      *Dispatch
	BaseReg       *tools.Registry
	FrameInfo     agent.FrameInfo
	SystemPrompt  string
	FrameSubtrees map[string]string
}

// Runtime holds the assembled runtime state for a session and provides
// thread-safe live accessors + mid-session SwitchFrame/SwitchModel updates.
type Runtime struct {
	mu sync.RWMutex

	Store           *config.Store
	ActiveFrame     *frame.Frame
	FrameName       string
	FrameResolution frame.Resolution
	FrameResolved   bool
	Dispatch        *Dispatch
	SkillsLib       *skills.Library
	BaseReg         *tools.Registry
	MCPServers      []*mcp.Server
	MCPTools        []tools.Tool
	MCPClose        func()
	MCPCount        int
	FrameInfo       agent.FrameInfo
	SystemPrompt    string
	ProjectCtx      string
	ProjectWarnings []string
	FrameSubtrees   map[string]string
	ResearchEngine  *research.Engine
	Summarizer      memory.Summarizer
	Preflight       research.Preflight

	Cwd        string
	Home       string
	BaseDir    string
	DiagWriter io.Writer
	Log        *agent.SQLiteEventLog

	closeOnce sync.Once
}

// Assemble resolves the active frame FIRST, then constructs dispatch, skills,
// base tool registry, MCP tools, system prompt, research engine, summarizer,
// and preflight in a single consistent order.
func Assemble(ctx context.Context, opts AssembleOptions) (*Runtime, error) {
	cfg := opts.Config
	if cfg == nil && opts.ConfigStore != nil {
		cfg = opts.ConfigStore.Snapshot()
	}
	if cfg == nil {
		return nil, errors.New("runtime.Assemble: config is required")
	}
	diagW := opts.DiagWriter
	if diagW == nil {
		diagW = io.Discard
	}

	// 1. Resolve active frame FIRST so every downstream component (provider,
	//    notes_*, todo_*, skill_use, carlos_about, MCP, frame subtrees, sysprompt)
	//    uses the same resolved frame.
	activeFrame, res, frameOK := ResolveFrame(cfg, FrameInput{
		Env:  opts.EnvFrame,
		Flag: opts.FlagFrame,
		Cwd:  opts.Cwd,
	})
	activeFrameName := ""
	if activeFrame != nil {
		activeFrameName = activeFrame.Name
	}

	// 2. Build provider dispatch against the resolved frame.
	var dispatch *Dispatch
	if !opts.SkipDispatch {
		var err error
		dispatch, err = BuildDispatch(cfg, DispatchOptions{
			Provider: opts.Provider,
			Model:    opts.Model,
		}, activeFrame)
		if err != nil {
			return nil, err
		}
	}

	// 3. Load skills library.
	skillsLib := opts.Skills
	if skillsLib == nil && !opts.SkipSkills {
		skillsLib, _ = skills.LoadFromConfig(cfg, "")
	}

	// 4. Construct base tool registry with resolved active frame.
	regCfg := tools.RegistryConfig{
		BaseDir:     opts.BaseDir,
		Vault:       cfg.Vault,
		Frames:      cfg.Frames,
		ActiveFrame: activeFrameName,
		Providers:   tools.ProviderSummariesFromConfig(cfg.Providers),
		UserName:    cfg.UserName,
		Todos:       cfg.Todos,
		Formatter:   tools.NewFormatter(cfg.Formatter),
		Skills:      skillsLib,
	}
	baseReg := tools.NewRegistry(regCfg)

	// 5. Wire MCP tools for the resolved active frame.
	var (
		mcpServers []*mcp.Server
		mcpClose   func()
		mcpCount   int
		mcpTools   []tools.Tool
	)
	if !opts.SkipMCP {
		mcpServers, mcpClose, mcpCount = WireMCP(ctx, diagW, cfg.MCP, activeFrameName, baseReg)
		for _, t := range baseReg.All() {
			if strings.Contains(t.Name(), mcp.ToolNameSeparator) {
				mcpTools = append(mcpTools, t)
			}
		}
	} else {
		mcpClose = func() {}
	}

	// 6. Load project context.
	var projCtx string
	var projWarnings []string
	if !opts.SkipProjectCtx && opts.Cwd != "" {
		if pc, err := projectctx.LoadFromCwd(opts.Cwd); err == nil && pc != nil {
			projCtx = pc.Combined
			projWarnings = pc.Warnings
		}
	}

	// 7. Build FrameInfo, SystemPrompt, and cross-frame subtrees.
	frameInfo := BuildFrameInfo(cfg, activeFrame, skillsLib)
	sysPrompt := agent.SystemPromptWithFrame(cfg.UserName, opts.Cwd, projCtx, frameInfo)
	subtrees := FrameSubtrees(opts.Home, cfg.Frames)

	// 8. Build ResearchEngine, Summarizer, and Preflight.
	var (
		researchEng *research.Engine
		summarizer  memory.Summarizer
		preflight   research.Preflight
	)
	if !opts.SkipResearch && dispatch != nil {
		researchEng = buildResearchWithProposer(dispatch.Provider, dispatch.Model, baseReg, skillsLib, opts.Log, diagW)
		summarizer = memory.LLMSummarizer{Provider: dispatch.Provider, Model: dispatch.Model}
		preflight = research.Preflight{Provider: dispatch.Provider, Model: dispatch.Model}
	} else if dispatch != nil {
		summarizer = memory.LLMSummarizer{Provider: dispatch.Provider, Model: dispatch.Model}
		preflight = research.Preflight{Provider: dispatch.Provider, Model: dispatch.Model}
	}

	rt := &Runtime{
		Store:           opts.ConfigStore,
		ActiveFrame:     activeFrame,
		FrameName:       activeFrameName,
		FrameResolution: res,
		FrameResolved:   frameOK,
		Dispatch:        dispatch,
		SkillsLib:       skillsLib,
		BaseReg:         baseReg,
		MCPServers:      mcpServers,
		MCPTools:        mcpTools,
		MCPClose:        mcpClose,
		MCPCount:        mcpCount,
		FrameInfo:       frameInfo,
		SystemPrompt:    sysPrompt,
		ProjectCtx:      projCtx,
		ProjectWarnings: projWarnings,
		FrameSubtrees:   subtrees,
		ResearchEngine:  researchEng,
		Summarizer:      summarizer,
		Preflight:       preflight,
		Cwd:             opts.Cwd,
		Home:            opts.Home,
		BaseDir:         opts.BaseDir,
		DiagWriter:      diagW,
		Log:             opts.Log,
	}
	if tool, ok := baseReg.Get("carlos_about"); ok {
		if about, ok := tool.(*tools.CarlosAboutTool); ok {
			about.SetLiveDispatch(rt.LiveIdentity)
		}
	}
	return rt, nil
}

// Close releases MCP server connections owned by this Runtime. Idempotent.
func (rt *Runtime) Close() {
	if rt == nil {
		return
	}
	rt.closeOnce.Do(func() {
		if rt.MCPClose != nil {
			rt.MCPClose()
		}
	})
}

func mcpServerSet(cfg mcp.Config, frameName string) map[string]bool {
	if len(cfg.Servers) == 0 {
		return nil
	}
	allowed := make(map[string]bool)
	for _, sc := range cfg.ForFrame(frameName) {
		allowed[sc.Name] = true
	}
	return allowed
}

func filterMCPToolsForFrame(all []tools.Tool, cfg mcp.Config, frameName string) []tools.Tool {
	if len(all) == 0 {
		return nil
	}
	allowed := mcpServerSet(cfg, frameName)
	var out []tools.Tool
	for _, t := range all {
		if t == nil {
			continue
		}
		name := t.Name()
		if i := strings.Index(name, mcp.ToolNameSeparator); i > 0 {
			if allowed == nil || allowed[name[:i]] {
				out = append(out, t)
			}
		}
	}
	return out
}

// RegistryConfig builds a tools.RegistryConfig from cfg and frameName using
// this Runtime's baseDir, formatter, loaded skills library, and frame-filtered
// MCP tools.
func (rt *Runtime) RegistryConfig(cfg *config.Config, frameName string) tools.RegistryConfig {
	var baseDir string
	var lib *skills.Library
	var mcpTools []tools.Tool
	var syncMCP bool
	if rt != nil {
		rt.mu.RLock()
		baseDir = rt.BaseDir
		lib = rt.SkillsLib
		if len(rt.MCPTools) > 0 {
			mcpTools = append([]tools.Tool(nil), rt.MCPTools...)
			syncMCP = true
		}
		rt.mu.RUnlock()
	}
	if cfg == nil {
		cfg = &config.Config{}
	}
	var (
		filteredMCP    []tools.Tool
		allowedServers map[string]bool
	)
	if syncMCP {
		filteredMCP = filterMCPToolsForFrame(mcpTools, cfg.MCP, frameName)
	} else if len(cfg.MCP.Servers) > 0 {
		allowedServers = mcpServerSet(cfg.MCP, frameName)
	}
	return tools.RegistryConfig{
		BaseDir:           baseDir,
		Vault:             cfg.Vault,
		Frames:            cfg.Frames,
		ActiveFrame:       frameName,
		Providers:         tools.ProviderSummariesFromConfig(cfg.Providers),
		UserName:          cfg.UserName,
		Todos:             cfg.Todos,
		Formatter:         tools.NewFormatter(cfg.Formatter),
		Skills:            lib,
		SyncMCPTools:      syncMCP,
		MCPTools:          filteredMCP,
		MCPAllowedServers: allowedServers,
	}
}

// BuildParentRegistry clones BaseReg, registers the Agent delegation tool for
// sup, and enables bgShell when non-nil.
func (rt *Runtime) BuildParentRegistry(sup *agent.Supervisor, bgShell tools.BackgroundShell) *tools.Registry {
	rt.mu.RLock()
	base := rt.BaseReg
	rt.mu.RUnlock()
	parent := base.Clone()
	if sup != nil {
		parent.Register(agent.NewAgentTool(sup))
	}
	if bgShell != nil {
		tools.EnableBackgroundShell(parent, bgShell)
	}
	return parent
}

// SwitchFrame re-resolves dispatch, base registry (preserving connected MCP
// tools), system prompt, frame subtrees, research engine, summarizer, and
// preflight for newFrameName.
func (rt *Runtime) SwitchFrame(cfg *config.Config, newFrameName string) (*SwitchResult, error) {
	if cfg == nil {
		return nil, errors.New("runtime.SwitchFrame: nil config")
	}
	f := cfg.Frames.Find(newFrameName)
	if f == nil {
		return nil, fmt.Errorf("unknown frame: %s", newFrameName)
	}
	newDispatch, err := BuildDispatch(cfg, DispatchOptions{
		Provider: f.Provider,
		Model:    f.Model,
	}, f)
	if err != nil {
		return nil, fmt.Errorf("rebuild dispatch: %w", err)
	}

	rt.mu.RLock()
	lib := rt.SkillsLib
	cwd := rt.Cwd
	projCtx := rt.ProjectCtx
	home := rt.Home
	log := rt.Log
	diagW := rt.DiagWriter
	hadResearch := rt.ResearchEngine != nil
	rt.mu.RUnlock()

	newInfo := BuildFrameInfo(cfg, f, lib)
	newSys := agent.SystemPromptWithFrame(cfg.UserName, cwd, projCtx, newInfo)
	newSubtrees := FrameSubtrees(home, cfg.Frames)

	newBaseReg := tools.NewRegistry(rt.RegistryConfig(cfg, f.Name))
	if tool, ok := newBaseReg.Get("carlos_about"); ok {
		if about, ok := tool.(*tools.CarlosAboutTool); ok {
			about.SetLiveDispatch(rt.LiveIdentity)
		}
	}

	var newResearch *research.Engine
	if hadResearch {
		newResearch = buildResearchWithProposer(newDispatch.Provider, newDispatch.Model, newBaseReg, lib, log, diagW)
	}
	newSumm := memory.LLMSummarizer{Provider: newDispatch.Provider, Model: newDispatch.Model}
	newPreflight := research.Preflight{Provider: newDispatch.Provider, Model: newDispatch.Model}

	rt.mu.Lock()
	rt.ActiveFrame = f
	rt.FrameName = f.Name
	rt.Dispatch = newDispatch
	rt.BaseReg = newBaseReg
	rt.FrameInfo = newInfo
	rt.SystemPrompt = newSys
	rt.FrameSubtrees = newSubtrees
	rt.ResearchEngine = newResearch
	rt.Summarizer = newSumm
	rt.Preflight = newPreflight
	rt.mu.Unlock()

	return &SwitchResult{
		FrameName:     f.Name,
		ActiveFrame:   f,
		Dispatch:      newDispatch,
		BaseReg:       newBaseReg,
		FrameInfo:     newInfo,
		SystemPrompt:  newSys,
		FrameSubtrees: newSubtrees,
	}, nil
}

// SwitchModel rebuilds dispatch, system prompt, research engine, summarizer,
// and preflight for (reqProvider, reqModel) while preserving the active frame.
func (rt *Runtime) SwitchModel(cfg *config.Config, reqProvider, reqModel string, activeFrame *frame.Frame) (*SwitchResult, error) {
	if cfg == nil {
		return nil, errors.New("runtime.SwitchModel: nil config")
	}
	if strings.TrimSpace(reqModel) == "" {
		return nil, errors.New("model is required (got empty)")
	}
	rt.mu.RLock()
	curDispatch := rt.Dispatch
	curFrame := rt.ActiveFrame
	curFrameName := rt.FrameName
	lib := rt.SkillsLib
	cwd := rt.Cwd
	projCtx := rt.ProjectCtx
	home := rt.Home
	baseReg := rt.BaseReg
	log := rt.Log
	diagW := rt.DiagWriter
	hadResearch := rt.ResearchEngine != nil
	rt.mu.RUnlock()

	provName := strings.TrimSpace(reqProvider)
	if provName == "" && curDispatch != nil {
		provName = curDispatch.Name
	}
	if activeFrame == nil && curFrameName != "" {
		activeFrame = cfg.Frames.Find(curFrameName)
	}
	if activeFrame == nil {
		activeFrame = curFrame
	}

	newDispatch, err := BuildDispatch(cfg, DispatchOptions{
		Provider: provName,
		Model:    strings.TrimSpace(reqModel),
	}, activeFrame)
	if err != nil {
		return nil, fmt.Errorf("rebuild dispatch: %w", err)
	}

	frameName := ""
	if activeFrame != nil {
		frameName = activeFrame.Name
	}
	newInfo := BuildFrameInfo(cfg, activeFrame, lib)
	newSys := agent.SystemPromptWithFrame(cfg.UserName, cwd, projCtx, newInfo)
	newSubtrees := FrameSubtrees(home, cfg.Frames)

	var newResearch *research.Engine
	if hadResearch {
		newResearch = buildResearchWithProposer(newDispatch.Provider, newDispatch.Model, baseReg, lib, log, diagW)
	}
	newSumm := memory.LLMSummarizer{Provider: newDispatch.Provider, Model: newDispatch.Model}
	newPreflight := research.Preflight{Provider: newDispatch.Provider, Model: newDispatch.Model}

	rt.mu.Lock()
	rt.ActiveFrame = activeFrame
	rt.FrameName = frameName
	rt.Dispatch = newDispatch
	rt.FrameInfo = newInfo
	rt.SystemPrompt = newSys
	rt.FrameSubtrees = newSubtrees
	rt.ResearchEngine = newResearch
	rt.Summarizer = newSumm
	rt.Preflight = newPreflight
	rt.mu.Unlock()

	return &SwitchResult{
		FrameName:     frameName,
		ActiveFrame:   activeFrame,
		Dispatch:      newDispatch,
		BaseReg:       baseReg,
		FrameInfo:     newInfo,
		SystemPrompt:  newSys,
		FrameSubtrees: newSubtrees,
	}, nil
}

// LiveIdentity returns the runtime's current (provider, model) pair.
func (rt *Runtime) LiveIdentity() (string, string) {
	if rt == nil {
		return "", ""
	}
	rt.mu.RLock()
	defer rt.mu.RUnlock()
	if rt.Dispatch == nil {
		return "", ""
	}
	return rt.Dispatch.Name, rt.Dispatch.Model
}

// LiveProviderName returns the runtime's current provider name.
func (rt *Runtime) LiveProviderName() string {
	name, _ := rt.LiveIdentity()
	return name
}

// LiveProvider returns the runtime's current provider client.
func (rt *Runtime) LiveProvider() providers.Provider {
	if rt == nil {
		return nil
	}
	rt.mu.RLock()
	d := rt.Dispatch
	rt.mu.RUnlock()
	if d == nil {
		return nil
	}
	return d.Provider
}

// LiveCapabilities returns the current provider's Capabilities.
func (rt *Runtime) LiveCapabilities() providers.Capabilities {
	if rt == nil {
		return providers.Capabilities{}
	}
	rt.mu.RLock()
	d := rt.Dispatch
	rt.mu.RUnlock()
	if d == nil || d.Provider == nil {
		return providers.Capabilities{}
	}
	return d.Provider.Capabilities()
}

// LivePreflight returns the runtime's current research.Preflight snapshot.
func (rt *Runtime) LivePreflight() research.Preflight {
	if rt == nil {
		return research.Preflight{}
	}
	rt.mu.RLock()
	defer rt.mu.RUnlock()
	return rt.Preflight
}

// LiveSummarizer returns a memory.Summarizer that delegates to whichever
// Summarizer is currently active on rt.
func (rt *Runtime) LiveSummarizer() memory.Summarizer {
	return liveSummarizer{rt: rt}
}

type liveSummarizer struct{ rt *Runtime }

func (l liveSummarizer) Summarize(ctx context.Context, msgs []providers.Message) (string, int, error) {
	if l.rt == nil {
		return "", 0, errors.New("runtime: nil summarizer")
	}
	l.rt.mu.RLock()
	s := l.rt.Summarizer
	l.rt.mu.RUnlock()
	if s == nil {
		return "", 0, errors.New("runtime: summarizer not configured")
	}
	return s.Summarize(ctx, msgs)
}

// LiveResearchEngine returns a research wrapper whose Run and Spawn methods
// delegate to whichever *research.Engine is currently active on rt.
func (rt *Runtime) LiveResearchEngine() *LiveResearch {
	return &LiveResearch{rt: rt}
}

// LiveResearch wraps *Runtime so chat.ResearchEngine and SpawnResearch always
// read the post-swap *research.Engine.
type LiveResearch struct{ rt *Runtime }

// Engine returns the currently active *research.Engine snapshot.
func (l *LiveResearch) Engine() *research.Engine {
	if l == nil || l.rt == nil {
		return nil
	}
	l.rt.mu.RLock()
	defer l.rt.mu.RUnlock()
	return l.rt.ResearchEngine
}

// Run satisfies chat.ResearchEngine against the live engine snapshot.
func (l *LiveResearch) Run(ctx context.Context, question string) (*research.Report, error) {
	eng := l.Engine()
	if eng == nil {
		return nil, errors.New("runtime: research engine not wired")
	}
	return eng.Run(ctx, question)
}

// Spawn starts an async research run using the live engine snapshot.
func (l *LiveResearch) Spawn(ctx context.Context, log research.ResearchLog, question string) (string, <-chan research.ResearchResult, error) {
	return research.SpawnResearch(ctx, log, l.Engine(), question)
}

// BuildResearchEngine constructs a *research.Engine from provider, model, and
// reg's web_search + web_fetch tools. Returns nil if either is missing.
func BuildResearchEngine(provider providers.Provider, model string, reg *tools.Registry) *research.Engine {
	if provider == nil || reg == nil {
		return nil
	}
	wsRaw, ok := reg.Get("web_search")
	if !ok {
		return nil
	}
	ws, ok := wsRaw.(*tools.WebSearchTool)
	if !ok || ws.Backend == nil {
		return nil
	}
	wfRaw, ok := reg.Get("web_fetch")
	if !ok {
		return nil
	}
	wf, ok := wfRaw.(*tools.WebFetchTool)
	if !ok {
		return nil
	}
	return &research.Engine{
		Provider:        provider,
		Model:           model,
		Search:          ws.Backend,
		Fetcher:         &research.WebFetchAdapter{Tool: wf},
		MaxSubQueries:   research.DefaultMaxSubQueries,
		SourcesPerQuery: research.DefaultSourcesPerQuery,
	}
}

func buildResearchWithProposer(
	provider providers.Provider,
	model string,
	reg *tools.Registry,
	lib *skills.Library,
	log *agent.SQLiteEventLog,
	diagW io.Writer,
) *research.Engine {
	eng := BuildResearchEngine(provider, model, reg)
	if eng != nil && log != nil {
		var existing []string
		if lib != nil {
			existing = lib.Descriptions()
		}
		eng.SkillProposer = skillwire.NewResearchSkillProposer(
			log, skills.NewInducer(provider), model, existing,
			func(msg string) { fmt.Fprintln(diagW, "[research-induction] "+msg) },
		)
	}
	return eng
}
