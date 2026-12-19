package chat

import (
	"context"
	"testing"
	"time"

	tea "github.com/charmbracelet/bubbletea"

	"github.com/georgebuilds/carlos/internal/agent"
	"github.com/georgebuilds/carlos/internal/tui/slash"
	"github.com/georgebuilds/carlos/internal/usershell"
)

func TestHosted_AgentsEmitsOpenManageMsgWithoutQuitting(t *testing.T) {
	log := openTempLog(t)
	const agentID = "01HVHOSTEDCHAT000000000001"
	seedAgent(t, log, agentID, "hosted agents", "fake")
	m := New(log, agentID, NewMemTextSource(), WithHosted())
	m = drive(t, m, 100, 30)

	c, err := slash.Parse("/agents")
	if err != nil {
		t.Fatalf("parse /agents: %v", err)
	}
	cmd := m.dispatchSlash(c)
	if cmd == nil {
		t.Fatal("expected non-nil cmd from hosted /agents")
	}
	if m.Quitting() {
		t.Fatal("hosted /agents must not set quitting")
	}
	if m.OpenManageRequested() {
		t.Fatal("hosted /agents must not set OpenManageRequested")
	}
	if _, ok := cmd().(OpenManageMsg); !ok {
		t.Fatalf("expected OpenManageMsg, got %T", cmd())
	}
}

func TestHosted_ResumeEmitsResumeSessionMsgWithoutQuitting(t *testing.T) {
	log := openTempLog(t)
	const agentID = "01HVHOSTEDCHAT000000000002"
	seedAgent(t, log, agentID, "hosted resume", "fake")
	m := New(log, agentID, NewMemTextSource(), WithHosted())
	m.resumeOv = resumeOverlay{
		active: true,
		sessions: []resumeSession{
			{ID: "01HVTARGET0000000000000001"},
		},
		cursor: 0,
	}

	_, cmd, handled := m.handleResumeKey(tea.KeyMsg{Type: tea.KeyEnter})
	if !handled {
		t.Fatal("expected enter to be handled")
	}
	if cmd == nil {
		t.Fatal("expected non-nil cmd on hosted /resume enter")
	}
	if m.Quitting() {
		t.Fatal("hosted /resume enter must not set quitting")
	}
	if m.resumeOv.active {
		t.Fatal("hosted /resume enter should close picker overlay")
	}
	msg, ok := cmd().(ResumeSessionMsg)
	if !ok {
		t.Fatalf("expected ResumeSessionMsg, got %T", cmd())
	}
	if msg.SessionID != "01HVTARGET0000000000000001" {
		t.Fatalf("SessionID = %q, want 01HVTARGET0000000000000001", msg.SessionID)
	}
}

func TestHosted_SettersAndCloseStopPumps(t *testing.T) {
	log := openTempLog(t)
	const agentID = "01HVHOSTEDCHAT000000000003"
	seedAgent(t, log, agentID, "hosted close", "fake")

	approver := NewTUIApprover()
	defer approver.Close()
	shellMgr := usershell.New(usershell.Options{Log: log, FrameName: "personal"})
	defer shellMgr.Close()

	m := New(log, agentID, NewMemTextSource(),
		WithTUIApprover(approver),
		WithUserShell(shellMgr),
	)
	m.SetHosted(true)
	if !m.hosted {
		t.Fatal("SetHosted(true) did not set hosted")
	}
	if m.AgentID() != agentID {
		t.Fatalf("AgentID() = %q, want %q", m.AgentID(), agentID)
	}

	m.SetWarnStatus("resume failed: test")
	if m.status != "resume failed: test" || m.statusKind != statusWarn {
		t.Fatalf("unexpected status: %q kind=%v", m.status, m.statusKind)
	}

	ch, unsub := shellMgr.Subscribe()
	defer unsub()
	stopCh := make(chan struct{})
	appDone := make(chan tea.Msg, 1)
	go func() {
		appDone <- approvalPumpCmdStop(approver.Requests(), stopCh, m.token)()
	}()
	shellDone := make(chan tea.Msg, 1)
	go func() {
		shellDone <- pumpUserShellCmdStop(ch, stopCh, m.token)()
	}()
	close(stopCh)

	select {
	case msg := <-appDone:
		if msg != nil {
			t.Fatalf("expected nil approval msg on stop, got %T", msg)
		}
	case <-time.After(time.Second):
		t.Fatal("approvalPumpCmdStop did not exit on stop")
	}
	select {
	case msg := <-shellDone:
		if _, ok := msg.(userShellSubscriptionClosedMsg); !ok {
			t.Fatalf("expected userShellSubscriptionClosedMsg on stop, got %T", msg)
		}
	case <-time.After(time.Second):
		t.Fatal("pumpUserShellCmdStop did not exit on stop")
	}

	// Idempotent Close() must not panic and must mark closed.
	m.Close()
	m.Close()
	if !m.closed {
		t.Fatal("expected m.closed to be true after Close()")
	}
}

