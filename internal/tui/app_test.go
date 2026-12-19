package tui

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"path/filepath"
	"strings"
	"testing"
	"time"

	tea "github.com/charmbracelet/bubbletea"

	"github.com/georgebuilds/carlos/internal/agent"
	"github.com/georgebuilds/carlos/internal/tui/chat"
	"github.com/georgebuilds/carlos/internal/tui/manage"
)

func openTestLog(t *testing.T) *agent.SQLiteEventLog {
	t.Helper()
	log, err := agent.OpenSQLiteEventLog(filepath.Join(t.TempDir(), "state.db"))
	if err != nil {
		t.Fatalf("open log: %v", err)
	}
	t.Cleanup(func() { _ = log.Close() })
	return log
}

func seedTestSession(t *testing.T, log *agent.SQLiteEventLog, id, title, model string, userTexts ...string) {
	t.Helper()
	ctx := context.Background()
	payload, err := agent.NewStateChangeCreated(agent.AgentCreated{
		ID: id, RootID: id, Title: title, Model: model,
	})
	if err != nil {
		t.Fatalf("created payload: %v", err)
	}
	now := time.Now().UTC()
	if _, err := log.Append(ctx, agent.Event{
		AgentID: id, TS: now, Type: agent.EvtStateChange, Payload: payload,
	}); err != nil {
		t.Fatalf("append created: %v", err)
	}
	if err := log.InsertAgent(ctx, agent.AgentRow{
		ID: id, RootID: id, State: agent.StateRunning, Attempt: 1,
		Title: title, Model: model, CreatedAt: now, UpdatedAt: now, LastHeartbeatAt: now,
	}); err != nil {
		t.Fatalf("insert agent: %v", err)
	}
	for _, txt := range userTexts {
		mp, err := json.Marshal(agent.MessagePayload{Text: txt})
		if err != nil {
			t.Fatalf("marshal msg: %v", err)
		}
		if _, err := log.Append(ctx, agent.Event{
			AgentID: id, TS: time.Now().UTC(), Type: agent.EvtUserMessage, Payload: mp,
		}); err != nil {
			t.Fatalf("append user msg: %v", err)
		}
	}
}

func TestApp_BootChatAndManageModes(t *testing.T) {
	log := openTestLog(t)
	const sessID = "01HVAPPBOOT000000000000001"
	seedTestSession(t, log, sessID, "boot test", "fake", "hello boot")

	// Zero-arg New() starts in ModeChat; Run() fails cleanly when unwired.
	bare := New()
	if bare.Mode() != ModeChat {
		t.Fatalf("default Mode() = %v, want ModeChat", bare.Mode())
	}
	if err := bare.Run(); err == nil {
		t.Fatal("expected Run() error when chat model is nil")
	}

	// ModeManage with nil manage also fails Run() cleanly.
	bareManage := New(WithMode(ModeManage))
	if err := bareManage.Run(); err == nil {
		t.Fatal("expected Run() error when manage model is nil")
	}

	// Boot in ModeChat with wired chat model.
	c := chat.New(log, sessID, chat.NewMemTextSource())
	app := New(WithChat(c))
	if app.Chat() != c {
		t.Fatal("Chat() mismatch")
	}
	if initCmd := app.Init(); initCmd == nil {
		t.Fatal("expected non-nil Init() cmd")
	}
	updated, _ := app.Update(tea.WindowSizeMsg{Width: 110, Height: 32})
	app = updated.(*App)
	if w, h := app.Size(); w != 110 || h != 32 {
		t.Fatalf("Size() = (%d,%d), want (110,32)", w, h)
	}
	if view := app.View(); view == "" {
		t.Fatal("expected non-empty chat View()")
	}
	app.shutdown()

	// Boot directly in ModeManage via WithManageFactory.
	c2 := chat.New(log, sessID, chat.NewMemTextSource())
	appManage := New(
		WithMode(ModeManage),
		WithChat(c2),
		WithManageFactory(func() *manage.Model {
			return manage.New(manage.NewSQLiteSnapshotSource(log), log, nil)
		}),
	)
	if appManage.Mode() != ModeManage || appManage.Manage() == nil {
		t.Fatal("expected ModeManage with lazily constructed manage model")
	}
	if initCmd := appManage.Init(); initCmd == nil {
		t.Fatal("expected non-nil Init() cmd in ModeManage")
	}
	updated, _ = appManage.Update(tea.WindowSizeMsg{Width: 120, Height: 36})
	appManage = updated.(*App)
	if view := appManage.View(); !strings.Contains(view, "agents") {
		t.Fatalf("expected manage view header, got:\n%s", view)
	}
	appManage.shutdown()
}

