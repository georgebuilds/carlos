package chat

import (
	"sort"

	tea "github.com/charmbracelet/bubbletea"
)

// OverlayID uniquely identifies each overlay type managed by overlayStack.
type OverlayID string

const (
	OverlayApproval      OverlayID = "approval"
	OverlayConfig        OverlayID = "config"
	OverlayNewFrame      OverlayID = "new_frame"
	OverlayFrameSwitcher OverlayID = "frame_switcher"
	OverlayModeSwitcher  OverlayID = "mode_switcher"
	OverlayResume        OverlayID = "resume"
	OverlayPalette       OverlayID = "palette"
	OverlayPreflight     OverlayID = "preflight"
	OverlayJobs          OverlayID = "jobs"
	OverlayPerms         OverlayID = "permissions"
	OverlayMCP           OverlayID = "mcp"
	OverlayHelp          OverlayID = "help"
	OverlayFirstTrust    OverlayID = "first_trust"
)

// OverlayPriority defines rendering and key-capture precedence on the overlay
// stack. Higher values always take precedence over lower values.
type OverlayPriority int

const (
	// PriorityLow is for non-blocking ambient prompts (e.g. first-launch trust).
	PriorityLow OverlayPriority = 10
	// PriorityModal is for standard interactive modal overlays.
	PriorityModal OverlayPriority = 50
	// PriorityApproval pins tool-call approvals strictly above all standard modals.
	PriorityApproval OverlayPriority = 100
)

// Overlay is the single-source-of-truth contract for chat overlays. Both key
// routing in Model.Update and rendering in Model.renderInner consult the top
// active Overlay on Model.overlays so visual and keyboard precedence agree.
type Overlay interface {
	ID() OverlayID
	Priority() OverlayPriority
	Active(m *Model) bool
	HandleKey(m *Model, msg tea.KeyMsg) (tea.Cmd, bool)
	View(m *Model, width, height int) string
	Close(m *Model) tea.Cmd
}

// MsgOverlay is an optional extension of Overlay for overlays that consume
// non-key Bubble Tea messages (for example async completion results).
type MsgOverlay interface {
	Overlay
	HandleMsg(m *Model, msg tea.Msg) (tea.Cmd, bool)
}

// overlayStack maintains open overlays and resolves the single authoritative
// top overlay by (Priority descending, most-recently-pushed). Zero-value safe.
type overlayStack struct {
	entries []Overlay
}

// Push adds ov to the stack, or moves it to the top of its push order if an
// overlay with the same ID is already present.
func (s *overlayStack) Push(ov Overlay) {
	if ov == nil {
		return
	}
	s.Remove(ov.ID())
	s.entries = append(s.entries, ov)
}

// Remove deletes the overlay matching id from the stack if present.
func (s *overlayStack) Remove(id OverlayID) {
	if len(s.entries) == 0 {
		return
	}
	out := s.entries[:0]
	for _, ov := range s.entries {
		if ov.ID() != id {
			out = append(out, ov)
		}
	}
	clear(s.entries[len(out):])
	s.entries = out
}

// Top returns the active overlay with the highest priority, breaking ties in
// favor of the most recently pushed overlay. Returns nil when none are active.
func (s *overlayStack) Top(m *Model) Overlay {
	var best Overlay
	for i := len(s.entries) - 1; i >= 0; i-- {
		ov := s.entries[i]
		if !ov.Active(m) {
			continue
		}
		if best == nil || ov.Priority() > best.Priority() {
			best = ov
		}
	}
	return best
}

// Has reports whether an overlay with id is on the stack and currently active.
func (s *overlayStack) Has(m *Model, id OverlayID) bool {
	for _, ov := range s.entries {
		if ov.ID() == id && ov.Active(m) {
			return true
		}
	}
	return false
}

// Len returns the number of currently active overlays on the stack.
func (s *overlayStack) Len(m *Model) int {
	n := 0
	for _, ov := range s.entries {
		if ov.Active(m) {
			n++
		}
	}
	return n
}

// HandleMsg forwards a non-key message to active MsgOverlays in precedence
// order (priority descending, most-recently-pushed first). Returns on the
// first overlay that consumes the message.
func (s *overlayStack) HandleMsg(m *Model, msg tea.Msg) (tea.Cmd, bool) {
	var targets []MsgOverlay
	for i := len(s.entries) - 1; i >= 0; i-- {
		ov := s.entries[i]
		if !ov.Active(m) {
			continue
		}
		if mo, ok := ov.(MsgOverlay); ok {
			targets = append(targets, mo)
		}
	}
	if len(targets) > 1 {
		sort.SliceStable(targets, func(a, b int) bool {
			return targets[a].Priority() > targets[b].Priority()
		})
	}
	for _, mo := range targets {
		if !mo.Active(m) {
			continue
		}
		if cmd, handled := mo.HandleMsg(m, msg); handled {
			return cmd, true
		}
	}
	return nil, false
}

// helpOverlay implements Overlay for the /help slash-command panel.
type helpOverlay struct {
	active bool
}

func (o *helpOverlay) ID() OverlayID             { return OverlayHelp }
func (o *helpOverlay) Priority() OverlayPriority { return PriorityModal }
func (o *helpOverlay) Active(_ *Model) bool      { return o.active }

func (o *helpOverlay) HandleKey(m *Model, msg tea.KeyMsg) (tea.Cmd, bool) {
	if msg.String() == "ctrl+c" {
		return nil, false
	}
	return o.Close(m), true
}

func (o *helpOverlay) View(_ *Model, width, _ int) string {
	return renderHelpBox(width)
}

func (o *helpOverlay) Close(m *Model) tea.Cmd {
	o.active = false
	m.overlays.Remove(OverlayHelp)
	m.rerenderViewport()
	return nil
}

func (m *Model) openHelp() {
	m.helpOv.active = true
	m.overlays.Push(&m.helpOv)
	m.rerenderViewport()
}
