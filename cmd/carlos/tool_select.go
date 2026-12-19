package main

import (
	"io"
	"strings"
	"sync"

	"github.com/georgebuilds/carlos/internal/mcp"
	"github.com/georgebuilds/carlos/internal/providers"
	"github.com/georgebuilds/carlos/internal/runtime"
	"github.com/georgebuilds/carlos/internal/tools"
)

type toolExposer = runtime.ToolExposer

func newToolSelector(exposer toolExposer, provider string, w io.Writer) func([]providers.ToolSpec, string) []providers.ToolSpec {
	return runtime.NewToolSelector(exposer, provider, w)
}

// mcpAvailability is the lock-guarded availability snapshot the interactive
// TUI reads per turn (agent-loop goroutine) and the /mcp overlay updates
// (UI goroutine). Keyed by server name -> allowlist of raw tool names; an
// absent/empty entry exposes all of that server's tools.
type mcpAvailability struct {
	mu              sync.RWMutex
	allow           map[string][]string
	frameRestricted bool
	frameAllowed    map[string]bool
}

// newMCPAvailability seeds the snapshot from config's per-server allowlists.
func newMCPAvailability(c mcp.Config) *mcpAvailability {
	a := &mcpAvailability{allow: map[string][]string{}}
	for _, s := range c.Servers {
		if len(s.Tools) > 0 {
			a.allow[s.Name] = append([]string(nil), s.Tools...)
		}
	}
	return a
}

// set replaces a server's allowlist (nil/empty => expose all). Copies the
// slice so the caller's slice can't mutate the stored snapshot afterward.
func (a *mcpAvailability) set(server string, allow []string) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if len(allow) == 0 {
		delete(a.allow, server)
		return
	}
	a.allow[server] = append([]string(nil), allow...)
}

// setFrame restricts exposed MCP servers to those enabled for activeFrame in c.
// Passing an empty activeFrame disables frame filtering.
func (a *mcpAvailability) setFrame(c mcp.Config, activeFrame string) {
	if a == nil {
		return
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	if activeFrame == "" {
		a.frameRestricted = false
		a.frameAllowed = nil
		return
	}
	allowed := make(map[string]bool)
	for _, sc := range c.ForFrame(activeFrame) {
		allowed[sc.Name] = true
	}
	a.frameRestricted = true
	a.frameAllowed = allowed
}

func (a *mcpAvailability) ToolExposed(combined string) bool {
	i := strings.Index(combined, mcp.ToolNameSeparator)
	if i <= 0 {
		return true // built-in tool, no server prefix
	}
	server, raw := combined[:i], combined[i+len(mcp.ToolNameSeparator):]
	a.mu.RLock()
	frameRestricted := a.frameRestricted
	frameAllowed := a.frameAllowed[server]
	list, ok := a.allow[server]
	a.mu.RUnlock()
	if frameRestricted && !frameAllowed {
		return false
	}
	// set() deletes empty allowlists and newMCPAvailability only seeds non-empty
	// ones, so a present entry always has at least one tool: absence is the only
	// "expose all" case.
	if !ok {
		return true
	}
	for _, t := range list {
		if t == raw {
			return true
		}
	}
	return false
}

func exposedToolCount(reg *tools.Registry, mcpCfg mcp.Config) int {
	return runtime.ExposedToolCount(reg, mcpCfg)
}

func mcpAutoApproveSet(c mcp.Config) map[string]bool {
	return runtime.MCPAutoApproveSet(c)
}

func capNotice(provider, model string, exposed int) string {
	return runtime.CapNotice(provider, model, exposed)
}