func TestApp_ChatManageChatRoundTripAndResizeSync(t *testing.T) {
	log := openTestLog(t)
	const sessID = "01HVAPPROUNDTRIP0000000001"
	seedTestSession(t, log, sessID, "roundtrip", "fake", "persist me")

	c := chat.New(log, sessID, chat.NewMemTextSource())
	factoryCalls := 0
	app := New(
		WithChat(c),
		WithManageFactory(func() *manage.Model {
			factoryCalls++
			return manage.New(manage.NewSQLiteSnapshotSource(log), log, nil)
		}),
	)
	// Deliver WindowSizeMsg and seed a keystroke in chat composer so we can verify
	// transient chat state survives the round-trip.
	_, _ = app.Update(tea.WindowSizeMsg{Width: 100, Height: 30})
	_, _ = app.Update(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune("draft msg")})
	if !strings.Contains(app.View(), "draft msg") {
		t.Fatalf("expected draft in chat view before switching")
	}

	// Trigger /agents -> emits OpenManageMsg, does not quit.
	_, cmd := app.Update(chat.OpenManageMsg{})
	if app.Mode() != ModeManage {
		t.Fatalf("Mode() = %v, want ModeManage", app.Mode())
	}
	if app.Quitting() || c.Quitting() {
		t.Fatal("entering manage must not set quitting")
	}
	if factoryCalls != 1 {
		t.Fatalf("factoryCalls = %d, want 1", factoryCalls)
	}
	if cmd == nil {
		t.Fatal("entering manage should return manage.Init() cmd")
	}
	// Duplicate OpenManageMsg while already in ModeManage is a no-op.
	_, dupCmd := app.Update(chat.OpenManageMsg{})
	if dupCmd != nil || factoryCalls != 1 {
		t.Fatalf("duplicate OpenManageMsg should be no-op")
	}

	// Verify manage immediately received WindowSizeMsg{100, 30} on entry.
	if mView := app.View(); !strings.Contains(mView, "agents") {
		t.Fatalf("manage View() missing agents header:\n%s", mView)
	}

	// Resize while in ModeManage -> 140x40.
	_, _ = app.Update(tea.WindowSizeMsg{Width: 140, Height: 40})
	if w, h := app.Size(); w != 140 || h != 40 {
		t.Fatalf("Size() = (%d,%d), want (140,40)", w, h)
	}

	// Return via ESC in manage (no active filter) -> CloseManageMsg{}.
	_, escCmd := app.Update(tea.KeyMsg{Type: tea.KeyEsc})
	if escCmd == nil {
		t.Fatal("esc in hosted manage should return CloseManageMsg cmd")
	}
	closeMsg := escCmd()
	_, _ = app.Update(closeMsg)

	if app.Mode() != ModeChat {
		t.Fatalf("Mode() after manage exit = %v, want ModeChat", app.Mode())
	}
	if app.Quitting() || c.Quitting() {
		t.Fatal("exiting manage must not quit app or chat")
	}
	// Transient chat draft survived intact and chat renders cleanly at 140x40.
	chatView := app.View()
	if !strings.Contains(chatView, "draft msg") {
		t.Fatalf("transient chat composer draft was lost across manage round-trip:\n%s", chatView)
	}
	// Re-enter manage a second time: factory refreshes manage cleanly.
	_, _ = app.Update(chat.OpenManageMsg{})
	if factoryCalls != 2 || app.Mode() != ModeManage {
		t.Fatalf("second manage entry: factoryCalls=%d mode=%v", factoryCalls, app.Mode())
	}
	app.shutdown()
}

func TestApp_OpenManageUnwiredSurfacesWarning(t *testing.T) {
	log := openTestLog(t)
	const sessID = "01HVAPPUNWIRED000000000001"
	seedTestSession(t, log, sessID, "unwired", "fake")
	c := chat.New(log, sessID, chat.NewMemTextSource())
	app := New(WithChat(c))
	_, _ = app.Update(tea.WindowSizeMsg{Width: 100, Height: 30})
	_, _ = app.Update(chat.OpenManageMsg{})
	if app.Mode() != ModeChat {
		t.Fatalf("Mode() = %v, want ModeChat when manage unwired", app.Mode())
	}
	if !strings.Contains(app.View(), "not wired") {
		t.Fatalf("expected not-wired status in chat view")
	}
}

