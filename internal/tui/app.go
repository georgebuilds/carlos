package tui

import (
	"errors"

	tea "charm.land/bubbletea/v2"

	"github.com/georgebuilds/carlos/internal/tui/chat"
	"github.com/georgebuilds/carlos/internal/tui/manage"
	"github.com/georgebuilds/carlos/internal/tui/termscrub"
)

// Mode identifies the active surface hosted by App.
type Mode int

const (
	ModeChat Mode = iota
	ModePlan
	ModeManage
	ModeDiff
	ModeSkills
)

// Option configures an App at construction time.
type Option func(*App)

// WithMode sets the initial active mode (defaults to ModeChat).
func WithMode(mode Mode) Option {
	return func(a *App) { a.mode = mode }
}

// WithChat wires the initial chat sub-model.
func WithChat(m *chat.Model) Option {
	return func(a *App) { a.chat = m }
}

// WithManage wires an explicit manage sub-model instance (useful when a
// manage factory is not needed, e.g. booting directly into ModeManage).
func WithManage(m *manage.Model) Option {
	return func(a *App) { a.manage = m }
}

// WithManageFactory registers a constructor invoked lazily whenever the user
// enters ModeManage via /agents.
func WithManageFactory(fn func() *manage.Model) Option {
	return func(a *App) { a.newManage = fn }
}

// WithSessionSwitcher registers the callback invoked on /resume (or when
// opening another session from manage) to stop the old session loop, start
// the resumed session loop, and build the replacement *chat.Model.
func WithSessionSwitcher(fn func(sessionID string) (*chat.Model, error)) Option {
	return func(a *App) { a.switchSession = fn }
}

// sessionSwitchedMsg delivers the asynchronous result of a session switch.
type sessionSwitchedMsg struct {
	sessionID string
	chat      *chat.Model
	err       error
}

// App is the root Bubbletea model composing the chat and manage surfaces
// inside a single tea.Program.
type App struct {
	mode          Mode
	chat          *chat.Model
	manage        *manage.Model
	newManage     func() *manage.Model
	switchSession func(sessionID string) (*chat.Model, error)

	width     int
	height    int
	quitting  bool
	switching bool
}

// New constructs a root App configured by opts.
func New(opts ...Option) *App {
	a := &App{mode: ModeChat}
	for _, opt := range opts {
		if opt != nil {
			opt(a)
		}
	}
	if a.chat != nil {
		a.chat.SetHosted(true)
	}
	if a.manage != nil {
		a.manage.SetHosted(true)
	}
	if a.mode == ModeManage && a.manage == nil && a.newManage != nil {
		a.manage = a.newManage()
		if a.manage != nil {
			a.manage.SetHosted(true)
		}
	}
	return a
}

// Mode returns the active surface mode.
func (a *App) Mode() Mode { return a.mode }

// Chat returns the currently hosted chat Model, or nil.
func (a *App) Chat() *chat.Model { return a.chat }

// Manage returns the currently hosted manage Model, or nil.
func (a *App) Manage() *manage.Model { return a.manage }

// Quitting reports whether App has initiated shutdown.
func (a *App) Quitting() bool { return a.quitting }

// Size returns the last terminal dimensions recorded from tea.WindowSizeMsg.
func (a *App) Size() (int, int) { return a.width, a.height }

// Run launches the single root tea.Program hosting App.
func (a *App) Run() error {
	if a.mode == ModeChat && a.chat == nil {
		return errors.New("tui: chat model is not wired")
	}
	if a.mode == ModeManage && a.manage == nil {
		return errors.New("tui: manage model is not wired")
	}
	p := tea.NewProgram(a,
		tea.WithFilter(termscrub.FilterTerminalLeaks))
	_, err := p.Run()
	return err
}

// Init initializes the initial active view and keeps the chat model initialized
// when booting directly into ModeManage so chat background pumps remain live.
func (a *App) Init() tea.Cmd {
	var cmds []tea.Cmd
	if a.chat != nil {
		cmds = append(cmds, a.chat.Init())
	}
	if a.mode == ModeManage {
		if a.manage == nil && a.newManage != nil {
			a.manage = a.newManage()
			if a.manage != nil {
				a.manage.SetHosted(true)
			}
		}
		if a.manage != nil {
			cmds = append(cmds, a.manage.Init())
		}
	}
	return batchCmds(cmds...)
}

// Update routes terminal input to the active surface, propagates window sizes,
// handles in-process mode/session transitions, and delivers background chat
// messages even while ModeManage is displayed.
func (a *App) Update(msg tea.Msg) (tea.Model, tea.Cmd) {
	switch msg := msg.(type) {
	case tea.QuitMsg:
		a.shutdown()
		return a, tea.Quit

	case tea.WindowSizeMsg:
		a.width = msg.Width
		a.height = msg.Height
		var cmds []tea.Cmd
		if a.chat != nil {
			cmds = append(cmds, a.updateChat(msg))
		}
		if a.manage != nil && a.mode == ModeManage {
			cmds = append(cmds, a.updateManage(msg))
		}
		return a, batchCmds(cmds...)

	case chat.OpenManageMsg:
		return a.enterManage()

	case manage.CloseManageMsg:
		return a.exitManage(msg.SessionID)

	case chat.ResumeSessionMsg:
		return a.startSessionSwitch(msg.SessionID)

	case sessionSwitchedMsg:
		return a.finishSessionSwitch(msg)

	case tea.KeyPressMsg, tea.PasteMsg, tea.MouseMsg:
		return a.updateActiveInput(msg)

	default:
		// Route non-input background messages (streaming, approvals, ticks,
		// shell updates, manage snapshots/focus) to their respective sub-models
		// regardless of active mode so chat stays live while manage is open.
		var cmds []tea.Cmd
		if a.chat != nil {
			cmd := a.updateChat(msg)
			cmds = append(cmds, cmd)
			if a.chat.Quitting() {
				a.shutdown()
				return a, batchCmds(cmds...)
			}
		}
		if a.manage != nil {
			cmd := a.updateManage(msg)
			cmds = append(cmds, cmd)
			if a.manage.Quitting() {
				a.shutdown()
				return a, batchCmds(cmds...)
			}
		}
		return a, batchCmds(cmds...)
	}
}

