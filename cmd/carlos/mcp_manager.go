package main

import (
	"fmt"
	"slices"
	"sort"
	"strings"

	"github.com/georgebuilds/carlos/internal/config"
	"github.com/georgebuilds/carlos/internal/mcp"
	"github.com/georgebuilds/carlos/internal/providers"
	"github.com/georgebuilds/carlos/internal/tools"
	"github.com/georgebuilds/carlos/internal/tui/chat"
)

// mcpManager implements chat.MCPManager: it reads the live MCP catalog from
// the registry + config and persists availability/auto-approve edits back to
// config. The registry holds every discovered tool (availability filtering
// happens at spec-assembly, not registration), so the picker can list the
// full set even for tools currently hidden.
type mcpManager struct {
	store     *config.Store
	cfg       *config.Config
	reg       *tools.Registry
	connected map[string]bool
	// avail is the lock-guarded availability snapshot the per-turn tool
	// selector reads; SetAllow updates it so an allowlist edit applies this
	// session without racing the agent-loop goroutine. nil in non-TUI paths.
	avail *mcpAvailability
	// dispatch returns the live (provider, model) so CapStatus reflects a
	// /model swap. save persists config edits.
	dispatch    func() (provider, model string)
	activeFrame func() string
	save        func() error
	// reapprove, when set, re-installs the approver's auto-approve snapshot
	// from config so a /mcp auto-approve toggle takes effect this session
	// (availability still needs a restart, but permission is live, matching
	// workspace trust). Optional.
	reapprove func()
}

// connectedSet returns the set of MCP server names that connected at boot.
func connectedSet(servers []*mcp.Server) map[string]bool {
	m := make(map[string]bool, len(servers))
	for _, s := range servers {
		m[s.Name] = true
	}
	return m
}

func (mm *mcpManager) currentConfig() *config.Config {
	if mm.store != nil {
		return mm.store.Snapshot()
	}
	return mm.cfg
}

// Servers reports the active frame's configured servers with their full tool
// list and current exposed state.
func (mm *mcpManager) Servers() []chat.MCPManagedServer {
	cfg := mm.currentConfig()
	byServer := map[string][]chat.MCPManagedTool{}
	for _, t := range mm.reg.All() {
		name := t.Name()
		i := strings.Index(name, mcp.ToolNameSeparator)
		if i <= 0 {
			continue
		}
		srv := name[:i]
		raw := name[i+len(mcp.ToolNameSeparator):]
		byServer[srv] = append(byServer[srv], chat.MCPManagedTool{
			Raw:         raw,
			Description: t.Description(),
			Enabled:     cfg.MCP.ToolExposed(name),
		})
	}
	frameName := cfg.Frames.Active
	if mm.activeFrame != nil {
		if live := mm.activeFrame(); live != "" {
			frameName = live
		}
	}
	configured := cfg.MCP.ForFrame(frameName)
	out := make([]chat.MCPManagedServer, 0, len(configured))
	for _, sc := range configured {
		toolList := byServer[sc.Name]
		sort.Slice(toolList, func(a, b int) bool { return toolList[a].Raw < toolList[b].Raw })
		out = append(out, chat.MCPManagedServer{
			Name:        sc.Name,
			Connected:   mm.connected[sc.Name],
			AutoApprove: sc.AutoApprove,
			Tools:       toolList,
		})
	}
	return out
}

func (mm *mcpManager) SetAllow(server string, allow []string) error {
	if mm.store != nil {
		if _, err := mm.store.Update(func(c *config.Config) error {
			sc := c.MCP.Find(server)
			if sc == nil {
				return fmt.Errorf("mcp: unknown server %q", server)
			}
			sc.Tools = slices.Clone(allow)
			return nil
		}); err != nil {
			return err
		}
		if mm.avail != nil {
			mm.avail.set(server, allow) // apply to the live selector, race-free
		}
		return nil
	}
	sc := mm.cfg.MCP.Find(server)
	if sc == nil {
		return fmt.Errorf("mcp: unknown server %q", server)
	}
	prev := sc.Tools
	sc.Tools = allow
	if mm.avail != nil {
		mm.avail.set(server, allow) // apply to the live selector, race-free
	}
	if err := mm.save(); err != nil {
		// Roll back so the in-memory config and the live selector match disk;
		// otherwise a failed write leaves the session exposing a set the user
		// never persisted.
		sc.Tools = prev
		if mm.avail != nil {
			mm.avail.set(server, prev)
		}
		return err
	}
	return nil
}

func (mm *mcpManager) SetAutoApprove(server string, on bool) error {
	if mm.store != nil {
		if _, err := mm.store.Update(func(c *config.Config) error {
			sc := c.MCP.Find(server)
			if sc == nil {
				return fmt.Errorf("mcp: unknown server %q", server)
			}
			sc.AutoApprove = on
			return nil
		}); err != nil {
			return err
		}
		if mm.reapprove != nil {
			mm.reapprove() // apply this session, not just next start
		}
		return nil
	}
	sc := mm.cfg.MCP.Find(server)
	if sc == nil {
		return fmt.Errorf("mcp: unknown server %q", server)
	}
	prev := sc.AutoApprove
	sc.AutoApprove = on
	if err := mm.save(); err != nil {
		sc.AutoApprove = prev // keep in-memory state consistent with disk
		return err
	}
	if mm.reapprove != nil {
		mm.reapprove() // apply this session, not just next start
	}
	return nil
}

func (mm *mcpManager) CapStatus() (string, int, int) {
	provider, model := mm.dispatch()
	cfg := mm.currentConfig()
	return model, providers.MaxToolsFor(provider, model), exposedToolCount(mm.reg, cfg.MCP)
}
