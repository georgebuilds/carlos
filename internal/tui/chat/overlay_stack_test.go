package chat

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	tea "github.com/charmbracelet/bubbletea"

	"github.com/georgebuilds/carlos/internal/agent"
	"github.com/georgebuilds/carlos/internal/config"
	"github.com/georgebuilds/carlos/internal/frame"
	"github.com/georgebuilds/carlos/internal/research"
	"github.com/georgebuilds/carlos/internal/usershell"
	"github.com/georgebuilds/carlos/internal/workspace"
)

type overlayHarness struct {
	id         OverlayID
	marker     string
	open       func(t *testing.T, m *Model)
	probeKey   tea.KeyMsg
	verifyOpen func(t *testing.T, m *Model)
}

func newFullOverlayTestModel(t *testing.T) (*Model, *TUIApprover, *fakeMCPMgr) {
	t.Helper()
	log := openTempLog(t)
	const agentID = "01HV0000000000000000OVSTK1"
	seedAgent(t, log, agentID, "overlay stack", "claude-4.7-sonnet")

	cfg := cfgWithFrames()
	cfgPath := filepath.Join(t.TempDir(), "config.yaml")
	if err := config.Save(cfgPath, cfg); err != nil {
		t.Fatalf("save config: %v", err)
	}
	store := config.NewStore(cfgPath, cfg)

	cwd := t.TempDir()
	if err := os.Mkdir(filepath.Join(cwd, ".git"), 0o755); err != nil {
		t.Fatalf("mkdir .git: %v", err)
	}
	trustStore := workspace.NewStore(filepath.Join(t.TempDir(), "trusted.json"))
	policy := workspace.NewPolicy(trustStore, cwd)

	shellMgr := minimalManager(t)
	t.Cleanup(func() { shellMgr.Close() })
	job, err := shellMgr.Submit(context.Background(), "sleep 5", usershell.Foreground)
	if err != nil {
		t.Fatalf("submit job: %v", err)
	}
	waitForRunning(t, shellMgr, job.ID)
	if err := shellMgr.Background(job.ID); err != nil {
		t.Fatalf("background job: %v", err)
	}

	mcpMgr := newFakeMCPMgr([]MCPManagedServer{srvWithTools("docs", "search", "fetch")})
	approver := NewTUIApprover()
	t.Cleanup(func() { approver.Close() })

	prov := &pfScriptedProvider{responses: []string{"Which scope?", "Final brief."}}

	m := New(log, agentID, NewMemTextSource(),
		WithTUIApprover(approver),
		WithConfigStore(store),
		WithWorkspacePolicy(policy),
		WithUserShell(shellMgr),
		WithMCPManager(mcpMgr),
		WithResearchEngine(&fakeResearchEngine{}),
		WithPreflight(research.Preflight{Provider: prov, Model: "m"}),
		WithFrame(FrameUI{
			Active:       "work",
			Available:    []string{"personal", "work", "research"},
			Mode:         frame.ModeSolo,
			SwitchActive: func(string) error { return nil },
			SwitchMode:   func(string) error { return nil },
			AddFrame:     func(frame.Frame) error { return nil },
		}),
	)
	m = drive(t, m, 120, 36)
	m.firstTrustOv.dismiss(m)
	return m, approver, mcpMgr
}

