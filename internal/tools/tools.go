package tools

import (
	"context"
	"errors"
	"slices"
	"sync"

	"github.com/georgebuilds/carlos/internal/config"
	"github.com/georgebuilds/carlos/internal/frame"
	"github.com/georgebuilds/carlos/internal/notes"
	"github.com/georgebuilds/carlos/internal/skills"
)

type Tool interface {
	Name() string
	Description() string
	Schema() []byte
	Execute(ctx context.Context, input []byte) ([]byte, error)
}

type Registry struct {
	mu    sync.RWMutex
	tools map[string]Tool
	notes *notesEnv
	todos *todoEnv
}

// NewEmptyRegistry constructs an empty Registry with no pre-registered tools.
func NewEmptyRegistry() *Registry {
	return &Registry{tools: make(map[string]Tool)}
}

func (r *Registry) Register(t Tool) {
	if r == nil || t == nil {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.tools == nil {
		r.tools = make(map[string]Tool)
	}
	r.tools[t.Name()] = t
}

func (r *Registry) Get(name string) (Tool, bool) {
	if r == nil {
		return nil, false
	}
	r.mu.RLock()
	defer r.mu.RUnlock()
	t, ok := r.tools[name]
	return t, ok
}

func (r *Registry) Execute(ctx context.Context, name string, input []byte) ([]byte, error) {
	t, ok := r.Get(name)
	if !ok {
		return nil, errors.New("tools: unknown tool: " + name)
	}
	return t.Execute(ctx, input)
}

// All returns every registered tool in deterministic name order. Useful
// for callers that need to expose the tool list to a provider (e.g.
// Anthropic's `tools` array on /v1/messages).
func (r *Registry) All() []Tool {
	if r == nil {
		return nil
	}
	r.mu.RLock()
	out := make([]Tool, 0, len(r.tools))
	for _, t := range r.tools {
		out = append(out, t)
	}
	r.mu.RUnlock()
	// Sort by name so the order is stable across processes (map
	// iteration is randomized in Go).
	for i := 1; i < len(out); i++ {
		for j := i; j > 0 && out[j-1].Name() > out[j].Name(); j-- {
			out[j-1], out[j] = out[j], out[j-1]
		}
	}
	return out
}

// Clone returns a shallow copy of the Registry containing all currently
// registered tools. Rebinding the clone does not mutate the source registry's
// notes/todo envs when the source was already wired separately.
func (r *Registry) Clone() *Registry {
	out := NewEmptyRegistry()
	if r == nil {
		return out
	}
	for _, t := range r.All() {
		out.Register(t)
	}
	return out
}

// EnableBackgroundShell wires a BackgroundShell into the registry's bash
// tool (so run_in_background works) and registers the BashOutput + KillShell
// companion tools. Call once per session after the job runner exists. A nil
// shell is a no-op, so callers without a runner (sub-agents) can call it
// unconditionally and keep bash on its synchronous-only path.
//
// Kept as a post-construction step rather than a NewDefaultRegistry*
// parameter because the runner is per-session and built after the registry;
// threading it through every factory signature would churn a dozen call
// sites for a single optional capability.
func EnableBackgroundShell(r *Registry, shell BackgroundShell) {
	if r == nil || shell == nil {
		return
	}
	if t, ok := r.Get("bash"); ok {
		if bt, ok := t.(*BashTool); ok {
			bt.Background = shell
		}
	}
	r.Register(&BashOutputTool{Shell: shell})
	r.Register(&KillShellTool{Shell: shell})
}

// EnableFormatter wires a Formatter into the registry's write and edit
// tools so a successful write/edit auto-formats the touched file. Call once
// per session after the registry is built. A nil formatter is a no-op, so
// callers can pass NewFormatter(cfg.Formatter) unconditionally; the built-in
// formatter set is active unless cfg disables it.
//
// Kept as a post-construction step (like EnableBackgroundShell) so the
// formatter, derived from session config, does not have to thread through
// every NewDefaultRegistry* factory variant.
func EnableFormatter(r *Registry, f *Formatter) {
	if r == nil || f == nil {
		return
	}
	if t, ok := r.Get("write"); ok {
		if wt, ok := t.(*WriteTool); ok {
			wt.Formatter = f
		}
	}
	if t, ok := r.Get("edit"); ok {
		if et, ok := t.(*EditTool); ok {
			et.Formatter = f
		}
	}
}

// RegistryConfig configures the default tool registry built by NewRegistry.
type RegistryConfig struct {
	BaseDir         string
	Vault           config.VaultConfig
	Frames          frame.Config
	ActiveFrame     string
	Providers       map[string]ProviderSummary
	UserName        string
	Todos           config.TodosConfig
	Formatter       *Formatter
	BackgroundShell BackgroundShell
	Skills          *skills.Library
}

// NewRegistry constructs a Registry pre-populated with every built-in tool
// configured according to cfg.
func NewRegistry(cfg RegistryConfig) *Registry {
	r := NewEmptyRegistry()
	bash := NewBashTool()
	bash.BaseDir = cfg.BaseDir
	r.Register(bash)
	read := NewReadTool()
	read.BaseDir = cfg.BaseDir
	r.Register(read)
	write := NewWriteTool()
	write.BaseDir = cfg.BaseDir
	r.Register(write)
	edit := NewEditTool()
	edit.BaseDir = cfg.BaseDir
	r.Register(edit)
	grep := NewGrepTool()
	grep.BaseDir = cfg.BaseDir
	r.Register(grep)
	glob := NewGlobTool()
	glob.BaseDir = cfg.BaseDir
	r.Register(glob)
	r.Register(NewGitStatusTool())
	r.Register(NewGitDiffTool())
	r.Register(NewGitLogTool())
	r.Register(NewGitBlameTool())
	r.Register(NewGitShowTool())
	r.Register(NewWebFetchTool())
	r.Register(NewWebSearchTool())
	r.Register(NewArxivSearchTool())
	r.Register(NewWikipediaSearchTool())
	r.Register(NewGHSearchTool())
	r.Register(NewCodeSearchTool())
	r.Register(NewHTTPRequestTool())

	nenv := newNotesEnvWithFrames(cfg.Vault, cfg.Frames, cfg.ActiveFrame)
	r.notes = nenv
	registerNotesTools(r, nenv)

	tenv := newTodoEnv(cfg.Vault, cfg.Todos, cfg.Frames, cfg.ActiveFrame, nenv.cache)
	r.todos = tenv
	registerTodoTools(r, tenv)

	r.Register(NewCarlosAboutTool(cfg.Vault, cfg.Frames, cfg.ActiveFrame, cfg.Providers, cfg.UserName))
	r.Register(NewSkillUseTool(cfg.Skills, cfg.ActiveFrame))

	if cfg.Formatter != nil {
		EnableFormatter(r, cfg.Formatter)
	}
	if cfg.BackgroundShell != nil {
		EnableBackgroundShell(r, cfg.BackgroundShell)
	}
	return r
}

func registerNotesTools(r *Registry, nenv *notesEnv) {
	r.Register(NewNotesGetTool(nenv))
	r.Register(NewNotesSearchTool(nenv))
	r.Register(NewNotesBacklinksTool(nenv))
	r.Register(NewNotesTaggedTool(nenv))
	r.Register(NewNotesNeighborsTool(nenv))
	r.Register(NewNotesRecentTool(nenv))
	r.Register(NewNotesResolveTool(nenv))
	r.Register(NewNotesWriteTool(nenv))
	r.Register(NewObsidianGetTool(nenv))
	r.Register(NewObsidianSearchTool(nenv))
	r.Register(NewObsidianBacklinksTool(nenv))
	r.Register(NewObsidianTaggedTool(nenv))
	r.Register(NewObsidianNeighborsTool(nenv))
	r.Register(NewObsidianRecentTool(nenv))
	r.Register(NewObsidianResolveTool(nenv))
}

func registerTodoTools(r *Registry, tenv *todoEnv) {
	r.Register(NewTodoListTool(tenv))
	r.Register(NewTodoAddTool(tenv))
	r.Register(NewTodoDoneTool(tenv))
	r.Register(NewTodoUpdateTool(tenv))
}

// Rebind re-wires the frame-, vault-, todo-, skill-, and identity-scoped tools
// in r to match cfg without disturbing non-frame tools (such as bash, file,
// MCP, or agent tools) or mutating any separate registry's envs.
func (r *Registry) Rebind(cfg RegistryConfig) {
	if r == nil {
		return
	}
	r.mu.Lock()
	var prevCache *notes.Cache
	if r.notes != nil && slices.Equal(r.notes.cfg.Exclude, cfg.Vault.Exclude) {
		prevCache = r.notes.cache
	}
	nenv := &notesEnv{
		cache:  prevCache,
		cfg:    cfg.Vault,
		frames: cfg.Frames,
		active: cfg.ActiveFrame,
	}
	if nenv.cache == nil {
		nenv.cache = notes.NewCache(cfg.Vault.Exclude)
	}
	r.notes = nenv

	tenv := newTodoEnv(cfg.Vault, cfg.Todos, cfg.Frames, cfg.ActiveFrame, nenv.cache)
	r.todos = tenv

	var liveFn func() (string, string)
	if existingAbout, ok := r.tools["carlos_about"]; ok {
		if about, ok := existingAbout.(*CarlosAboutTool); ok {
			about.mu.RLock()
			liveFn = about.liveDispatch
			about.mu.RUnlock()
		}
	}
	var existingSkills *skills.Library
	if existingSkillTool, ok := r.tools["skill_use"]; ok {
		if su, ok := existingSkillTool.(*SkillUseTool); ok {
			existingSkills = su.lib
		}
	}
	lib := cfg.Skills
	if lib == nil {
		lib = existingSkills
	}
	r.mu.Unlock()

	registerNotesTools(r, nenv)
	registerTodoTools(r, tenv)
	about := NewCarlosAboutTool(cfg.Vault, cfg.Frames, cfg.ActiveFrame, cfg.Providers, cfg.UserName)
	if liveFn != nil {
		about.SetLiveDispatch(liveFn)
	}
	r.Register(about)
	r.Register(NewSkillUseTool(lib, cfg.ActiveFrame))
	if cfg.Formatter != nil {
		EnableFormatter(r, cfg.Formatter)
	}
}