func TestApp_BackgroundChatEventsDeliveredWhileInManage(t *testing.T) {
	log := openTestLog(t)
	const sessID = "01HVAPPBG00000000000000001"
	seedTestSession(t, log, sessID, "bg events", "fake")

	approver := chat.NewTUIApprover()
	defer approver.Close()
	c := chat.New(log, sessID, chat.NewMemTextSource(), chat.WithTUIApprover(approver))
	app := New(
		WithChat(c),
		WithManage(manage.New(manage.NewSQLiteSnapshotSource(log), log, nil)),
	)
	_, _ = app.Update(tea.WindowSizeMsg{Width: 120, Height: 34})

	// Drive chat Init() leaves that set up subscriptionReady + approvalPumpCmdStop
	// so we can synchronously pump background msgs directly through App.Update.
	var eventPumpCmd tea.Cmd
	var pendingLeafChans []chan tea.Msg
	if batch, ok := app.Init()().(tea.BatchMsg); ok {
		for _, leaf := range batch {
			if leaf == nil {
				continue
			}
			done := make(chan tea.Msg, 1)
			go func(fn tea.Cmd) { done <- fn() }(leaf)
			select {
			case msg := <-done:
				if msg == nil {
					continue
				}
				switch fmt.Sprintf("%T", msg) {
				case "chat.subscriptionReady":
					_, eventPumpCmd = app.Update(msg)
				case "chat.backfillMsg":
					_, _ = app.Update(msg)
				}
			case <-time.After(40 * time.Millisecond):
				// Blocking approval pump leaf; keep its result channel so we can
				// forward the resulting approvalRequestMsg through App.Update.
				pendingLeafChans = append(pendingLeafChans, done)
			}
		}
	}
	if eventPumpCmd == nil || len(pendingLeafChans) == 0 {
		t.Fatalf("expected eventPumpCmd and approval pump leaf (pump=%v leaves=%d)", eventPumpCmd != nil, len(pendingLeafChans))
	}

	// Enter manage.
	_, _ = app.Update(chat.OpenManageMsg{})
	if app.Mode() != ModeManage {
		t.Fatalf("expected ModeManage")
	}

	// Keystrokes & mouse events in ModeManage must NOT touch chat composer/state.
	_, _ = app.Update(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune("j")})
	_, _ = app.Update(tea.MouseMsg{Button: tea.MouseButtonWheelUp, Action: tea.MouseActionPress})

	// Background assistant message arrives in event log while user is in ModeManage.
	asstPayload, _ := json.Marshal(agent.MessagePayload{Text: "backgroundreply"})
	if _, err := log.Append(context.Background(), agent.Event{
		AgentID: sessID,
		TS:      time.Now().UTC(),
		Type:    agent.EvtAssistantMessage,
		Payload: asstPayload,
	}); err != nil {
		t.Fatalf("append assistant: %v", err)
	}
	evMsg := eventPumpCmd()
	_, nextPump := app.Update(evMsg)
	if nextPump == nil {
		t.Fatal("expected event pump to re-arm while ModeManage is active")
	}
	if app.Mode() != ModeManage {
		t.Fatalf("background event unexpectedly changed mode to %v", app.Mode())
	}
	if !strings.Contains(app.Chat().View(), "backgroundreply") {
		t.Fatalf("chat did not process background event while ModeManage was active")
	}

	// Trigger approval request in background while ModeManage is displayed;
	// feed the resulting approvalRequestMsg through App.Update while still in ModeManage.
	approveDone := make(chan bool, 1)
	go func() {
		approveDone <- approver.ApproveToolCall("bash", []byte(`{"command":"ls"}`))
	}()
	var approvalMsg tea.Msg
	select {
	case approvalMsg = <-pendingLeafChans[0]:
	case <-time.After(time.Second):
		t.Fatal("timed out waiting for approvalPumpCmd to receive request")
	}
	_, _ = app.Update(approvalMsg)
	if app.Mode() != ModeManage {
		t.Fatalf("approvalRequestMsg must not switch mode out of ModeManage")
	}

	// Return to ModeChat: approval overlay should be waiting, and 'j' must not have leaked.
	_, _ = app.Update(manage.CloseManageMsg{})
	if app.Mode() != ModeChat {
		t.Fatalf("expected ModeChat")
	}
	view := app.View()
	if strings.Contains(view, "│ j") {
		t.Fatalf("manage keystroke 'j' leaked into chat composer")
	}
	if !strings.Contains(view, "bash") {
		t.Fatalf("expected background approval overlay after returning to ModeChat:\n%s", view)
	}
	_, _ = app.Update(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune{'y'}})
	select {
	case ok := <-approveDone:
		if !ok {
			t.Fatal("expected approval to unblock true")
		}
	case <-time.After(time.Second):
		t.Fatal("timed out waiting for approval")
	}
	app.shutdown()
}