// View renders the currently active surface, or an empty frame while quitting.
func (a *App) View() tea.View {
	if a.quitting {
		return tea.View{AltScreen: true}
	}
	if a.mode == ModeManage {
		if a.manage == nil {
			return tea.View{AltScreen: true}
		}
		return a.manage.View()
	}
	if a.chat == nil {
		return tea.View{AltScreen: true}
	}
	return a.chat.View()
}

func (a *App) updateActiveInput(msg tea.Msg) (tea.Model, tea.Cmd) {
	if a.mode == ModeManage {
		if a.manage == nil {
			return a, nil
		}
		cmd := a.updateManage(msg)
		if a.manage.Quitting() {
			a.shutdown()
		}
		return a, cmd
	}
	if a.chat == nil {
		return a, nil
	}
	cmd := a.updateChat(msg)
	if a.chat.Quitting() {
		a.shutdown()
	}
	return a, cmd
}

func (a *App) enterManage() (tea.Model, tea.Cmd) {
	if a.mode == ModeManage {
		return a, nil
	}
	var mng *manage.Model
	if a.newManage != nil {
		mng = a.newManage()
	} else {
		mng = a.manage
	}
	if mng == nil {
		if a.chat != nil {
			a.chat.SetWarnStatus("/agents: manage view not wired")
		}
		return a, nil
	}
	mng.SetHosted(true)
	a.manage = mng
	a.mode = ModeManage

	var sizeCmd tea.Cmd
	if a.width > 0 && a.height > 0 {
		sizeCmd = a.updateManage(tea.WindowSizeMsg{Width: a.width, Height: a.height})
	}
	initCmd := a.manage.Init()
	return a, batchCmds(sizeCmd, initCmd)
}

func (a *App) exitManage(sessionID string) (tea.Model, tea.Cmd) {
	if a.mode != ModeManage {
		return a, nil
	}
	if a.manage != nil {
		a.manage.Pause()
	}
	a.mode = ModeChat

	var sizeCmd tea.Cmd
	if a.chat != nil && a.width > 0 && a.height > 0 {
		sizeCmd = a.updateChat(tea.WindowSizeMsg{Width: a.width, Height: a.height})
	}
	if sessionID != "" && (a.chat == nil || sessionID != a.chat.AgentID()) {
		_, switchCmd := a.startSessionSwitch(sessionID)
		return a, batchCmds(sizeCmd, switchCmd)
	}
	return a, sizeCmd
}

func (a *App) startSessionSwitch(sessionID string) (tea.Model, tea.Cmd) {
	if sessionID == "" {
		return a, nil
	}
	if a.chat != nil && sessionID == a.chat.AgentID() {
		return a, nil
	}
	if a.switchSession == nil {
		if a.chat != nil {
			a.chat.SetWarnStatus("/resume: session switching not wired")
		}
		return a, nil
	}
	if a.switching {
		return a, nil
	}
	a.switching = true
	fn := a.switchSession
	return a, func() tea.Msg {
		next, err := fn(sessionID)
		return sessionSwitchedMsg{
			sessionID: sessionID,
			chat:      next,
			err:       err,
		}
	}
}

func (a *App) finishSessionSwitch(msg sessionSwitchedMsg) (tea.Model, tea.Cmd) {
	a.switching = false
	if a.quitting {
		if msg.chat != nil {
			msg.chat.Close()
		}
		return a, nil
	}
	if msg.err != nil {
		if a.chat != nil {
			a.chat.SetWarnStatus("resume failed: " + msg.err.Error())
		}
		return a, nil
	}
	if msg.chat == nil {
		if a.chat != nil {
			a.chat.SetWarnStatus("resume failed: empty chat model")
		}
		return a, nil
	}
	if a.chat != nil {
		a.chat.Close()
	}
	if a.mode == ModeManage && a.manage != nil {
		a.manage.Pause()
	}
	msg.chat.SetHosted(true)
	a.chat = msg.chat
	a.mode = ModeChat

	var sizeCmd tea.Cmd
	if a.width > 0 && a.height > 0 {
		sizeCmd = a.updateChat(tea.WindowSizeMsg{Width: a.width, Height: a.height})
	}
	initCmd := a.chat.Init()
	return a, batchCmds(sizeCmd, initCmd)
}

func (a *App) updateChat(msg tea.Msg) tea.Cmd {
	updated, cmd := a.chat.Update(msg)
	if cm, ok := updated.(*chat.Model); ok {
		a.chat = cm
	}
	return cmd
}

func (a *App) updateManage(msg tea.Msg) tea.Cmd {
	updated, cmd := a.manage.Update(msg)
	if mm, ok := updated.(*manage.Model); ok {
		a.manage = mm
	}
	return cmd
}

func (a *App) shutdown() {
	a.quitting = true
	if a.chat != nil {
		a.chat.Close()
	}
	if a.manage != nil {
		a.manage.Pause()
	}
}

func batchCmds(cmds ...tea.Cmd) tea.Cmd {
	filtered := cmds[:0]
	for _, c := range cmds {
		if c != nil {
			filtered = append(filtered, c)
		}
	}
	switch len(filtered) {
	case 0:
		return nil
	case 1:
		return filtered[0]
	default:
		return tea.Batch(filtered...)
	}
}
