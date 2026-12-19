package manage

import (
	"context"
	"strings"
	"testing"

	tea "github.com/charmbracelet/bubbletea"

	"github.com/georgebuilds/carlos/internal/agent"
)

func TestHosted_EscAndQEmitCloseManageMsg(t *testing.T) {
	log := openTempLog(t)
	seedAgent(t, log, "01HVHOSTEDMANAGE0000000001", "", "root task", "fake", agent.StateRunning)
	m := New(NewSQLiteSnapshotSource(log), log, nil).WithHosted()
	m = driveModel(t, m, 120, 30)

	// Footer advertises hosted back + open hints.
	view := m.View()
	if !strings.Contains(view, "back") || !strings.Contains(view, "open") {
		t.Errorf("hosted footer missing back/open hints:\n%s", view)
	}

	// Active filter consumes the first ESC; second ESC emits CloseManageMsg.
	m.filter.Query = "root"
	m.rebuildRoster()
	updated, cmd := m.Update(tea.KeyMsg{Type: tea.KeyEsc})
	m = updated.(*Model)
	if m.filter.Active() {
		t.Fatal("first esc should clear active filter")
	}
	if cmd != nil {
		t.Fatal("clearing filter should not emit CloseManageMsg")
	}

	updated, cmd = m.Update(tea.KeyMsg{Type: tea.KeyEsc})
	m = updated.(*Model)
	if cmd == nil {
		t.Fatal("esc without filter in hosted mode should emit CloseManageMsg")
	}
	if m.Quitting() {
		t.Fatal("hosted esc must not set quitting")
	}
	msg, ok := cmd().(CloseManageMsg)
	if !ok || msg.SessionID != "" {
		t.Fatalf("got %T (%+v), want empty CloseManageMsg", cmd(), msg)
	}

	// q in roster emits CloseManageMsg.
	_, cmd = m.Update(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune{'q'}})
	if cmd == nil {
		t.Fatal("hosted q should emit CloseManageMsg")
	}
	if _, ok := cmd().(CloseManageMsg); !ok {
		t.Fatalf("expected CloseManageMsg on q, got %T", cmd())
	}

	// q in approvals view also emits CloseManageMsg without quitting.
	m2 := New(NewSQLiteSnapshotSource(log), log, nil).WithHosted().WithApprovals(
		func(context.Context) ([]agent.PendingApproval, error) { return nil, nil },
		nil,
	)
	m2 = driveModel(t, m2, 120, 30)
	updated, _ = m2.Update(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune{'A'}})
	m2 = updated.(*Model)
	if !strings.Contains(m2.View(), "back") {
		t.Errorf("hosted approvals footer missing back hint")
	}
	_, cmd = m2.Update(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune{'q'}})
	if cmd == nil || m2.Quitting() {
		t.Fatalf("hosted approvals q failed: cmd=%v quitting=%v", cmd != nil, m2.Quitting())
	}
	if _, ok := cmd().(CloseManageMsg); !ok {
		t.Fatalf("expected CloseManageMsg from approvals q, got %T", cmd())
	}
}