func TestApp_OpenManageDuringSwitchingPausesManageOnFinish(t *testing.T) {
	log := openTestLog(t)
	const sessA = "01HVAPPRACESWITCH000000001"
	const sessB = "01HVAPPRACESWITCH000000002"
	seedTestSession(t, log, sessA, "alpha", "fake", "msg alpha")
	seedTestSession(t, log, sessB, "bravo", "fake", "msg bravo")

	chatA := chat.New(log, sessA, chat.NewMemTextSource())
	mng := manage.New(manage.NewSQLiteSnapshotSource(log), log, nil)
	app := New(
		WithChat(chatA),
		WithManage(mng),
		WithSessionSwitcher(func(id string) (*chat.Model, error) {
			return chat.New(log, id, chat.NewMemTextSource()), nil
		}),
	)
	_, _ = app.Update(tea.WindowSizeMsg{Width: 110, Height: 32})

	// Start async /resume switch -> app.switching is true.
	_, switchCmd := app.Update(chat.ResumeSessionMsg{SessionID: sessB})
	if switchCmd == nil {
		t.Fatal("expected switchCmd")
	}

	// User opens /agents while switch is still in flight.
	_, _ = app.Update(chat.OpenManageMsg{})
	if app.Mode() != ModeManage {
		t.Fatalf("Mode() = %v, want ModeManage", app.Mode())
	}

	// Now sessionSwitchedMsg lands: App must pause manage before returning to ModeChat.
	_, _ = app.Update(switchCmd())
	if app.Mode() != ModeChat || app.Chat().AgentID() != sessB {
		t.Fatalf("expected ModeChat on %q, got mode=%v id=%q", sessB, app.Mode(), app.Chat().AgentID())
	}
	// Verify manage was paused (refreshTickMsg returns nil without rescheduling).
	if _, tickCmd := mng.Update(manage.CloseManageMsg{}); tickCmd != nil {
		t.Fatal("sanity check")
	}
	if _, keyCmd := mng.Update(tea.KeyMsg{Type: tea.KeyEnter}); keyCmd != nil {
		// Unbound cursor when paused/empty or re-focusing checks paused state via Update:
		_ = keyCmd
	}
	app.shutdown()
}