func overlayCatalog() []overlayHarness {
	return []overlayHarness{
		{
			id:       OverlayHelp,
			marker:   "slash commands",
			open:     func(_ *testing.T, m *Model) { m.openHelp() },
			probeKey: tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune{'j'}},
			verifyOpen: func(t *testing.T, m *Model) {
				t.Helper()
				if !m.helpOv.active {
					t.Error("help overlay should remain open while approval intercepts keys")
				}
			},
		},
		{
			id:     OverlayConfig,
			marker: "edit ~/.carlos/config.yaml",
			open: func(t *testing.T, m *Model) {
				t.Helper()
				if cmd := m.openConfig(); cmd != nil {
					t.Fatalf("openConfig returned unexpected cmd: %v", cmd())
				}
			},
			probeKey: tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune{'j'}},
			verifyOpen: func(t *testing.T, m *Model) {
				t.Helper()
				if !m.configOv.active {
					t.Error("config overlay should remain open")
				}
			},
		},
		{
			id:       OverlayNewFrame,
			marker:   "compose + create",
			open:     func(_ *testing.T, m *Model) { m.openNewFrameWizard("myframe") },
			probeKey: tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune{'z'}},
			verifyOpen: func(t *testing.T, m *Model) {
				t.Helper()
				if !m.newFrameOv.active || m.newFrameOv.draft.Name != "myframe" {
					t.Errorf("newFrame state altered underneath approval: active=%v name=%q",
						m.newFrameOv.active, m.newFrameOv.draft.Name)
				}
			},
		},
		{
			id:       OverlayFrameSwitcher,
			marker:   "frames",
			open:     func(_ *testing.T, m *Model) { m.openFrameSwitcher() },
			probeKey: tea.KeyMsg{Type: tea.KeyRight},
			verifyOpen: func(t *testing.T, m *Model) {
				t.Helper()
				if !m.frameSwitcherOv.active || m.frameSwitcherOv.cursor != 1 {
					t.Errorf("frameSwitcher cursor altered underneath approval: active=%v cursor=%d",
						m.frameSwitcherOv.active, m.frameSwitcherOv.cursor)
				}
			},
		},
		{
			id:       OverlayModeSwitcher,
			marker:   "ORCHESTRATOR",
			open:     func(_ *testing.T, m *Model) { m.openModeSwitcher() },
			probeKey: tea.KeyMsg{Type: tea.KeyRight},
			verifyOpen: func(t *testing.T, m *Model) {
				t.Helper()
				if !m.modeSwitcherOv.active || m.modeSwitcherOv.cursor != 1 {
					t.Errorf("modeSwitcher cursor altered underneath approval: active=%v cursor=%d",
						m.modeSwitcherOv.active, m.modeSwitcherOv.cursor)
				}
			},
		},
		{
			id:     OverlayResume,
			marker: "resume a session",
			open: func(_ *testing.T, m *Model) {
				m.resumeOv.active = true
				m.resumeOv.sessions = []resumeSession{
					{ID: "01HV0000000000000000RES100", Preview: "session one"},
					{ID: "01HV0000000000000000RES101", Preview: "session two"},
				}
				m.resumeOv.cursor = 0
				m.overlays.Push(&m.resumeOv)
			},
			probeKey: tea.KeyMsg{Type: tea.KeyDown},
			verifyOpen: func(t *testing.T, m *Model) {
				t.Helper()
				if !m.resumeOv.active || m.resumeOv.cursor != 0 {
					t.Errorf("resume state altered underneath approval: active=%v cursor=%d",
						m.resumeOv.active, m.resumeOv.cursor)
				}
			},
		},
		{
			id:       OverlayPalette,
			marker:   "type to filter",
			open:     func(_ *testing.T, m *Model) { m.openCommandPalette() },
			probeKey: tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune{'q'}},
			verifyOpen: func(t *testing.T, m *Model) {
				t.Helper()
				if !m.paletteOv.active || m.paletteOv.query != "" {
					t.Errorf("palette state altered underneath approval: active=%v query=%q",
						m.paletteOv.active, m.paletteOv.query)
				}
			},
		},
		{
			id:     OverlayPreflight,
			marker: "research pre-flight",
			open: func(_ *testing.T, m *Model) {
				m.preflightOv.awaiting = false
				m.preflightOv.mode = preflightClarify
				m.preflightOv.question = "why?"
				m.preflightOv.questions = []string{"Which scope?"}
				m.preflightOv.index = 0
				m.overlays.Push(&m.preflightOv)
			},
			probeKey: tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune{'x'}},
			verifyOpen: func(t *testing.T, m *Model) {
				t.Helper()
				if !m.preflightActive() || m.ta.Value() != "" {
					t.Errorf("preflight altered underneath approval: active=%v ta=%q",
						m.preflightActive(), m.ta.Value())
				}
			},
		},
		{
			id:       OverlayJobs,
			marker:   "Shell jobs",
			open:     func(_ *testing.T, m *Model) { m.openJobsOverlay() },
			probeKey: tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune{'/'}},
			verifyOpen: func(t *testing.T, m *Model) {
				t.Helper()
				if !m.jobsOv.active || m.jobsOv.filterMode {
					t.Errorf("jobs state altered underneath approval: active=%v filterMode=%v",
						m.jobsOv.active, m.jobsOv.filterMode)
				}
			},
		},
		{
			id:       OverlayPerms,
			marker:   "Permissions",
			open:     func(_ *testing.T, m *Model) { m.openPermsOverlay() },
			probeKey: tea.KeyMsg{Type: tea.KeyTab},
			verifyOpen: func(t *testing.T, m *Model) {
				t.Helper()
				if !m.permsOv.active || m.permsOv.tab != permsTabBuiltin {
					t.Errorf("perms state altered underneath approval: active=%v tab=%v",
						m.permsOv.active, m.permsOv.tab)
				}
			},
		},
		{
			id:     OverlayMCP,
			marker: "mcp servers",
			open: func(t *testing.T, m *Model) {
				t.Helper()
				if cmd := m.openMCPOverlay(); cmd != nil {
					t.Fatalf("openMCPOverlay returned unexpected cmd: %v", cmd())
				}
			},
			probeKey: tea.KeyMsg{Type: tea.KeyEnter},
			verifyOpen: func(t *testing.T, m *Model) {
				t.Helper()
				if !m.mcpOv.active || m.mcpOv.level != 0 {
					t.Errorf("mcp state altered underneath approval: active=%v level=%d",
						m.mcpOv.active, m.mcpOv.level)
				}
			},
		},
		{
			id:       OverlayFirstTrust,
			marker:   "trust this workspace?",
			open:     func(_ *testing.T, m *Model) { m.openFirstTrustPrompt() },
			probeKey: tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune{'z'}},
			verifyOpen: func(t *testing.T, m *Model) {
				t.Helper()
				if !m.firstTrustOv.active || m.workspace.IsTrusted() {
					t.Errorf("firstTrust altered underneath approval: active=%v trusted=%v",
						m.firstTrustOv.active, m.workspace.IsTrusted())
				}
			},
		},
	}
}

