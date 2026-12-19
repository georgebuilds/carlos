package config

import (
	"errors"
	"maps"
	"os"
	"slices"
	"sync"

	"github.com/georgebuilds/carlos/internal/frame"
	"github.com/georgebuilds/carlos/internal/mcp"
)

// Store serializes reads and mutations to a single config.yaml path under a
// mutex so concurrent runtime surfaces (/config, /schedule, /mcp, frame/mode/
// model switches) cannot clobber each other with stale boot-time snapshots.
type Store struct {
	mu   sync.Mutex
	path string
	cfg  *Config
}

// NewStore wraps path and an initial in-memory Config snapshot. If path is
// empty, DefaultPath() is used. The initial config is deep-cloned on entry so
// subsequent mutations to the caller's pointer cannot affect the store.
func NewStore(path string, initial *Config) *Store {
	if path == "" {
		path = DefaultPath()
	}
	cfg := &Config{}
	if initial != nil {
		cfg = initial.Clone()
	}
	return &Store{
		path: path,
		cfg:  cfg,
	}
}

// OpenStore loads path from disk and returns a Store seeded with its contents.
// If path is empty, DefaultPath() is used. Returns any Load error (including
// os.ErrNotExist) unchanged.
func OpenStore(path string) (*Store, error) {
	if path == "" {
		path = DefaultPath()
	}
	cfg, err := Load(path)
	if err != nil {
		return nil, err
	}
	return NewStore(path, cfg), nil
}

// Path returns the config file path owned by this Store.
func (s *Store) Path() string {
	return s.path
}

// Snapshot returns a deep-cloned copy of the Store's current in-memory Config.
// Callers may inspect or mutate the returned Config freely without affecting
// the Store or racing with concurrent Updates.
func (s *Store) Snapshot() *Config {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.cfg == nil {
		return &Config{}
	}
	return s.cfg.Clone()
}

// Reload reads fresh config state from disk under the Store's lock, updates
// the cached in-memory snapshot, and returns a deep-cloned copy. If Load fails
// (including os.ErrNotExist), the cached snapshot is left unchanged.
func (s *Store) Reload() (*Config, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	cfg, err := Load(s.path)
	if err != nil {
		return nil, err
	}
	s.cfg = cfg
	return cfg.Clone(), nil
}

// Update acquires the Store's lock, reloads fresh state from disk if the file
// exists (falling back to a clone of the cached snapshot when the file does not
// exist yet so out-of-process edits are preserved and missing-file
// initialization works cleanly), applies fn(cfg), and persists atomically via
// Save only if fn returns nil. On success, the cached snapshot is updated and a
// deep-cloned updated snapshot is returned.
func (s *Store) Update(fn func(*Config) error) (*Config, error) {
	if fn == nil {
		return nil, errors.New("config: Store.Update called with nil fn")
	}
	s.mu.Lock()
	defer s.mu.Unlock()

	base, err := Load(s.path)
	if err != nil {
		if !errors.Is(err, os.ErrNotExist) {
			return nil, err
		}
		if s.cfg != nil {
			base = s.cfg.Clone()
		} else {
			base = &Config{}
		}
	}

	if err := fn(base); err != nil {
		return nil, err
	}
	if err := Save(s.path, base); err != nil {
		return nil, err
	}

	snap := base.Clone()
	s.cfg = snap.Clone()
	return snap, nil
}

// Clone returns a deep copy of c so callers can mutate slices, maps, and
// nested frame/MCP/gateway structures without aliasing shared state.
// Returns nil when c is nil.
func (c *Config) Clone() *Config {
	if c == nil {
		return nil
	}
	out := *c
	out.Providers = maps.Clone(c.Providers)
	out.Schedules = slices.Clone(c.Schedules)
	out.Vault.Exclude = slices.Clone(c.Vault.Exclude)

	out.Gateway.Ntfy.PriorityMap = maps.Clone(c.Gateway.Ntfy.PriorityMap)
	out.Gateway.Ntfy.Headers = maps.Clone(c.Gateway.Ntfy.Headers)
	out.Gateway.Telegram.AllowedChatIDs = slices.Clone(c.Gateway.Telegram.AllowedChatIDs)
	out.Gateway.Routing.Notifications = slices.Clone(c.Gateway.Routing.Notifications)
	out.Gateway.Routing.Approvals = slices.Clone(c.Gateway.Routing.Approvals)
	out.Gateway.Routing.Conversations = slices.Clone(c.Gateway.Routing.Conversations)

	if c.Frames.List != nil {
		out.Frames.List = make([]frame.Frame, len(c.Frames.List))
		for i, f := range c.Frames.List {
			out.Frames.List[i] = cloneFrame(f)
		}
	}

	out.Todos.Backends = maps.Clone(c.Todos.Backends)

	if c.MCP.Servers != nil {
		out.MCP.Servers = make([]mcp.ServerConfig, len(c.MCP.Servers))
		for i, srv := range c.MCP.Servers {
			out.MCP.Servers[i] = cloneMCPServer(srv)
		}
	}

	if c.Formatter.Formatters != nil {
		out.Formatter.Formatters = make(map[string]FormatterSpec, len(c.Formatter.Formatters))
		for k, spec := range c.Formatter.Formatters {
			spec.Command = slices.Clone(spec.Command)
			spec.Extensions = slices.Clone(spec.Extensions)
			out.Formatter.Formatters[k] = spec
		}
	}

	return &out
}

func cloneFrame(f frame.Frame) frame.Frame {
	out := f
	out.ProviderOverride = maps.Clone(f.ProviderOverride)
	out.CwdHints = slices.Clone(f.CwdHints)
	if f.Capabilities != nil {
		out.Capabilities = make(map[string]map[string]any, len(f.Capabilities))
		for capName, capMap := range f.Capabilities {
			if capMap == nil {
				out.Capabilities[capName] = nil
				continue
			}
			cloned := make(map[string]any, len(capMap))
			for k, v := range capMap {
				cloned[k] = cloneAny(v)
			}
			out.Capabilities[capName] = cloned
		}
	}
	return out
}

func cloneMCPServer(s mcp.ServerConfig) mcp.ServerConfig {
	out := s
	out.Args = slices.Clone(s.Args)
	out.Env = maps.Clone(s.Env)
	out.Headers = maps.Clone(s.Headers)
	out.Frames = slices.Clone(s.Frames)
	out.Tools = slices.Clone(s.Tools)
	return out
}

func cloneAny(v any) any {
	switch x := v.(type) {
	case []string:
		return slices.Clone(x)
	case []any:
		if x == nil {
			return nil
		}
		out := make([]any, len(x))
		for i, item := range x {
			out[i] = cloneAny(item)
		}
		return out
	case map[string]string:
		return maps.Clone(x)
	case map[string]any:
		if x == nil {
			return nil
		}
		out := make(map[string]any, len(x))
		for k, item := range x {
			out[k] = cloneAny(item)
		}
		return out
	default:
		return v
	}
}
