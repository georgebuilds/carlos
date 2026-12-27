package onboarding

import (
	"strings"

	"charm.land/bubbles/v2/textinput"
	tea "charm.land/bubbletea/v2"
	"charm.land/lipgloss/v2"

	"github.com/georgebuilds/carlos/internal/config"
)

// nameModel is screen 2: a single text input pre-filled with "Boss".
// Pressing enter on the default accepts it (the SPEC's "enter through it"
// affordance).
type nameModel struct {
	input textinput.Model
}

// nameResult is the payload emitted to Flow on advance.
type nameResult struct{ name string }

func newNameModel(initial string) nameModel {
	ti := textinput.New()
	ti.Placeholder = config.DefaultUserName
	// Prefer the caller-supplied initial; otherwise prefill with the
	// brand default "Boss" so "enter on empty" accepts it.
	if strings.TrimSpace(initial) == "" {
		ti.SetValue(config.DefaultUserName)
	} else {
		ti.SetValue(initial)
	}
	ti.CharLimit = 64
	ti.SetWidth(nameInputMax)
	ti.Prompt = "> "
	ti.Focus()
	return nameModel{input: ti}
}

// nameInputMax is the input's design width on a roomy pane; setWidth
// shrinks below it when the pane is narrow.
const nameInputMax = 32

// setWidth re-fits the input to the current right-pane width so the field
// tracks terminal resizes instead of overflowing at its constructed size.
func (m *nameModel) setWidth(paneW int) {
	m.input.SetWidth(fitInputWidth(paneW, nameInputMax))
}

func (m nameModel) Init() tea.Cmd { return textinput.Blink }

func (m nameModel) Update(msg tea.Msg) (tea.Model, tea.Cmd) {
	if k, ok := msg.(tea.KeyPressMsg); ok {
		switch k.String() {
		case "enter":
			name := strings.TrimSpace(m.input.Value())
			if name == "" {
				name = config.DefaultUserName
			}
			return m, nextScreen(nameResult{name: name})
		}
	}
	var cmd tea.Cmd
	m.input, cmd = m.input.Update(msg)
	return m, cmd
}

func (m nameModel) View() tea.View { return tea.NewView(m.renderView()) }

func (m nameModel) renderView() string {
	// Title is owned by Flow.renderRightPane; here we render only the
	// body (hint + input). Double-printing the title was the original
	// "appears twice" bug.
	intro := styleHint.Render("setting up your personal frame, the one carlos opens by default.")
	more := styleHint.Render("add work, side, or research frames later with /frame new or Ctrl+F.")
	hint := styleHint.Render("press enter to continue")
	return lipgloss.JoinVertical(lipgloss.Left,
		intro,
		more,
		"",
		m.input.View(),
		"",
		hint,
	)
}
