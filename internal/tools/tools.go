package tools

import (
	"context"
	"errors"
	"slices"
	"strings"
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

func cloneMutableTool(t Tool) Tool {
	switch v := t.(type) {
	case *BashTool:
		cp := *v
		return &cp
	case *WriteTool:
		cp := *v
		return &cp
	case *EditTool:
		cp := *v
		return &cp
	default:
		return t
	}
}

// Clone returns a copy of the Registry containing all currently registered
// tools. Mutable built-in tool structs (bash, write, edit) are copied by value
// so post-clone mutations on one registry do not race or leak into another.
func (r *Registry) Clone() *Registry {
	out := NewEmptyRegistry()
	if r == nil {
		return out
	}
	for _, t := range r.All() {
		out.Register(cloneMutableTool(t))
	}
	return out
}

// Subset returns a new Registry containing only the tools named in names,
// copying mutable built-in tool structs by value under a single read lock.
func (r *Registry) Subset(names []string) *Registry {
	out := NewEmptyRegistry()
	if r == nil || len(names) == 0 {
		return out
	}
	r.mu.RLock()
	defer r.mu.RUnlock()
	for _, name := range names {
		if t, ok := r.tools[name]; ok {
			out.tools[t.Name()] = cloneMutableTool(t)
		}
	}
	return out
}

// RemoveWhere deletes every registered tool for which drop(t) returns true.
func (r *Registry) RemoveWhere(drop func(Tool) bool) {
	if r == nil || drop == nil {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	for name, t := range r.tools {
		if drop(t) {
			delete(r.tools, name)
		}
	}
}

// EnableBackgroundShell wires a BackgroundShell into a value copy of the
// registry's bash tool (so run_in_background works without mutating tools
// shared with other registries) and registers BashOutput + KillShell tools.
func EnableBackgroundShell(r *Registry, shell BackgroundShell) {
	if r == nil || shell == nil {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.tools == nil {
		r.tools = make(map[string]Tool)
	}
	if t, ok := r.tools["bash"]; ok {
		if bt, ok := t.(*BashTool); ok {
			cp := *bt
			cp.Background = shell
			r.tools["bash"] = &cp
		}
	}
	bo := &BashOutputTool{Shell: shell}
	ks := &KillShellTool{Shell: shell}
	r.tools[bo.Name()] = bo
	r.tools[ks.Name()] = ks
}

// EnableFormatter wires a Formatter into value copies of the registry's write
// and edit tools so concurrent Execute calls never race with Rebind or
// cross-registry mutations. A nil formatter is a no-op.
func EnableFormatter(r *Registry, f *Formatter) {
	if r == nil || f == nil {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.tools == nil {
		r.tools = make(map[string]Tool)
	}
	enableFormatterLocked(r, f)
}

func enableFormatterLocked(r *Registry, f *Formatter) {
	if f == nil {
		return
	}
	if t, ok := r.tools["write"]; ok {
		if wt, ok := t.(*WriteTool); ok {
			cp := *wt
			cp.Formatter = f
			r.tools["write"] = &cp
		}
	}
	if t, ok := r.tools["edit"]; ok {
		if et, ok := t.(*EditTool); ok {
			cp := *et
			cp.Formatter = f
			r.tools["edit"] = &cp
		}
	}
}

// RegistryConfig configures the default tool registry built by NewRegistry.
type RegistryConfig struct {
	BaseDir           string
	Vault             config.VaultConfig
	Frames            frame.Config
	ActiveFrame       string
	Providers         map[string]ProviderSummary
	UserName          string
	Todos             config.TodosConfig
	Formatter         *Formatter
	BackgroundShell   BackgroundShell
	Skills            *skills.Library
	SyncMCPTools      bool
	MCPTools          []Tool
	MCPAllowedServers map[string]bool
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
	for _, mt := range cfg.MCPTools {
		if mt != nil {
			r.Register(mt)
		}
	}

	if cfg.Formatter != nil {
		EnableFormatter(r, cfg.Formatter)
	}
	if cfg.BackgroundShell != nil {
		EnableBackgroundShell(r, cfg.BackgroundShell)
	}
	return r
}

func (r *Registry) registerLocked(t Tool) {
	if t == nil {
		return
	}
	if r.tools == nil {
		r.tools = make(map[string]Tool)
	}
	r.tools[t.Name()] = t
}

func registerNotesTools(r *Registry, nenv *notesEnv) {
	r.mu.Lock()
	defer r.mu.Unlock()
	registerNotesToolsLocked(r, nenv)
}

func registerNotesToolsLocked(r *Registry, nenv *notesEnv) {
	r.registerLocked(NewNotesGetTool(nenv))
	r.registerLocked(NewNotesSearchTool(nenv))
	r.registerLocked(NewNotesBacklinksTool(nenv))
	r.registerLocked(NewNotesTaggedTool(nenv))
	r.registerLocked(NewNotesNeighborsTool(nenv))
	r.registerLocked(NewNotesRecentTool(nenv))
	r.registerLocked(NewNotesResolveTool(nenv))
	r.registerLocked(NewNotesWriteTool(nenv))
	r.registerLocked(NewObsidianGetTool(nenv))
	r.registerLocked(NewObsidianSearchTool(nenv))
	r.registerLocked(NewObsidianBacklinksTool(nenv))
	r.registerLocked(NewObsidianTaggedTool(nenv))
	r.registerLocked(NewObsidianNeighborsTool(nenv))
	r.registerLocked(NewObsidianRecentTool(nenv))
	r.registerLocked(NewObsidianResolveTool(nenv))
}

func registerTodoTools(r *Registry, tenv *todoEnv) {
	r.mu.Lock()
	defer r.mu.Unlock()
	registerTodoToolsLocked(r, tenv)
}

func registerTodoToolsLocked(r *Registry, tenv *todoEnv) {
	r.registerLocked(NewTodoListTool(tenv))
	r.registerLocked(NewTodoAddTool(tenv))
	r.registerLocked(NewTodoDoneTool(tenv))
	r.registerLocked(NewTodoUpdateTool(tenv))
}

// Rebind atomically re-wires frame-, vault-, todo-, skill-, identity-,
// formatter-, and (when requested) MCP-scoped tools in r under a single
// write lock without mutating any separate registry's envs or in-flight tools.
func (r *Registry) Rebind(cfg RegistryConfig) {
	if r == nil {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.tools == nil {
		r.tools = make(map[string]Tool)
	}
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

	registerNotesToolsLocked(r, nenv)
	registerTodoToolsLocked(r, tenv)
	about := NewCarlosAboutTool(cfg.Vault, cfg.Frames, cfg.ActiveFrame, cfg.Providers, cfg.UserName)
	if liveFn != nil {
		about.SetLiveDispatch(liveFn)
	}
	r.registerLocked(about)
	r.registerLocked(NewSkillUseTool(lib, cfg.ActiveFrame))
	if cfg.SyncMCPTools {
		for name := range r.tools {
			if strings.Contains(name, "__") {
				delete(r.tools, name)
			}
		}
		for _, mt := range cfg.MCPTools {
			if mt != nil {
				r.tools[mt.Name()] = cloneMutableTool(mt)
			}
		}
	} else if cfg.MCPAllowedServers != nil {
		for name := range r.tools {
			if i := strings.Index(name, "__"); i > 0 {
				if !cfg.MCPAllowedServers[name[:i]] {
					delete(r.tools, name)
				}
			}
		}
	}
	enableFormatterLocked(r, cfg.Formatter)
}
