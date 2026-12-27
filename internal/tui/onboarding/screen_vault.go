package onboarding

import (
	"os"
	"path/filepath"
	"strings"

	"charm.land/bubbles/v2/textinput"
	tea "charm.land/bubbletea/v2"
	"charm.land/lipgloss/v2"
	"github.com/georgebuilds/carlos/internal/notes"
)

// DefaultVaultPath returns the suggested vault location. We keep notes
// inside ~/.carlos/ so the rest of carlos's state (config, state.db,
// artifacts) and the user's notes share one backup surface and one
// mental model - "carlos's stuff lives here".
//
// Users who already have an Obsidian vault override this in one
// keystroke from the onboarding screen. Empty home dir falls back to
// a relative path the way config.DefaultPath does.
func DefaultVaultPath() string {
	home, err := os.UserHomeDir()
	if err != nil || home == "" {
		return filepath.Join(".carlos", "notes")
	}
	return filepath.Join(home, ".carlos", "notes")
}

// vaultModel is the vault-path picker. Single text input prefilled with
// the default; empty input falls back to the default; on submit we
// MkdirAll the chosen path at 0o700, detect OKF vs legacy Obsidian, and
// scaffold a valid OKF v0.3 bundle when the target directory is empty.
type vaultModel struct {
	input textinput.Model
	// detected holds the live non-destructive format probe for the typed path.
	detected notes.VaultInspection
	// mkdirErr captures a failure to create or scaffold the chosen directory so
	// we can surface it without crashing the onboarding flow.
	mkdirErr error
}

// vaultResult is what Flow consumes on advance.
type vaultResult struct {
	path   string
	format string
}

func newVaultModel() vaultModel {
	return newVaultModelWithInitial(DefaultVaultPath())
}

func newVaultModelWithInitial(initial string) vaultModel {
	def := DefaultVaultPath()
	val := strings.TrimSpace(initial)
	if val == "" {
		val = def
	}
	ti := textinput.New()
	ti.Placeholder = def
	ti.SetValue(val)
	ti.CharLimit = 256
	ti.SetWidth(vaultInputMax)
	ti.Prompt = "> "
	ti.Focus()
	m := vaultModel{input: ti}
	m.refreshDetection()
	return m
}

func (m *vaultModel) refreshDetection() {
	raw := strings.TrimSpace(m.input.Value())
	if raw == "" {
		raw = DefaultVaultPath()
	}
	insp, err := notes.InspectVaultDir(expandTilde(raw))
	if err != nil {
		m.detected = notes.VaultInspection{Format: notes.FormatOKF}
		return
	}
	m.detected = insp
}

// vaultInputMax is the vault-path input's design width on a roomy pane;
// setWidth shrinks below it on a narrow terminal.
const vaultInputMax = 48

// setWidth re-fits the input to the current right-pane width so the field
// tracks terminal resizes instead of overflowing at its constructed size.
func (m *vaultModel) setWidth(paneW int) {
	m.input.SetWidth(fitInputWidth(paneW, vaultInputMax))
}

func (m vaultModel) Init() tea.Cmd { return textinput.Blink }

func (m vaultModel) Update(msg tea.Msg) (tea.Model, tea.Cmd) {
	if k, ok := msg.(tea.KeyPressMsg); ok {
		if k.String() == "enter" {
			raw := strings.TrimSpace(m.input.Value())
			if raw == "" {
				raw = DefaultVaultPath()
			}
			path := expandTilde(raw)
			// MkdirAll is idempotent - re-running onboarding against
			// an existing vault is a no-op. 0o700 matches ~/.carlos.
			if err := os.MkdirAll(path, 0o700); err != nil {
				m.mkdirErr = err
				return m, nil
			}
			format, err := notes.ResolveVaultFormat("", path)
			if err != nil {
				m.mkdirErr = err
				return m, nil
			}
			if format == notes.FormatOKF {
				if _, err := notes.ScaffoldOKFBundle(path); err != nil {
					m.mkdirErr = err
					return m, nil
				}
			}
			m.mkdirErr = nil
			return m, nextScreen(vaultResult{path: path, format: format})
		}
	}
	var cmd tea.Cmd
	m.input, cmd = m.input.Update(msg)
	m.refreshDetection()
	return m, cmd
}

// View renders the body only - Flow.renderRightPane owns the title.
func (m vaultModel) View() tea.View { return tea.NewView(m.renderView()) }

func (m vaultModel) renderView() string {
	var sb strings.Builder
	sb.WriteString(styleHint.Render(
		"Where should carlos store notes the notes_* tools read and write?"))
	sb.WriteString("\n")
	sb.WriteString(styleHint.Render(
		"Press enter for the default OKF v0.3 bundle, or paste an existing vault path."))
	sb.WriteString("\n\n")
	sb.WriteString(m.input.View())
	sb.WriteString("\n\n")
	sb.WriteString(m.renderDetectedBadge())
	if m.mkdirErr != nil {
		// Stay on the screen so the user can correct the path. Errors
		// here are usually "you typed /Volumes/missing" or "perm
		// denied" - both recoverable by editing the field.
		errStyle := lipgloss.NewStyle().Foreground(colorAccent).Bold(true)
		sb.WriteString("\n\n")
		sb.WriteString(errStyle.Render("couldn't create that path: "))
		sb.WriteString(styleHint.Render(m.mkdirErr.Error()))
	}
	return sb.String()
}

func (m vaultModel) renderDetectedBadge() string {
	label := styleKey.Render("format: ")
	switch {
	case m.detected.HasOKFIndex:
		return label + styleHint.Render("OKF v0.3 (existing bundle detected; will attach without overwriting)")
	case m.detected.Format == notes.FormatObsidian:
		return label + styleHint.Render("legacy Obsidian (deprecated; attaches non-destructively; run 'carlos notes migrate' when ready)")
	case !m.detected.Exists || m.detected.Empty:
		return label + styleHint.Render("OKF v0.3 (new bundle; will scaffold index.md, log.md, personal/index.md)")
	default:
		return label + styleHint.Render("OKF v0.3")
	}
}

// expandTilde resolves a leading "~" or "~/" against $HOME. Anything
// else is returned verbatim. Kept package-local because none of the
// other screens need it; the model screen accepts opaque IDs and the
// daemon screen takes a bool.
func expandTilde(p string) string {
	if p == "~" {
		if h, err := os.UserHomeDir(); err == nil {
			return h
		}
		return p
	}
	if strings.HasPrefix(p, "~/") {
		if h, err := os.UserHomeDir(); err == nil {
			return filepath.Join(h, p[2:])
		}
	}
	return p
}