// TestOverlayStack_PrecedenceParityAcrossAllOverlays verifies for every
// overlay in the catalog that an arriving pendingApproval renders on top AND
// captures keystrokes (including 'y', 'n', 'esc', and stray keys), while
// preserving the underlying overlay until the approval resolves.
func TestOverlayStack_PrecedenceParityAcrossAllOverlays(t *testing.T) {
	catalog := overlayCatalog()
	if len(catalog) != 12 {
		t.Fatalf("expected all 12 non-approval overlays in catalog, got %d", len(catalog))
	}

	for _, tc := range catalog {
		t.Run(string(tc.id), func(t *testing.T) {
			m, _, _ := newFullOverlayTestModel(t)
			tc.open(t, m)

			if top := m.overlays.Top(m); top == nil || top.ID() != tc.id {
				t.Fatalf("expected %s on top after open, got %v", tc.id, top)
			}
			if view := m.View(); !strings.Contains(view, tc.marker) {
				t.Fatalf("expected %s view to contain %q, got:\n%s", tc.id, tc.marker, view)
			}

			// Inject a tool approval request while the overlay is open.
			reply := make(chan ApprovalDecision, 1)
			req := &ApprovalRequest{
				Tool:  "bash",
				Input: []byte(`{"command":"echo hi"}`),
				reply: reply,
			}
			updated, _ := m.Update(approvalRequestMsg{req: req})
			m = updated.(*Model)

			if top := m.overlays.Top(m); top == nil || top.ID() != OverlayApproval {
				t.Fatalf("expected approval on top of %s, got %v", tc.id, top)
			}
			viewWithApproval := m.View()
			if !strings.Contains(viewWithApproval, "wants to run") {
				t.Fatalf("expected approval prompt in View over %s, got:\n%s", tc.id, viewWithApproval)
			}

			// A probe key that would normally mutate or dismiss the underlying
			// overlay must be swallowed by approval without reaching the overlay
			// or the textarea.
			updated, _ = m.Update(tc.probeKey)
			m = updated.(*Model)
			tc.verifyOpen(t, m)
			if m.ta.Value() != "" {
				t.Fatalf("probe key leaked to textarea while approval over %s: %q", tc.id, m.ta.Value())
			}

			// Pressing 'y' must approve the tool (not dismiss help or trigger
			// firstTrust) and restore the underlying overlay on top.
			updated, _ = m.Update(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune{'y'}})
			m = updated.(*Model)
			select {
			case dec := <-reply:
				if dec != ApprovalAllow {
					t.Fatalf("expected ApprovalAllow, got %v", dec)
				}
			default:
				t.Fatalf("pressing 'y' did not resolve approval while %s was underneath", tc.id)
			}

			tc.verifyOpen(t, m)
			if top := m.overlays.Top(m); top == nil || top.ID() != tc.id {
				t.Fatalf("expected %s back on top after approval resolved, got %v", tc.id, top)
			}
			if restored := m.View(); !strings.Contains(restored, tc.marker) {
				t.Fatalf("expected %s view (%q) restored after approval resolved, got:\n%s",
					tc.id, tc.marker, restored)
			}
		})
	}
}

