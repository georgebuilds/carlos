// first_trust.go - Phase T-2 follow-on: a one-time prompt that offers to
// trust the cwd on first chat launch when the workspace looks like a
// real project (`.git`, `go.mod`, `package.json`, `Cargo.toml`, etc.)
// and isn't already trusted.
//
// Visual shape mirrors the /permissions overlay (T-3): rounded border in
// the accent color, three options on a single row (y / n / esc), one
// line of context above. Surfaces via the same `approval` slot in
// renderInner so it can't render alongside an active modal approval.
//
// Dismissal is session-only: pressing `n` or `esc` suppresses the prompt
// for the rest of the session but the next carlos launch will prompt
// again. The user can flip to "never" by typing `/untrust` which
// already records intent, or by editing `~/.carlos/trusted-workspaces.json`.

package chat

import (
	"os"
	"path/filepath"

	tea "github.com/charmbracelet/bubbletea"
	"github.com/charmbracelet/lipgloss"
)

// projectMarkers are the directory entries that, when present, make a
// cwd look like a real project worth prompting about. Anything not on
// this list (e.g. /tmp) won't trigger the first-launch prompt.
var projectMarkers = []string{
	".git",
	"go.mod",
	"package.json",
	"Cargo.toml",
	"pyproject.toml",
	"requirements.txt",
	"pom.xml",
	"build.gradle",
	"Gemfile",
	"composer.json",
	"deno.json",
	"Makefile",
}

// shouldOfferFirstTrustPrompt is the gate: workspace must be wired, cwd
// non-empty, NOT already trusted, and the cwd must look like a project.
// Returns false in test paths that don't pass a workspace.
func (m *Model) shouldOfferFirstTrustPrompt() bool {
	if m.workspace == nil {
		return false
	}
	if m.workspace.IsTrusted() {
		return false
	}
	cwd := m.workspace.Cwd()
	if cwd == "" {
		return false
	}
	for _, marker := range projectMarkers {
		if _, err := os.Stat(filepath.Join(cwd, marker)); err == nil {
			return true
		}
	}
	return false
}

// firstTrustOverlay implements Overlay for the first-launch workspace trust
// prompt. Uses PriorityLow so any modal overlay or tool approval naturally sits
// above it, while unrelated keys pass through to the composer.
type firstTrustOverlay struct {
	active    bool
	dismissed bool
}

func (o *firstTrustOverlay) ID() OverlayID             { return OverlayFirstTrust }
func (o *firstTrustOverlay) Priority() OverlayPriority { return PriorityLow }
func (o *firstTrustOverlay) Active(_ *Model) bool      { return o.active }

func (o *firstTrustOverlay) HandleKey(m *Model, msg tea.KeyMsg) (tea.Cmd, bool) {
	if !o.active {
		return nil, false
	}
	switch msg.String() {
	case "y", "Y":
		cmd := m.trustSlashEnable()
		o.dismiss(m)
		return cmd, true
	case "n", "N", "esc":
		o.dismiss(m)
		return nil, true
	}
	return nil, false
}

func (o *firstTrustOverlay) View(m *Model, width, _ int) string {
	if m.workspace == nil {
		return ""
	}
	return renderFirstTrustPrompt(m.workspace.Cwd(), width)
}

func (o *firstTrustOverlay) Close(m *Model) tea.Cmd {
	o.dismiss(m)
	return nil
}

func (o *firstTrustOverlay) dismiss(m *Model) {
	o.active = false
	o.dismissed = true
	m.overlays.Remove(OverlayFirstTrust)
	m.rerenderViewport()
}

// initFirstTrustPrompt is called once during chat Init. Opens the prompt when
// the gate passes; downstream rendering owns the rest.
func (m *Model) initFirstTrustPrompt() {
	if m.firstTrustOv.dismissed {
		return
	}
	if m.shouldOfferFirstTrustPrompt() {
		m.openFirstTrustPrompt()
	}
}

func (m *Model) openFirstTrustPrompt() {
	m.firstTrustOv.active = true
	m.overlays.Push(&m.firstTrustOv)
}

// renderFirstTrustPrompt is the bordered panel rendered when the user
// is in a project dir + untrusted on first launch. Lives in the same
// overlay slot as approval / permissions; precedence below approval +
// switcher so a modal approval always wins.
func renderFirstTrustPrompt(cwd string, w int) string {
	if w < 40 {
		w = 40
	}
	hintStyle := lipgloss.NewStyle().Foreground(colorMuted)
	keyStyle := lipgloss.NewStyle().Foreground(colorAccent).Bold(true)

	header := lipgloss.NewStyle().Bold(true).Foreground(colorAccent).Render("trust this workspace?")
	body := hintStyle.Render("cwd: " + cwd)
	hintLine := hintStyle.Render(
		"trusting auto-approves a small set of read-only bash commands (ls, pwd, cat, git status/diff/log, etc.) for this cwd. nothing else changes; mutating tools still prompt.",
	)
	actions := keyStyle.Render("y") + hintStyle.Render(" trust  ") +
		keyStyle.Render("n") + hintStyle.Render(" not now  ") +
		keyStyle.Render("esc") + hintStyle.Render(" skip")

	stack := lipgloss.JoinVertical(lipgloss.Left, header, "", body, hintLine, "", actions)
	box := lipgloss.NewStyle().
		Border(lipgloss.RoundedBorder()).
		BorderForeground(colorAccent).
		Padding(0, 1).
		Width(w - 2)
	return box.Render(stack)
}
