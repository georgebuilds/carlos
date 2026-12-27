// overlay_mcp.go - the /mcp tool-management overlay.
//
// Bare `/mcp` opens a two-level takeover overlay for managing MCP servers:
//
//	Level 0 (servers): one row per configured server - connection dot, name,
//	  "enabled/total" tool count, and an auto-approve badge. Enter drills into
//	  the server's tool picker; `a` toggles the server's auto-approve.
//	Level 1 (tools): a searchable [*]/[ ] checklist of that server's tools.
//	  space toggles one, `a`/`n` enable/disable all, `/` filters. Leaving the
//	  level (esc/left) persists the allowlist.
//
// A header banner ties this to the model-aware tool cap: when the exposed set
// overflows the active model's limit it shows "<model> caps at N - trim M".
//
// Both availability and auto-approve apply immediately (next turn): the tool
// list is rebuilt every turn from the registry filtered by the live config,
// and the approver re-reads its auto-approve snapshot on each toggle. Adding a
// brand-new server still needs a restart to connect it, but that is /mcp add's
// job, not this overlay (which only configures already-connected servers).
//
// Style follows the palette/resume overlays: dashed rules with dim corner
// tags, the ▸ cursor marker, [*]/[ ] checkboxes, accent/muted/subtle tiers.
// No left-stripe, no solid box.

package chat

import (
	"sort"
	"strings"

	tea "charm.land/bubbletea/v2"
)

// hideAllToolsSentinel is the single allowlist entry that means "expose none"
// (distinct from an empty/absent allowlist, which means "expose all"). It is
// the empty string because a real MCP tool name is never empty, so it matches
// nothing and hides every tool. ToolExposed needs no special case for it.
const hideAllToolsSentinel = ""

// MCPManagedTool is one tool a server advertises, with its current exposed
// state (per the availability allowlist).
type MCPManagedTool struct {
	Raw         string
	Description string
	Enabled     bool
}

// MCPManagedServer is the overlay's view of one configured MCP server.
type MCPManagedServer struct {
	Name        string
	Connected   bool
	AutoApprove bool
	Tools       []MCPManagedTool
}

// MCPManager is the seam the runtime implements (cmd/carlos) so the overlay
// can read the live server/tool catalog and persist edits without the chat
// package importing the mcp + config packages directly.
type MCPManager interface {
	// Servers returns the current catalog: every configured server with its
	// full tool list and per-tool exposed state.
	Servers() []MCPManagedServer
	// SetAllow persists the availability allowlist for a server. allow is the
	// raw tool names to expose; nil/empty means "expose all".
	SetAllow(server string, allow []string) error
	// SetAutoApprove persists the per-server auto-approve flag.
	SetAutoApprove(server string, on bool) error
	// CapStatus reports the active model's tool cap and how many tools are
	// currently exposed, for the header banner. cap == 0 means uncapped.
	CapStatus() (model string, cap, exposed int)
}

// WithMCPManager injects the runtime's MCP manager so `/mcp` can open the
// interactive overlay. Without it, `/mcp` falls back to the text list.
func WithMCPManager(mgr MCPManager) Option {
	return func(m *Model) { m.mcpMgr = mgr }
}

// WithInterrupter injects the callback that aborts the in-flight assistant
// turn (esc-to-interrupt). The runtime points it at the live chatglue.Loop's
// Interrupt, which returns true only when a turn was actually cancelled.
// Without it, esc never interrupts (the read-only daemon/web paths have no
// turn to abort).
func WithInterrupter(fn func() bool) Option {
	return func(m *Model) { m.interrupt = fn }
}

// mcpOverlay implements Overlay for the /mcp server and tool manager.
type mcpOverlay struct {
	active     bool
	servers    []MCPManagedServer
	level      int
	srvCursor  int
	toolCursor int
	filter     string
	filterMode bool
	working    map[string]bool
	workingSrv string
	dirty      bool
}

func (o *mcpOverlay) ID() OverlayID             { return OverlayMCP }
func (o *mcpOverlay) Priority() OverlayPriority { return PriorityModal }
func (o *mcpOverlay) Active(_ *Model) bool      { return o.active }

func (*mcpOverlay) HandlePaste(m *Model, text string) {
	if m.mcpOv.level == 1 && m.mcpOv.filterMode && text != "" {
		m.mcpOv.filter += text
		m.mcpOv.toolCursor = 0
		m.rerenderViewport()
	}
}

func (o *mcpOverlay) HandleKey(m *Model, msg tea.KeyPressMsg) (tea.Cmd, bool) {
	_, cmd, handled := m.handleMCPOverlayKey(msg)
	return cmd, handled
}

func (o *mcpOverlay) View(m *Model, width, height int) string {
	if height < 10 {
		height = 10
	}
	return renderMCPOverlay(m, width, height)
}

func (o *mcpOverlay) Close(m *Model) tea.Cmd {
	return m.closeMCPOverlay()
}

