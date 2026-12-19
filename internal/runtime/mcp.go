package runtime

import (
	"context"
	"fmt"
	"io"
	"strings"

	"github.com/georgebuilds/carlos/internal/mcp"
	"github.com/georgebuilds/carlos/internal/providers"
	"github.com/georgebuilds/carlos/internal/tools"
)

// ToolExposer reports whether a combined tool name ("<server>__<tool>") is
// exposed to the model.
type ToolExposer interface {
	ToolExposed(combined string) bool
}

// WireMCP connects to every MCP server enabled for frameName, registers their
// discovered tools into reg, and returns the connected servers, an idempotent
// close function, and the count of registered tools.
func WireMCP(ctx context.Context, w io.Writer, cfg mcp.Config, frameName string, reg *tools.Registry) ([]*mcp.Server, func(), int) {
	if w == nil {
		w = io.Discard
	}
	servers, warns := mcp.ConnectAll(ctx, cfg, frameName)
	for _, msg := range warns {
		fmt.Fprintln(w, "carlos: mcp:", msg)
	}
	discovered, dWarns := mcp.DiscoverTools(ctx, servers)
	for _, msg := range dWarns {
		fmt.Fprintln(w, "carlos: mcp:", msg)
	}
	if reg != nil {
		for _, t := range discovered {
			reg.Register(t)
		}
	}
	closer := func() { mcp.CloseAll(servers) }
	return servers, closer, len(discovered)
}

// FilterRegistryMCP removes MCP tools from reg that are disallowed for
// frameName, hidden by cfg.ToolExposed, or over the model's CapTools limit
// for (provider, model), returning the count of remaining MCP tools.
func FilterRegistryMCP(reg *tools.Registry, cfg mcp.Config, frameName, provider, model string, w io.Writer) int {
	if reg == nil {
		return 0
	}
	allowedServers := make(map[string]bool)
	for _, sc := range cfg.ForFrame(frameName) {
		allowedServers[sc.Name] = true
	}
	hasServerCfg := len(cfg.Servers) > 0
	reg.RemoveWhere(func(t tools.Tool) bool {
		name := t.Name()
		i := strings.Index(name, mcp.ToolNameSeparator)
		if i <= 0 {
			return false
		}
		server := name[:i]
		if hasServerCfg && !allowedServers[server] {
			return true
		}
		return !cfg.ToolExposed(name)
	})
	if max := providers.MaxToolsFor(provider, model); max > 0 {
		all := reg.All()
		specs := make([]providers.ToolSpec, 0, len(all))
		for _, t := range all {
			specs = append(specs, providers.ToolSpec{Name: t.Name()})
		}
		_, dropped := providers.CapTools(specs, max)
		if len(dropped) > 0 {
			dropSet := make(map[string]bool, len(dropped))
			for _, name := range dropped {
				dropSet[name] = true
			}
			reg.RemoveWhere(func(t tools.Tool) bool {
				return dropSet[t.Name()]
			})
			if w != nil {
				fmt.Fprintf(w, "carlos: tools: %s caps at %d; dropped %d tool(s) to fit (trim with /mcp)\n",
					model, max, len(dropped))
			}
		}
	}
	kept := 0
	for _, t := range reg.All() {
		if strings.Contains(t.Name(), mcp.ToolNameSeparator) {
			kept++
		}
	}
	return kept
}

// WireMCPFiltered connects to MCP servers enabled for frameName, registers their
// tools into reg, and prunes disallowed/hidden/capped MCP tools via
// FilterRegistryMCP (used by non-interactive daemon runs where OverrideRegistry
// exposes all registered tools directly without a UI picker).
func WireMCPFiltered(ctx context.Context, w io.Writer, cfg mcp.Config, frameName string, reg *tools.Registry, provider, model string) ([]*mcp.Server, func(), int) {
	servers, closer, _ := WireMCP(ctx, w, cfg, frameName, reg)
	kept := FilterRegistryMCP(reg, cfg, frameName, provider, model, w)
	return servers, closer, kept
}

// NewToolSelector filters tool specs by exposer and caps the list to the
// model's tool limit for provider.
func NewToolSelector(exposer ToolExposer, provider string, w io.Writer) func([]providers.ToolSpec, string) []providers.ToolSpec {
	return NewToolSelectorDynamic(exposer, func() string { return provider }, w)
}

// NewToolSelectorDynamic mirrors NewToolSelector but reads the active provider
// dynamically on each turn so mid-session /model and /frame swaps re-evaluate
// provider tool caps accurately.
func NewToolSelectorDynamic(exposer ToolExposer, providerFn func() string, w io.Writer) func([]providers.ToolSpec, string) []providers.ToolSpec {
	return func(specs []providers.ToolSpec, model string) []providers.ToolSpec {
		if exposer != nil {
			kept := make([]providers.ToolSpec, 0, len(specs))
			for _, s := range specs {
				if exposer.ToolExposed(s.Name) {
					kept = append(kept, s)
				}
			}
			specs = kept
		}
		provider := ""
		if providerFn != nil {
			provider = providerFn()
		}
		max := providers.MaxToolsFor(provider, model)
		kept, dropped := providers.CapTools(specs, max)
		if len(dropped) > 0 && w != nil {
			fmt.Fprintf(w, "carlos: tools: %s caps at %d; dropped %d tool(s) to fit (trim with /mcp)\n",
				model, max, len(dropped))
		}
		return kept
	}
}

// MCPAutoApproveSet returns the set of server names configured with
// auto_approve=true, or nil when none are set.
func MCPAutoApproveSet(c mcp.Config) map[string]bool {
	m := make(map[string]bool, len(c.Servers))
	for _, s := range c.Servers {
		if s.AutoApprove {
			m[s.Name] = true
		}
	}
	if len(m) == 0 {
		return nil
	}
	return m
}

// ExposedToolCount counts how many tools in reg are exposed by mcpCfg.
func ExposedToolCount(reg *tools.Registry, mcpCfg mcp.Config) int {
	if reg == nil {
		return 0
	}
	n := 0
	for _, t := range reg.All() {
		if mcpCfg.ToolExposed(t.Name()) {
			n++
		}
	}
	return n
}

// CapNotice formats a boot notice when exposed exceeds the model's tool limit.
func CapNotice(provider, model string, exposed int) string {
	max := providers.MaxToolsFor(provider, model)
	if max == 0 || exposed <= max {
		return ""
	}
	return fmt.Sprintf("tools: %d exposed exceeds %s's %d-tool limit; %d auto-dropped per turn (trim with /mcp)",
		exposed, model, max, exposed-max)
}