func TestHosted_StaleTokenMessagesAreDroppedAndSubscriptionsCancelled(t *testing.T) {
	log := openTempLog(t)
	const agentID = "01HVHOSTEDCHAT000000000004"
	seedAgent(t, log, agentID, "stale token", "fake")
	m := New(log, agentID, NewMemTextSource())
	stale := m.token + 99

	// backfillMsg with stale token is ignored.
	_, cmd := m.Update(backfillMsg{
		events: []agent.Event{{AgentID: agentID, Type: agent.EvtUserMessage}},
		token:  stale,
	})
	if cmd != nil || len(m.transcript) != 0 {
		t.Fatalf("stale backfillMsg should be dropped, transcript=%d cmd=%v", len(m.transcript), cmd)
	}

	// subscriptionReady with stale token cancels the subscription.
	cancelled := false
	_, cmd = m.Update(subscriptionReady{
		ch:     make(chan agent.Event),
		cancel: func() { cancelled = true },
		token:  stale,
	})
	if !cancelled || cmd != nil {
		t.Fatalf("stale subscriptionReady should cancel and return nil cmd (cancelled=%v cmd=%v)", cancelled, cmd)
	}

	// eventMsg, textTickMsg, childrenTickMsg, userShell msgs with stale token are dropped.
	for _, msg := range []tea.Msg{
		eventMsg{ev: agent.Event{AgentID: agentID, Type: agent.EvtUserMessage}, token: stale},
		textTickMsg{token: stale},
		childrenTickMsg{token: stale},
		userShellUpdateMsg{u: usershell.Update{JobID: "j1", Output: []byte("hi")}, token: stale},
		userShellSubscriptionClosedMsg{token: stale},
	} {
		_, c := m.Update(msg)
		if c != nil {
			t.Fatalf("stale %T returned non-nil cmd", msg)
		}
	}

	// Stale token errMsg and statusMsg must be dropped without mutating transcript or status.
	beforeTranscript := len(m.transcript)
	m.status = "keep-status"
	_, c := m.Update(errMsg{err: context.DeadlineExceeded, token: stale})
	if c != nil || len(m.transcript) != beforeTranscript {
		t.Fatal("stale errMsg should be dropped without mutating transcript")
	}
	_, c = m.Update(statusMsg{text: "stale-status", kind: statusWarn, token: stale})
	if c != nil || m.status != "keep-status" {
		t.Fatal("stale statusMsg should be dropped without overwriting status")
	}

	// Stale-token approvalRequestMsg must deny the request and NOT re-arm a duplicate pump.
	approver := NewTUIApprover()
	defer approver.Close()
	m.approver = approver
	doneStale := make(chan bool, 1)
	go func() {
		doneStale <- approver.ApproveToolCall("write", []byte(`{"path":"x"}`))
	}()
	reqStale := <-approver.Requests()
	_, c = m.Update(approvalRequestMsg{req: reqStale, token: stale})
	if c != nil {
		t.Fatal("stale approvalRequestMsg must not re-arm pump")
	}
	if m.approvalOv.pending != nil {
		t.Fatal("stale approvalRequestMsg must not open approval overlay")
	}
	select {
	case allowed := <-doneStale:
		if allowed {
			t.Fatal("stale approvalRequestMsg should reply ApprovalDeny")
		}
	case <-time.After(time.Second):
		t.Fatal("stale approvalRequestMsg deadlocked caller")
	}

	// openApproval replacing a pending request denies the displaced request first.
	doneFirst := make(chan bool, 1)
	go func() {
		doneFirst <- approver.ApproveToolCall("bash", []byte(`{"command":"echo 1"}`))
	}()
	reqFirst := <-approver.Requests()
	m.openApproval(reqFirst)
	doneSecond := make(chan bool, 1)
	go func() {
		doneSecond <- approver.ApproveToolCall("bash", []byte(`{"command":"echo 2"}`))
	}()
	reqSecond := <-approver.Requests()
	m.openApproval(reqSecond)
	select {
	case allowed := <-doneFirst:
		if allowed {
			t.Fatal("displaced approval request should be denied")
		}
	case <-time.After(time.Second):
		t.Fatal("openApproval deadlocked displaced approval request")
	}

	// Close() denies any active pending approval request and unblocks ApproveToolCall.
	m.Close()
	select {
	case allowed := <-doneSecond:
		if allowed {
			t.Fatal("Close() should deny pending approval request")
		}
	case <-time.After(time.Second):
		t.Fatal("Close() deadlocked pending approval request")
	}

	// Arriving approvalRequestMsg after Close() denies the request and returns nil cmd.
	doneAfterClose := make(chan bool, 1)
	go func() {
		doneAfterClose <- approver.ApproveToolCall("bash", []byte(`{"command":"echo 3"}`))
	}()
	reqAfterClose := <-approver.Requests()
	_, c = m.Update(approvalRequestMsg{req: reqAfterClose, token: m.token})
	if c != nil {
		t.Fatal("closed model should drop approvalRequestMsg without re-arming")
	}
	select {
	case allowed := <-doneAfterClose:
		if allowed {
			t.Fatal("closed model should reply ApprovalDeny to arriving approvalRequestMsg")
		}
	case <-time.After(time.Second):
		t.Fatal("closed model deadlocked arriving approvalRequestMsg")
	}
}