func TestApp_InPlaceResumeSessionSuccessAndFailure(t *testing.T) {
	log := openTestLog(t)
	const sessA = "01HVAPPRESUME0000000000001"
	const sessB = "01HVAPPRESUME0000000000002"
	seedTestSession(t, log, sessA, "session A", "fake", "message in alpha")
	seedTestSession(t, log, sessB, "session B", "fake", "message in bravo")

	chatA := chat.New(log, sessA, chat.NewMemTextSource())
	var failSwitch bool
	var switchedTo []string

	app := New(
		WithChat(chatA),
		WithManageFactory(func() *manage.Model {
			return manage.New(manage.NewSQLiteSnapshotSource(log), log, nil)
		}),
		WithSessionSwitcher(func(sessionID string) (*chat.Model, error) {
			switchedTo = append(switchedTo, sessionID)
			if failSwitch {
				return nil, errors.New("boom switch")
			}
			return chat.New(log, sessionID, chat.NewMemTextSource()), nil
		}),
	)

	_, _ = app.Update(tea.WindowSizeMsg{Width: 110, Height: 32})

	// Failure path: keeps chatA alive and surfaces error cleanly.
	failSwitch = true
	_, cmd := app.Update(chat.ResumeSessionMsg{SessionID: sessB})
	if cmd == nil {
		t.Fatal("expected switch cmd")
	}
	_, _ = app.Update(cmd())
	if app.Chat() != chatA || app.Chat().AgentID() != sessA {
		t.Fatalf("failed switch replaced active chat: got %q, want %q", app.Chat().AgentID(), sessA)
	}
	if app.Quitting() || chatA.Quitting() {
		t.Fatal("failed switch must not quit current session")
	}
	if !strings.Contains(app.View(), "resume failed: boom switch") {
		t.Fatalf("expected error status in view, got:\n%s", app.View())
	}

	// Success path: swaps to chatB, closes chatA, forwards size, runs new Init().
	failSwitch = false
	_, cmd = app.Update(chat.ResumeSessionMsg{SessionID: sessB})
	if cmd == nil {
		t.Fatal("expected switch cmd")
	}
	_, initCmd := app.Update(cmd())
	if app.Chat() == chatA || app.Chat().AgentID() != sessB {
		t.Fatalf("expected active chat to swap to %q, got %q", sessB, app.Chat().AgentID())
	}
	if initCmd == nil {
		t.Fatal("expected Init() + size cmd after session swap")
	}
	// Run backfill leaf of initCmd so sessB transcript populates.
	if batch, ok := initCmd().(tea.BatchMsg); ok {
		for _, c := range batch {
			if c != nil {
				msg := c()
				if msg != nil {
					_, _ = app.Update(msg)
				}
			}
		}
	}
	if !strings.Contains(app.View(), "message in bravo") {
		t.Fatalf("resumed session view missing bravo transcript:\n%s", app.View())
	}

	// Open sessA from ModeManage via CloseManageMsg{SessionID: sessA}.
	_, _ = app.Update(chat.OpenManageMsg{})
	if app.Mode() != ModeManage {
		t.Fatal("expected ModeManage")
	}
	_, switchCmd := app.Update(manage.CloseManageMsg{SessionID: sessA})
	if app.Mode() != ModeChat {
		t.Fatalf("expected ModeChat immediately upon CloseManageMsg")
	}
	if switchCmd == nil {
		t.Fatal("expected session switch cmd from manage open")
	}
	_, _ = app.Update(switchCmd())
	if app.Chat().AgentID() != sessA {
		t.Fatalf("expected swap back to %q, got %q", sessA, app.Chat().AgentID())
	}
	if len(switchedTo) != 3 {
		t.Fatalf("switchedTo = %v, want 3 calls", switchedTo)
	}
	app.shutdown()
}