func TestOverlayStack_ApprovalOpenedFirstStillWinsOverNewModal(t *testing.T) {
	m, _, _ := newFullOverlayTestModel(t)
	reply := make(chan ApprovalDecision, 1)
	req := &ApprovalRequest{Tool: "bash", Input: []byte(`{}`), reply: reply}

	updated, _ := m.Update(approvalRequestMsg{req: req})
	m = updated.(*Model)

	// Open frameSwitcher while approval is already active.
	m.openFrameSwitcher()

	if top := m.overlays.Top(m); top == nil || top.ID() != OverlayApproval {
		t.Fatalf("approval must stay on top when modal pushed after it; got %v", top)
	}
	if !strings.Contains(m.View(), "wants to run") {
		t.Fatal("approval must continue rendering on top")
	}

	// 'n' denies approval and reveals frameSwitcher underneath.
	updated, _ = m.Update(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune{'n'}})
	m = updated.(*Model)
	if <-reply != ApprovalDeny {
		t.Fatal("expected ApprovalDeny")
	}
	if top := m.overlays.Top(m); top == nil || top.ID() != OverlayFrameSwitcher {
		t.Fatalf("expected frameSwitcher on top after approval resolved; got %v", top)
	}
	if !strings.Contains(m.View(), "frames") {
		t.Fatal("expected frameSwitcher to render after approval resolved")
	}
}

func TestOverlayStack_OrderingAndLifecycle(t *testing.T) {
	m, _, _ := newFullOverlayTestModel(t)

	// Empty stack operations are safe no-ops.
	m.overlays.Push(nil)
	m.overlays.Remove(OverlayHelp)
	if m.overlays.Top(m) != nil || m.overlays.Len(m) != 0 {
		t.Fatal("empty stack should have nil Top and 0 Len")
	}

	// Low-priority firstTrust yields to modal help even when pushed in reverse.
	m.openHelp()
	m.openFirstTrustPrompt()
	if top := m.overlays.Top(m); top == nil || top.ID() != OverlayHelp {
		t.Fatalf("modal help should outrank low-priority firstTrust; got %v", top)
	}
	if m.overlays.Len(m) != 2 {
		t.Fatalf("expected 2 active overlays, got %d", m.overlays.Len(m))
	}
	if !m.overlays.Has(m, OverlayHelp) || !m.overlays.Has(m, OverlayFirstTrust) || m.overlays.Has(m, OverlayConfig) {
		t.Fatal("unexpected Has() result for active/inactive overlays")
	}

	// Duplicate push moves/keeps idempotently without growing the stack.
	m.openHelp()
	if m.overlays.Len(m) != 2 {
		t.Fatalf("duplicate open should not duplicate overlay; Len=%d", m.overlays.Len(m))
	}

	// Unrelated key passes through firstTrust when it becomes top.
	updated, _ := m.Update(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune{'x'}}) // dismisses help
	m = updated.(*Model)
	if top := m.overlays.Top(m); top == nil || top.ID() != OverlayFirstTrust {
		t.Fatalf("expected firstTrust on top after help closed; got %v", top)
	}
	updated, _ = m.Update(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune{'a'}})
	m = updated.(*Model)
	if m.ta.Value() != "a" {
		t.Errorf("unrelated key should pass through firstTrust to textarea; got %q", m.ta.Value())
	}

	// Push frameSwitcher then newFrame wizard on top; closing wizard reveals switcher.
	m.openFrameSwitcher()
	m.openNewFrameWizard("")
	if top := m.overlays.Top(m); top == nil || top.ID() != OverlayNewFrame {
		t.Fatalf("expected newFrame on top; got %v", top)
	}
	updated, _ = m.Update(tea.KeyMsg{Type: tea.KeyEsc})
	m = updated.(*Model)
	if top := m.overlays.Top(m); top == nil || top.ID() != OverlayFrameSwitcher {
		t.Fatalf("expected frameSwitcher back on top after newFrame Esc; got %v", top)
	}
	updated, _ = m.Update(tea.KeyMsg{Type: tea.KeyEsc})
	m = updated.(*Model)
	if top := m.overlays.Top(m); top == nil || top.ID() != OverlayFirstTrust {
		t.Fatalf("expected firstTrust back on top after switcher Esc; got %v", top)
	}

	// Inactive entry left on stack is skipped by Top and Has.
	m.firstTrustOv.active = false
	if m.overlays.Top(m) != nil || m.overlays.Has(m, OverlayFirstTrust) {
		t.Fatal("inactive overlay should not be returned by Top or Has")
	}
}