func TestHosted_InitBareAndActivePumpsCloseCleanly(t *testing.T) {
	log := openTempLog(t)
	const agentID = "01HVHOSTEDCHAT000000000005"
	seedAgent(t, log, agentID, "pumps", "fake")

	// Bare literal Model without New() still initializes pumpStopCh in Init().
	bare := &Model{
		log:     log,
		agentID: agentID,
		source:  NewMemTextSource(),
	}
	if cmd := bare.Init(); cmd == nil {
		t.Fatal("bare Init() returned nil")
	}
	if bare.pumpStopCh == nil {
		t.Fatal("bare Init() did not allocate pumpStopCh")
	}
	bare.Close()

	// Full Model with childrenView + usershell + active subscription exercises
	// repumpCmd, pumpUserShellCmdStop, scheduleChildrenTickToken, and Close().
	shellMgr := usershell.New(usershell.Options{Log: log, FrameName: "personal"})
	defer shellMgr.Close()
	children := ChildrenViewFunc(func() []ChildSnapshot {
		return []ChildSnapshot{{AgentID: "child-1", State: agent.StateRunning}}
	})
	m := New(log, agentID, NewMemTextSource(),
		WithUserShell(shellMgr),
		WithChildrenView(children),
	)
	_ = m.Init()

	subCancelled := false
	ch := make(chan agent.Event, 1)
	_, cmd := m.Update(subscriptionReady{ch: ch, cancel: func() { subCancelled = true }, token: m.token})
	if cmd == nil {
		t.Fatal("subscriptionReady should arm pump")
	}
	_, cmd = m.Update(eventMsg{ev: agent.Event{AgentID: agentID, Type: agent.EvtUserMessage}, token: m.token})
	if cmd == nil {
		t.Fatal("eventMsg with active subCh should repump")
	}
	_, cmd = m.Update(userShellUpdateMsg{u: usershell.Update{JobID: "j1"}, token: m.token})
	if cmd == nil {
		t.Fatal("userShellUpdateMsg with active subCh should repump")
	}
	_, cmd = m.Update(childrenTickMsg{token: m.token})
	if cmd == nil {
		t.Fatal("childrenTickMsg with active children should reschedule")
	}
	m.Close()
	if !subCancelled {
		t.Fatal("Close() did not invoke subCancel")
	}
}
