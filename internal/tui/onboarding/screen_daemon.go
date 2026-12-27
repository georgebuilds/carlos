package onboarding

import (
	"strings"

	tea "charm.land/bubbletea/v2"
)

// daemonModel is screen 5: a single y/N prompt asking whether to enable
// the background daemon. Default is NO - daemon enables future remote
// gateways (Telegram, Discord, scheduled runs) but the TUI works without
// it, so opt-in keeps the surface area minimal.
//
// This screen ONLY records the user's choice into config. The actual
// launchd/systemd unit install runs behind `carlos daemon enable` (see
// internal/daemon/unit_macos.go + unit_linux.go); runtime_tui.go prints
// a hint pointing the user there when they opt in here.
type daemonModel struct {
	choice  bool // current toggle; default false (or the preloaded initial)
	decided bool // true once user confirmed
	// preloaded is true when this screen was opened in --only mode against
	// an existing config; the View then frames the prompt around "keep
	// current" instead of "set fresh". Without this, pressing enter on an
	// already-enabled daemon would silently disable it.
	preloaded bool
}

// daemonResult is the payload returned on advance.
type daemonResult struct{ enabled bool }

func newDaemonModel() daemonModel { return daemonModel{choice: false} }

// newDaemonModelWithInitial preloads the current toggle from existing
// config. The --only daemon path uses this so `enter` keeps current
// state rather than defaulting to "no".
func newDaemonModelWithInitial(initial bool) daemonModel {
	return daemonModel{choice: initial, preloaded: true}
}

func (m daemonModel) Init() tea.Cmd { return nil }

func (m daemonModel) Update(msg tea.Msg) (tea.Model, tea.Cmd) {
	if k, ok := msg.(tea.KeyPressMsg); ok {
		switch strings.ToLower(k.String()) {
		case "y":
			m.choice = true
			return m, nextScreen(daemonResult{enabled: true})
		case "n":
			m.choice = false
			return m, nextScreen(daemonResult{enabled: false})
		case "enter":
			// Enter accepts the default (no), matching the
			// "press enter through it" affordance.
			return m, nextScreen(daemonResult{enabled: m.choice})
		}
	}
	return m, nil
}

func (m daemonModel) View() tea.View { return tea.NewView(m.renderView()) }

func (m daemonModel) renderView() string {
	// Title owned by Flow.renderRightPane; we render the body only.
	var sb strings.Builder
	sb.WriteString(styleHint.Render("the daemon runs in the background so carlos can:"))
	sb.WriteString("\n\n")
	sb.WriteString(styleHint.Render("   - fire scheduled runs (\"every weekday at 9am, summarize my inbox\")"))
	sb.WriteString("\n")
	sb.WriteString(styleHint.Render("   - receive messages from telegram / ntfy / signal"))
	sb.WriteString("\n")
	sb.WriteString(styleHint.Render("   - post a daily digest"))
	sb.WriteString("\n\n")
	sb.WriteString(styleHint.Render("without the daemon, carlos only runs when you launch him."))
	sb.WriteString("\n\n")
	if m.preloaded {
		if m.choice {
			sb.WriteString("currently enabled. keep it on?")
		} else {
			sb.WriteString("currently disabled. enable now?")
		}
		sb.WriteString("\n\n")
		sb.WriteString("   ")
		sb.WriteString(styleKey.Render("[enter]"))
		sb.WriteString(styleHint.Render(" keep current"))
		sb.WriteString("\n")
		sb.WriteString("   ")
		sb.WriteString(styleKey.Render("[y]"))
		sb.WriteString(styleHint.Render("     yes, enable"))
		sb.WriteString("\n")
		sb.WriteString("   ")
		sb.WriteString(styleKey.Render("[n]"))
		sb.WriteString(styleHint.Render("     no, disable"))
		return sb.String()
	}
	sb.WriteString("enable now?")
	sb.WriteString("\n\n")
	sb.WriteString("   ")
	sb.WriteString(styleKey.Render("[enter]"))
	sb.WriteString(styleHint.Render(" no, just the tui for now"))
	sb.WriteString("\n")
	sb.WriteString("   ")
	sb.WriteString(styleKey.Render("[y]"))
	sb.WriteString(styleHint.Render("     yes, install the background service"))
	return sb.String()
}