func TestOverlayStack_CloseMethodOnAllOverlays(t *testing.T) {
	m, _, _ := newFullOverlayTestModel(t)
	reply := make(chan ApprovalDecision, 1)
	m.openApproval(&ApprovalRequest{Tool: "bash", reply: reply})
	if m.approvalOv.Priority() != PriorityApproval {
		t.Errorf("approval priority = %d", m.approvalOv.Priority())
	}
	m.approvalOv.Close(m)
	if <-reply != ApprovalDeny {
		t.Error("approval Close should deny pending request")
	}

	for _, tc := range overlayCatalog() {
		tc.open(t, m)
		ov := m.overlays.Top(m)
		if ov == nil {
			t.Fatalf("%s did not open", tc.id)
		}
		_ = ov.Priority()
		_ = ov.Close(m)
		if m.overlays.Has(m, tc.id) {
			t.Errorf("%s Close did not remove overlay from stack", tc.id)
		}
	}
}

func TestOverlayStack_ViewEdgeCasesAndSmallHeights(t *testing.T) {
	m, _, _ := newFullOverlayTestModel(t)

	// Guarded nil views return "".
	if got := m.approvalOv.View(m, 80, 20); got != "" {
		t.Errorf("nil pending approval View = %q", got)
	}
	m.usershell = nil
	if got := m.jobsOv.View(m, 80, 20); got != "" {
		t.Errorf("nil usershell jobs View = %q", got)
	}
	m.workspace = nil
	if got := m.firstTrustOv.View(m, 80, 20); got != "" {
		t.Errorf("nil workspace firstTrust View = %q", got)
	}

	// Minimum height clamping on full-takeover overlays.
	m2, _, _ := newFullOverlayTestModel(t)
	if cmd := m2.openConfig(); cmd != nil {
		t.Fatalf("openConfig failed: %v", cmd())
	}
	if m2.configOv.View(m2, 80, 2) == "" {
		t.Error("config View with tiny height should clamp and render")
	}
	m2.openNewFrameWizard("")
	if m2.newFrameOv.View(m2, 80, 2) == "" {
		t.Error("newFrame View with tiny height should clamp and render")
	}
	m2.openFrameSwitcher()
	if m2.frameSwitcherOv.View(m2, 80, 2) == "" {
		t.Error("frameSwitcher View with tiny height should clamp and render")
	}
	m2.openModeSwitcher()
	if m2.modeSwitcherOv.View(m2, 80, 2) == "" {
		t.Error("modeSwitcher View with tiny height should clamp and render")
	}
	m2.resumeOv.active = true
	m2.resumeOv.sessions = []resumeSession{{ID: "01HV0000000000000000RES102"}}
	if m2.resumeOv.View(m2, 80, 2) == "" {
		t.Error("resume View with tiny height should clamp and render")
	}
	m2.openCommandPalette()
	if m2.paletteOv.View(m2, 80, 2) == "" {
		t.Error("palette View with tiny height should clamp and render")
	}
	m2.preflightOv.awaiting = true
	if m2.preflightOv.View(m2, 80, 2) == "" {
		t.Error("preflight View with tiny height should clamp and render")
	}
	if cmd := m2.openMCPOverlay(); cmd != nil {
		t.Fatalf("openMCPOverlay failed: %v", cmd())
	}
	if m2.mcpOv.View(m2, 80, 2) == "" {
		t.Error("mcp View with tiny height should clamp and render")
	}
}