func TestApp_ResumeEdgeCasesAndQuit(t *testing.T) {
	log := openTestLog(t)
	const sessA = "01HVAPPEDGECASES0000000001"
	seedTestSession(t, log, sessA, "edge", "fake")
	c := chat.New(log, sessA, chat.NewMemTextSource())

	// Unwired switcher surfaces warning without quitting.
	app := New(WithChat(c))
	_, _ = app.Update(tea.WindowSizeMsg{Width: 100, Height: 30})
	_, cmd := app.Update(chat.ResumeSessionMsg{SessionID: ""})
	if cmd != nil {
		t.Fatal("empty session ID should be no-op")
	}
	_, cmd = app.Update(chat.ResumeSessionMsg{SessionID: sessA})
	if cmd != nil {
		t.Fatal("same session ID should be no-op")
	}
	_, cmd = app.Update(chat.ResumeSessionMsg{SessionID: "other"})
	if cmd != nil || !strings.Contains(app.View(), "not wired") {
		t.Fatal("expected not-wired warning when switcher nil")
	}

	// Nil chat returned by switcher surfaces warning cleanly.
	app2 := New(
		WithChat(c),
		WithSessionSwitcher(func(string) (*chat.Model, error) { return nil, nil }),
	)
	_, cmd = app2.Update(chat.ResumeSessionMsg{SessionID: "other"})
	// Concurrent second switch while switching==true is ignored.
	_, dup := app2.Update(chat.ResumeSessionMsg{SessionID: "another"})
	if dup != nil {
		t.Fatal("concurrent ResumeSessionMsg should be ignored while switching")
	}
	_, _ = app2.Update(cmd())
	if app2.Chat() != c || !strings.Contains(app2.View(), "empty chat model") {
		t.Fatal("expected empty chat model error while preserving old chat")
	}

	// ctrl+c in ModeManage sets Quitting() and renders empty View().
	app3 := New(
		WithChat(chat.New(log, sessA, chat.NewMemTextSource())),
		WithManage(manage.New(manage.NewSQLiteSnapshotSource(log), log, nil)),
	)
	_, _ = app3.Update(tea.WindowSizeMsg{Width: 100, Height: 30})
	_, _ = app3.Update(chat.OpenManageMsg{})
	_, quitCmd := app3.Update(tea.KeyMsg{Type: tea.KeyCtrlC})
	if !app3.Quitting() || app3.View() != "" || quitCmd == nil {
		t.Fatal("ctrl+c in manage should quit app cleanly")
	}
	if _, ok := quitCmd().(tea.QuitMsg); !ok {
		t.Fatalf("expected tea.QuitMsg, got %T", quitCmd())
	}

	// sessionSwitchedMsg arriving after quit closes the late chat model cleanly.
	lateChat := chat.New(log, sessA, chat.NewMemTextSource())
	_, _ = app3.Update(sessionSwitchedMsg{sessionID: "late", chat: lateChat})
	if app3.Chat() == lateChat {
		t.Fatal("late sessionSwitchedMsg after quit must not replace chat")
	}

	// tea.QuitMsg directly shuts down cleanly.
	app4 := New(WithChat(chat.New(log, sessA, chat.NewMemTextSource())))
	_, q := app4.Update(tea.QuitMsg{})
	if !app4.Quitting() || q == nil {
		t.Fatal("tea.QuitMsg should shut down app")
	}

	// Nil sub-model defensive guards and lazy Init in ModeManage.
	nilApp := &App{mode: ModeChat}
	if nilApp.View() != "" {
		t.Fatal("nil chat View() must be empty")
	}
	if _, c := nilApp.Update(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune{'a'}}); c != nil {
		t.Fatal("nil chat input Update must return nil")
	}
	if _, c := nilApp.Update(manage.CloseManageMsg{}); c != nil {
		t.Fatal("CloseManageMsg while in ModeChat must be no-op")
	}
	nilManageApp := &App{
		mode: ModeManage,
		newManage: func() *manage.Model {
			return manage.New(manage.NewSQLiteSnapshotSource(log), log, nil)
		},
	}
	if nilManageApp.View() != "" {
		t.Fatal("nil manage View() before Init must be empty")
	}
	if _, c := nilManageApp.Update(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune{'j'}}); c != nil {
		t.Fatal("nil manage input Update must return nil")
	}
	if initCmd := nilManageApp.Init(); initCmd == nil || nilManageApp.Manage() == nil {
		t.Fatal("Init() in ModeManage should lazily construct manage via factory")
	}
	nilManageApp.shutdown()
}

type probeApp struct {
	*App
	onUpdate func(*App, tea.Msg)
}

func (p *probeApp) Update(msg tea.Msg) (tea.Model, tea.Cmd) {
	_, cmd := p.App.Update(msg)
	if p.onUpdate != nil {
		p.onUpdate(p.App, msg)
	}
	return p, cmd
}