// openMCPOverlay snapshots the catalog and enters the servers level. Returns
// a status echo (not the overlay) when no manager is wired or no servers are
// configured, so the user gets a concrete next step.
func (m *Model) openMCPOverlay() tea.Cmd {
	if m.mcpMgr == nil {
		return m.mcpList() // graceful fallback to the text listing
	}
	servers := m.mcpMgr.Servers()
	if len(servers) == 0 {
		return statusCmd("/mcp: no servers configured - add one with /mcp add", statusInfo)
	}
	m.mcpOv.servers = servers
	m.mcpOv.active = true
	m.mcpOv.level = 0
	m.mcpOv.srvCursor = 0
	m.mcpOv.toolCursor = 0
	m.mcpOv.filter = ""
	m.mcpOv.filterMode = false
	m.overlays.Push(&m.mcpOv)
	m.rerenderViewport()
	return nil
}

// closeMCPOverlay persists any pending edit and tears the overlay down. It
// returns the flush's status cmd (nil on success) so the caller can surface a
// save failure.
func (m *Model) closeMCPOverlay() tea.Cmd {
	cmd := m.flushMCPWorking()
	m.mcpOv.active = false
	m.mcpOv.servers = nil
	m.mcpOv.working = nil
	m.mcpOv.workingSrv = ""
	m.mcpOv.dirty = false
	m.mcpOv.filter = ""
	m.mcpOv.filterMode = false
	m.overlays.Remove(OverlayMCP)
	m.rerenderViewport()
	return cmd
}

// enterMCPTools loads the working enabled-set for the focused server and
// switches to the tools level.
func (m *Model) enterMCPTools() {
	if m.mcpOv.srvCursor < 0 || m.mcpOv.srvCursor >= len(m.mcpOv.servers) {
		return
	}
	srv := m.mcpOv.servers[m.mcpOv.srvCursor]
	m.mcpOv.working = make(map[string]bool, len(srv.Tools))
	for _, t := range srv.Tools {
		m.mcpOv.working[t.Raw] = t.Enabled
	}
	m.mcpOv.workingSrv = srv.Name
	m.mcpOv.dirty = false
	m.mcpOv.level = 1
	m.mcpOv.toolCursor = 0
	m.mcpOv.filter = ""
	m.mcpOv.filterMode = false
}

// flushMCPWorking persists the working enabled-set as an allowlist if it was
// edited. An all-enabled set persists as nil (== "expose all"), so a server
// that later adds tools still exposes them. Returns a status cmd describing a
// save failure, or nil on success / no-op.
func (m *Model) flushMCPWorking() tea.Cmd {
	if !m.mcpOv.dirty || m.mcpOv.workingSrv == "" || m.mcpMgr == nil {
		m.mcpOv.dirty = false
		return nil
	}
	srv := m.mcpServerByName(m.mcpOv.workingSrv)
	allEnabled := true
	allow := make([]string, 0, len(m.mcpOv.working))
	if srv != nil {
		for _, t := range srv.Tools {
			if m.mcpOv.working[t.Raw] {
				allow = append(allow, t.Raw)
			} else {
				allEnabled = false
			}
		}
	}
	sort.Strings(allow)
	switch {
	case allEnabled:
		allow = nil // nil/absent allowlist == expose all (and future-proofs new tools)
	case len(allow) == 0:
		// None enabled. An empty allowlist already means "expose all", so to
		// persist "expose none" distinctly we store a single empty-string
		// entry: a real MCP tool name is never empty, so nothing matches it
		// and every tool stays hidden. Without this, disabling all tools
		// would silently read back as exposing all of them.
		allow = []string{hideAllToolsSentinel}
	}
	m.mcpOv.dirty = false
	if err := m.mcpMgr.SetAllow(m.mcpOv.workingSrv, allow); err != nil {
		return statusCmd("/mcp: saving tool availability failed: "+err.Error(), statusError)
	}
	// Refresh the snapshot so the servers level shows the new counts.
	m.mcpOv.servers = m.mcpMgr.Servers()
	return nil
}

func (m *Model) mcpServerByName(name string) *MCPManagedServer {
	for i := range m.mcpOv.servers {
		if m.mcpOv.servers[i].Name == name {
			return &m.mcpOv.servers[i]
		}
	}
	return nil
}

// filteredMCPTools returns the focused server's tools narrowed by the current
// filter (case-insensitive substring over raw name + description).
func (m *Model) filteredMCPTools() []MCPManagedTool {
	srv := m.mcpServerByName(m.mcpOv.workingSrv)
	if srv == nil {
		return nil
	}
	q := strings.TrimSpace(strings.ToLower(m.mcpOv.filter))
	if q == "" {
		return srv.Tools
	}
	out := make([]MCPManagedTool, 0, len(srv.Tools))
	for _, t := range srv.Tools {
		if strings.Contains(strings.ToLower(t.Raw), q) || strings.Contains(strings.ToLower(t.Description), q) {
			out = append(out, t)
		}
	}
	return out
}