func TestOverlayStack_NonKeyMessagesAndResizeWhileOpen(t *testing.T) {
	m, _, _ := newFullOverlayTestModel(t)

	// Start preflight async call, then cover it with an approval prompt.
	_ = m.startPreflight("how does overlay stack work?")
	if !m.preflightOv.awaiting {
		t.Fatal("expected preflight awaiting")
	}

	// Text tick advances thinkingTick while preflight is awaiting.
	beforeTick := m.thinkingTick
	updated, _ := m.Update(textTickMsg{})
	m = updated.(*Model)
	if m.thinkingTick != beforeTick+1 {
		t.Errorf("textTick while preflight awaiting should advance thinkingTick (%d -> %d)",
			beforeTick, m.thinkingTick)
	}

	// Approval arrives on top of awaiting preflight.
	reply := make(chan ApprovalDecision, 1)
	updated, _ = m.Update(approvalRequestMsg{req: &ApprovalRequest{Tool: "bash", reply: reply}})
	m = updated.(*Model)

	// WindowSizeMsg updates dimensions while both approval and preflight are open.
	updated, _ = m.Update(tea.WindowSizeMsg{Width: 140, Height: 44})
	m = updated.(*Model)
	if m.width != 140 || m.height != 44 {
		t.Fatalf("WindowSizeMsg dropped while overlay open: %dx%d", m.width, m.height)
	}

	// Async clarifyResultMsg must STILL reach preflight underneath approval.
	updated, _ = m.Update(clarifyResultMsg{
		question:  "how does overlay stack work?",
		questions: []string{"Which package?"},
	})
	m = updated.(*Model)
	if m.preflightOv.awaiting || m.preflightOv.mode != preflightClarify {
		t.Fatalf("clarifyResultMsg starved under approval: awaiting=%v mode=%v",
			m.preflightOv.awaiting, m.preflightOv.mode)
	}

	// Background eventMsg and statusMsg also flow cleanly while approval is open.
	payload, _ := json.Marshal(agent.MessagePayload{Text: "background note"})
	updated, _ = m.Update(eventMsg{ev: agent.Event{
		AgentID: m.agentID,
		TS:      time.Now().UTC(),
		Type:    agent.EvtAssistantMessage,
		Payload: payload,
	}})
	m = updated.(*Model)
	updated, _ = m.Update(statusMsg{text: "bg ok", kind: statusInfo})
	m = updated.(*Model)
	if m.status != "bg ok" {
		t.Errorf("statusMsg starved while overlay open: %q", m.status)
	}

	// Resolving approval reveals preflight already transitioned to clarify!
	updated, _ = m.Update(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune{'y'}})
	m = updated.(*Model)
	if <-reply != ApprovalAllow {
		t.Fatal("expected ApprovalAllow")
	}
	if !strings.Contains(m.View(), "Which package?") {
		t.Fatalf("expected preflight clarify question after approval resolved, got:\n%s", m.View())
	}
}

type stubMsgOverlay struct {
	id       OverlayID
	priority OverlayPriority
	active   bool
	handled  bool
	calls    int
	onMsg    func(m *Model, s *stubMsgOverlay)
}

func (s *stubMsgOverlay) ID() OverlayID             { return s.id }
func (s *stubMsgOverlay) Priority() OverlayPriority { return s.priority }
func (s *stubMsgOverlay) Active(_ *Model) bool      { return s.active }
func (s *stubMsgOverlay) HandleKey(_ *Model, _ tea.KeyMsg) (tea.Cmd, bool) {
	return nil, false
}
func (s *stubMsgOverlay) View(_ *Model, _, _ int) string { return "" }
func (s *stubMsgOverlay) Close(_ *Model) tea.Cmd         { s.active = false; return nil }
func (s *stubMsgOverlay) HandleMsg(m *Model, _ tea.Msg) (tea.Cmd, bool) {
	s.calls++
	if s.onMsg != nil {
		s.onMsg(m, s)
	}
	return nil, s.handled
}

func TestOverlayStack_HandleMsgPriorityOrdering(t *testing.T) {
	m := newTestModel(t)
	low := &stubMsgOverlay{id: "low", priority: PriorityLow, active: true, handled: false}
	high := &stubMsgOverlay{id: "high", priority: PriorityApproval, active: true, handled: true}
	inactive := &stubMsgOverlay{id: "inactive", priority: PriorityApproval, active: false, handled: true}

	m.overlays.Push(high)
	m.overlays.Push(low)
	m.overlays.Push(inactive)

	_, handled := m.overlays.HandleMsg(m, struct{}{})
	if !handled {
		t.Fatal("expected HandleMsg to consume message via high-priority MsgOverlay")
	}
	if high.calls != 1 || low.calls != 0 || inactive.calls != 0 {
		t.Errorf("unexpected HandleMsg call counts: high=%d low=%d inactive=%d",
			high.calls, low.calls, inactive.calls)
	}

	// Non-matching message passes through preflightOverlay.HandleMsg unconsumed.
	if _, consumed := m.preflightOv.HandleMsg(m, struct{}{}); consumed {
		t.Error("preflightOv.HandleMsg should not consume unrelated msg types")
	}
}