func TestHosted_OpenKeyEmitsTargetRootSession(t *testing.T) {
	log := openTempLog(t)
	const rootID = "01HVHOSTEDROOT000000000001"
	const childID = "01HVHOSTEDCHLD000000000002"
	seedAgent(t, log, rootID, "", "root", "fake", agent.StateRunning)
	seedAgent(t, log, childID, rootID, "child", "fake", agent.StateAwaitingInput)

	m := New(NewSQLiteSnapshotSource(log), log, nil)
	m.SetHosted(true)
	m = driveModel(t, m, 120, 30)

	// Cursor starts on index 0 (root or child); either way RootID is rootID.
	_, cmd := m.Update(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune{'o'}})
	if cmd == nil {
		t.Fatal("expected cmd on 'o' in hosted mode")
	}
	msg, ok := cmd().(CloseManageMsg)
	if !ok {
		t.Fatalf("expected CloseManageMsg, got %T", cmd())
	}
	if msg.SessionID != rootID {
		t.Fatalf("SessionID = %q, want %q", msg.SessionID, rootID)
	}
	// Standalone (non-hosted) 'o' is a no-op; hosted row with empty RootID falls back to ID.
	standalone := New(NewSQLiteSnapshotSource(log), log, nil)
	standalone = driveModel(t, standalone, 120, 30)
	if _, cmd := standalone.Update(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune{'o'}}); cmd != nil {
		t.Fatal("non-hosted 'o' must return nil cmd")
	}

	mEmptyRoot := New(staticSnapshotRows([]agent.AgentRow{{ID: "only-id", State: agent.StateRunning}}), log, nil).WithHosted()
	mEmptyRoot = driveModel(t, mEmptyRoot, 60, 20)
	_ = mEmptyRoot.View() // narrow footer gap clamp in roster view
	_, cmd = mEmptyRoot.Update(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune{'o'}})
	if cmd == nil {
		t.Fatal("expected cmd on 'o' with empty RootID")
	}
	if got := cmd().(CloseManageMsg).SessionID; got != "only-id" {
		t.Fatalf("empty RootID fallback SessionID = %q, want only-id", got)
	}

	// Narrow approvals footer clamp.
	mNarrowApp := New(NewSQLiteSnapshotSource(log), log, nil).WithHosted().WithApprovals(
		func(context.Context) ([]agent.PendingApproval, error) { return nil, nil },
		nil,
	)
	mNarrowApp = driveModel(t, mNarrowApp, 60, 20)
	_, _ = mNarrowApp.Update(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune{'A'}})
	_ = mNarrowApp.View()
}

type staticSnapshotRows []agent.AgentRow

func (s staticSnapshotRows) Snapshot(context.Context) ([]agent.AgentRow, error) {
	return s, nil
}

func TestHosted_PauseStopsTicksAndCancelsLateFocusSub(t *testing.T) {
	log := openTempLog(t)
	const agentID = "01HVHOSTEDPAUSE00000000001"
	seedAgent(t, log, agentID, "", "paused", "fake", agent.StateRunning)
	m := New(NewSQLiteSnapshotSource(log), log, nil).WithHosted()
	m = driveModel(t, m, 120, 30)

	// Focus the agent before Pause().
	_, focusCmd := m.Update(tea.KeyMsg{Type: tea.KeyEnter})
	if focusCmd == nil || m.focus.AgentID() != agentID {
		t.Fatalf("expected focus on %q, got %q", agentID, m.focus.AgentID())
	}

	oldGen := m.tickGen
	m.Pause()
	if !m.paused {
		t.Fatal("Pause() did not set paused=true")
	}
	if m.focus.AgentID() != "" {
		t.Fatalf("Pause() should clear focus AgentID so re-focusing resubscribes, got %q", m.focus.AgentID())
	}

	if _, cmd := m.Update(refreshTickMsg{gen: oldGen}); cmd != nil {
		t.Fatal("paused model should drop refreshTickMsg")
	}
	if _, cmd := m.Update(sparklineTickMsg{gen: oldGen}); cmd != nil {
		t.Fatal("paused model should drop sparklineTickMsg")
	}
	if _, cmd := m.Update(focusEventMsg{}); cmd != nil {
		t.Fatal("paused model should drop focusEventMsg")
	}
	cancelled := false
	_, cmd := m.Update(focusSubscribedMsg{
		agentID: m.focus.AgentID(),
		ch:      make(chan agent.Event),
		cancel:  func() { cancelled = true },
	})
	if !cancelled || cmd != nil {
		t.Fatalf("paused model must cancel late focusSubscribedMsg (cancelled=%v cmd=%v)", cancelled, cmd)
	}

	// Re-entering (Init) and pressing Enter on the same agent cleanly re-subscribes.
	if initCmd := m.Init(); initCmd == nil {
		t.Fatal("re-Init() should return commands")
	}
	_, refocusCmd := m.Update(tea.KeyMsg{Type: tea.KeyEnter})
	if refocusCmd == nil || m.focus.AgentID() != agentID {
		t.Fatalf("re-focusing %q after Pause() did not re-subscribe (cmd=%v focus=%q)", agentID, refocusCmd != nil, m.focus.AgentID())
	}
	m.Pause()
}