// handleMCPOverlayKey routes keys while the overlay is open. Returns handled
// = true to swallow the key (the overlay owns the keyboard); ctrl+c falls
// through so the user can always quit.
func (m *Model) handleMCPOverlayKey(msg tea.KeyPressMsg) (tea.Model, tea.Cmd, bool) {
	if msg.String() == "ctrl+c" {
		return m, nil, false
	}
	if m.mcpOv.level == 1 {
		return m.handleMCPToolsKey(msg)
	}
	return m.handleMCPServersKey(msg)
}

func (m *Model) handleMCPServersKey(msg tea.KeyPressMsg) (tea.Model, tea.Cmd, bool) {
	switch msg.String() {
	case "esc":
		cmd := m.closeMCPOverlay()
		return m, cmd, true
	case "up", "k":
		m.mcpOv.srvCursor = wrapCursor(m.mcpOv.srvCursor-1, len(m.mcpOv.servers))
		m.rerenderViewport()
	case "down", "j":
		m.mcpOv.srvCursor = wrapCursor(m.mcpOv.srvCursor+1, len(m.mcpOv.servers))
		m.rerenderViewport()
	case "enter", "right", "l":
		m.enterMCPTools()
		m.rerenderViewport()
	case "a":
		if srv := m.focusedServer(); srv != nil && m.mcpMgr != nil {
			if err := m.mcpMgr.SetAutoApprove(srv.Name, !srv.AutoApprove); err != nil {
				// Leave the displayed snapshot untouched: SetAutoApprove rolls
				// back its in-memory change on failure, so not refreshing keeps
				// the row showing the real (unsaved) state.
				return m, statusCmd("/mcp: saving auto-approve failed: "+err.Error(), statusError), true
			}
			m.mcpOv.servers = m.mcpMgr.Servers()
			m.rerenderViewport()
		}
	}
	return m, nil, true
}

func (m *Model) handleMCPToolsKey(msg tea.KeyPressMsg) (tea.Model, tea.Cmd, bool) {
	// Filter mode captures runes for the query.
	if m.mcpOv.filterMode {
		switch msg.String() {
		case "esc":
			m.mcpOv.filterMode = false
		case "enter":
			m.mcpOv.filterMode = false
		case "backspace":
			if m.mcpOv.filter != "" {
				m.mcpOv.filter = m.mcpOv.filter[:len(m.mcpOv.filter)-1]
				m.mcpOv.toolCursor = 0
			}
		default:
			(&mcpOverlay{}).HandlePaste(m, msg.Text)
			return m, nil, true
		}
		m.rerenderViewport()
		return m, nil, true
	}
	tools := m.filteredMCPTools()
	switch msg.String() {
	case "esc", "left", "h", "backspace":
		cmd := m.flushMCPWorking()
		m.mcpOv.level = 0
		m.rerenderViewport()
		return m, cmd, true
	case "up", "k":
		m.mcpOv.toolCursor = wrapCursor(m.mcpOv.toolCursor-1, len(tools))
		m.rerenderViewport()
	case "down", "j":
		m.mcpOv.toolCursor = wrapCursor(m.mcpOv.toolCursor+1, len(tools))
		m.rerenderViewport()
	case "space", "x", "enter":
		if m.mcpOv.toolCursor >= 0 && m.mcpOv.toolCursor < len(tools) {
			raw := tools[m.mcpOv.toolCursor].Raw
			m.mcpOv.working[raw] = !m.mcpOv.working[raw]
			m.mcpOv.dirty = true
			m.rerenderViewport()
		}
	case "a": // enable all (the full set, not just the filtered view)
		m.setAllMCPWorking(true)
		m.rerenderViewport()
	case "n": // disable all
		m.setAllMCPWorking(false)
		m.rerenderViewport()
	case "/":
		m.mcpOv.filterMode = true
		m.rerenderViewport()
	}
	return m, nil, true
}

func (m *Model) setAllMCPWorking(on bool) {
	srv := m.mcpServerByName(m.mcpOv.workingSrv)
	if srv == nil {
		return
	}
	for _, t := range srv.Tools {
		m.mcpOv.working[t.Raw] = on
	}
	m.mcpOv.dirty = true
}

func (m *Model) focusedServer() *MCPManagedServer {
	if m.mcpOv.srvCursor < 0 || m.mcpOv.srvCursor >= len(m.mcpOv.servers) {
		return nil
	}
	return &m.mcpOv.servers[m.mcpOv.srvCursor]
}

func wrapCursor(i, n int) int {
	if n == 0 {
		return 0
	}
	if i < 0 {
		return n - 1
	}
	if i >= n {
		return 0
	}
	return i
}

// enabledCount reports how many of a server's tools are currently exposed.
func enabledCount(s MCPManagedServer) int {
	n := 0
	for _, t := range s.Tools {
		if t.Enabled {
			n++
		}
	}
	return n
}