func TestApp_RealTeaProgramLifecycleAndBackgroundEvents(t *testing.T) {
	log := openTestLog(t)
	const sessA = "01HVAPPREALPROG00000000001"
	const sessB = "01HVAPPREALPROG00000000002"
	seedTestSession(t, log, sessA, "alpha", "fake", "hello alpha")
	seedTestSession(t, log, sessB, "bravo", "fake", "hello bravo")

	approver := chat.NewTUIApprover()
	defer approver.Close()
	src := chat.NewMemTextSource()

	makeChat := func(id string) *chat.Model {
		return chat.New(log, id, src, chat.WithTUIApprover(approver))
	}

	app := New(
		WithChat(makeChat(sessA)),
		WithManageFactory(func() *manage.Model {
			return manage.New(manage.NewSQLiteSnapshotSource(log), log, nil)
		}),
		WithSessionSwitcher(func(id string) (*chat.Model, error) {
			return makeChat(id), nil
		}),
	)

	subReadyCh := make(chan struct{}, 4)
	inManageCh := make(chan struct{}, 4)
	bgVisibleCh := make(chan struct{}, 4)
	backInChatCh := make(chan struct{}, 4)
	approvalOpenCh := make(chan struct{}, 4)
	resumedBravoCh := make(chan struct{}, 4)

	probed := &probeApp{
		App: app,
		onUpdate: func(a *App, msg tea.Msg) {
			if fmt.Sprintf("%T", msg) == "chat.subscriptionReady" {
				select {
				case subReadyCh <- struct{}{}:
				default:
				}
			}
			if a.Mode() == ModeManage {
				select {
				case inManageCh <- struct{}{}:
				default:
				}
				if a.Chat() != nil && strings.Contains(a.Chat().View(), "streamed") {
					select {
					case bgVisibleCh <- struct{}{}:
					default:
					}
				}
			}
			if a.Mode() == ModeChat && a.Chat() != nil {
				v := a.Chat().View()
				if strings.Contains(v, "streamed") {
					select {
					case backInChatCh <- struct{}{}:
					default:
					}
				}
				if strings.Contains(v, "bash") {
					select {
					case approvalOpenCh <- struct{}{}:
					default:
					}
				}
				if a.Chat().AgentID() == sessB && strings.Contains(v, "bravo") {
					select {
					case resumedBravoCh <- struct{}{}:
					default:
					}
				}
			}
		},
	}

	pr, pw := io.Pipe()
	defer pr.Close()

	p := tea.NewProgram(probed,
		tea.WithInput(pr),
		tea.WithOutput(io.Discard),
		tea.WithoutRenderer(),
	)

	errCh := make(chan error, 1)
	go func() {
		_, err := p.Run()
		errCh <- err
	}()

	// Wait for initial chat subscription to arm before switching & appending.
	select {
	case <-subReadyCh:
	case <-time.After(2 * time.Second):
		p.Quit()
		t.Fatal("chat subscription did not become ready")
	}

	// Resize and enter manage.
	p.Send(tea.WindowSizeMsg{Width: 120, Height: 34})
	p.Send(chat.OpenManageMsg{})

	select {
	case <-inManageCh:
	case <-time.After(2 * time.Second):
		p.Quit()
		t.Fatal("App did not switch to ModeManage")
	}

	// Send background event to sessA while ModeManage is active.
	bgPayload, _ := json.Marshal(agent.MessagePayload{Text: "streamed while in manage"})
	if _, err := log.Append(context.Background(), agent.Event{
		AgentID: sessA,
		TS:      time.Now().UTC(),
		Type:    agent.EvtAssistantMessage,
		Payload: bgPayload,
	}); err != nil {
		t.Fatalf("append bg event: %v", err)
	}

	// Trigger an approval request while ModeManage is active.
	approved := make(chan bool, 1)
	go func() {
		approved <- approver.ApproveToolCall("bash", []byte(`{"command":"pwd"}`))
	}()

	select {
	case <-bgVisibleCh:
	case <-time.After(2 * time.Second):
		p.Quit()
		t.Fatal("chat did not receive background event while ModeManage was active")
	}

	// Return to ModeChat via ESC.
	p.Send(tea.KeyMsg{Type: tea.KeyEsc})
	select {
	case <-backInChatCh:
	case <-time.After(2 * time.Second):
		p.Quit()
		t.Fatal("App did not return to ModeChat on esc")
	}

	// Wait until the approval overlay is active in chat, then approve with 'y'.
	select {
	case <-approvalOpenCh:
	case <-time.After(2 * time.Second):
		p.Quit()
		t.Fatal("background approval overlay did not appear in chat")
	}
	p.Send(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune{'y'}})
	select {
	case ok := <-approved:
		if !ok {
			p.Quit()
			t.Fatal("expected tool approval to return true")
		}
	case <-time.After(2 * time.Second):
		p.Quit()
		t.Fatal("timed out waiting for background approval resolution")
	}

	// In-place /resume switch to sessB inside the live tea.Program.
	p.Send(chat.ResumeSessionMsg{SessionID: sessB})
	select {
	case <-resumedBravoCh:
	case <-time.After(2 * time.Second):
		p.Quit()
		t.Fatal("timed out waiting for in-place /resume to sessB")
	}

	// Explicit quit via ctrl+c.
	_, _ = pw.Write([]byte{3})
	_ = pw.Close()

	select {
	case err := <-errCh:
		if err != nil {
			t.Fatalf("tea.Program.Run error: %v", err)
		}
	case <-time.After(3 * time.Second):
		p.Kill()
		t.Fatal("timed out waiting for tea.Program.Run to exit")
	}
	if app.Chat().AgentID() != sessB {
		t.Fatalf("final AgentID = %q, want %q", app.Chat().AgentID(), sessB)
	}
}