func TestOverlayStack_HandleMsgSelfRemovalNoPanic(t *testing.T) {
	m := newTestModel(t)
	low := &stubMsgOverlay{id: "low", priority: PriorityLow, active: true, handled: true}
	deactivated := &stubMsgOverlay{id: "deactivated", priority: PriorityModal, active: true, handled: true}
	high := &stubMsgOverlay{
		id:       "high",
		priority: PriorityApproval,
		active:   true,
		handled:  false,
		onMsg: func(m *Model, s *stubMsgOverlay) {
			s.active = false
			m.overlays.Remove(s.id)
			deactivated.active = false
		},
	}

	m.overlays.Push(low)
	m.overlays.Push(deactivated)
	m.overlays.Push(high)

	_, handled := m.overlays.HandleMsg(m, struct{}{})
	if !handled {
		t.Fatal("expected remaining low-priority MsgOverlay to handle message cleanly")
	}
	if high.calls != 1 {
		t.Errorf("expected high.calls=1, got %d", high.calls)
	}
	if deactivated.calls != 0 {
		t.Errorf("expected deactivated MsgOverlay to be skipped after becoming inactive, got calls=%d", deactivated.calls)
	}
	if low.calls != 1 {
		t.Errorf("expected low.calls=1 after high removed itself without panicking, got %d", low.calls)
	}
	if m.overlays.Has(m, high.ID()) {
		t.Error("high overlay should have been removed from stack")
	}
}

func TestOverlayStack_NilApproverApprovalDismissesCleanly(t *testing.T) {
	dismissers := []struct {
		name string
		act  func(t *testing.T, m *Model) *Model
	}{
		{
			name: "key_y",
			act: func(t *testing.T, m *Model) *Model {
				updated, _ := m.Update(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune{'y'}})
				return updated.(*Model)
			},
		},
		{
			name: "key_n",
			act: func(t *testing.T, m *Model) *Model {
				updated, _ := m.Update(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune{'n'}})
				return updated.(*Model)
			},
		},
		{
			name: "key_esc",
			act: func(t *testing.T, m *Model) *Model {
				updated, _ := m.Update(tea.KeyMsg{Type: tea.KeyEsc})
				return updated.(*Model)
			},
		},
		{
			name: "close_method",
			act: func(t *testing.T, m *Model) *Model {
				_ = m.approvalOv.Close(m)
				return m
			},
		},
	}

	for _, tc := range dismissers {
		t.Run(tc.name, func(t *testing.T) {
			m := newTestModel(t)
			m.width = 100
			m.height = 32
			m.approver = nil
			m.openHelp()

			req := &ApprovalRequest{
				Tool:  "bash",
				Input: []byte(`{"command":"echo hi"}`),
				reply: make(chan ApprovalDecision, 1),
			}
			updated, _ := m.Update(approvalRequestMsg{req: req})
			m = updated.(*Model)

			if top := m.overlays.Top(m); top == nil || top.ID() != OverlayApproval {
				t.Fatalf("expected OverlayApproval on top even with nil approver, got %v", top)
			}

			m = tc.act(t, m)

			if m.approvalOv.pending != nil {
				t.Fatal("expected approvalOv.pending to be cleared when approver is nil")
			}
			if m.overlays.Has(m, OverlayApproval) {
				t.Fatal("expected OverlayApproval to be removed from stack")
			}
			if top := m.overlays.Top(m); top == nil || top.ID() != OverlayHelp {
				t.Fatalf("expected underlying OverlayHelp to be restored on top, got %v", top)
			}
		})
	}
}

func TestOverlayStack_CtrlCQuitsFromModalOverlays(t *testing.T) {
	for _, tc := range overlayCatalog() {
		t.Run(string(tc.id), func(t *testing.T) {
			m, _, _ := newFullOverlayTestModel(t)
			tc.open(t, m)
			updated, cmd := m.Update(tea.KeyMsg{Type: tea.KeyCtrlC})
			mm := updated.(*Model)
			if !mm.quitting || cmd == nil {
				t.Errorf("ctrl+c while %s is open should quit (quitting=%v cmd=%v)",
					tc.id, mm.quitting, cmd != nil)
			}
		})
	}
}
