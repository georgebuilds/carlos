package agent_test

import (
	"context"
	"errors"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/georgebuilds/carlos/internal/agent"
	"github.com/georgebuilds/carlos/internal/frame"
	"github.com/georgebuilds/carlos/internal/providers"
	"github.com/georgebuilds/carlos/internal/tools"
)

type sbWriteTool struct {
	name string
}

func (t sbWriteTool) Name() string        { return t.name }
func (t sbWriteTool) Description() string { return "stub tool" }
func (t sbWriteTool) Schema() []byte      { return []byte(`{"type":"object"}`) }
func (t sbWriteTool) Execute(_ context.Context, _ []byte) ([]byte, error) {
	return []byte(`{"ok":true}`), nil
}

type sbRecordingProvider struct {
	mu     sync.Mutex
	models []string
	tool   string
	turn   int
	delay  time.Duration
}

func (*sbRecordingProvider) Name() string                         { return "sb-rec" }
func (*sbRecordingProvider) Capabilities() providers.Capabilities { return providers.Capabilities{} }
func (p *sbRecordingProvider) Stream(_ context.Context, req providers.Request) (<-chan providers.Event, error) {
	p.mu.Lock()
	p.models = append(p.models, req.Model)
	p.turn++
	turn := p.turn
	toolName := p.tool
	delay := p.delay
	p.mu.Unlock()

	ch := make(chan providers.Event, 4)
	go func() {
		defer close(ch)
		if delay > 0 {
			time.Sleep(delay)
		}
		if turn == 1 && toolName != "" {
			ch <- providers.Event{Kind: providers.EventToolUseStart, ToolUse: &providers.ToolUse{ID: "tu-1", Name: toolName}}
			ch <- providers.Event{Kind: providers.EventToolUseEnd, ToolUse: &providers.ToolUse{ID: "tu-1", Name: toolName, Input: []byte(`{}`)}}
			ch <- providers.Event{Kind: providers.EventStopReason, Stop: "tool_use"}
			return
		}
		ch <- providers.Event{Kind: providers.EventTextDelta, Text: "ok"}
		ch <- providers.Event{Kind: providers.EventStopReason, Stop: "end_turn"}
	}()
	return ch, nil
}

func (p *sbRecordingProvider) seenModels() []string {
	p.mu.Lock()
	defer p.mu.Unlock()
	out := make([]string, len(p.models))
	copy(out, p.models)
	return out
}

type sbApprover struct {
	allow bool
	calls atomic.Int32
}

func (a *sbApprover) ApproveToolCall(_ string, _ []byte) bool {
	a.calls.Add(1)
	return a.allow
}

func seedParentThread(t *testing.T, log *agent.SQLiteEventLog, id string) {
	t.Helper()
	now := time.Now().UTC()
	if err := log.InsertAgent(context.Background(), agent.AgentRow{
		ID: id, RootID: id, State: agent.StateRunning, Attempt: 1,
		Title: "thread " + id, CreatedAt: now, UpdatedAt: now, LastHeartbeatAt: now,
	}); err != nil {
		t.Fatalf("seed parent %s: %v", id, err)
	}
}

func TestSupervisor_SessionBindingsIsolateConcurrentSessions(t *testing.T) {
	log, err := agent.OpenStateDB(filepath.Join(t.TempDir(), "state.db"))
	if err != nil {
		t.Fatalf("open db: %v", err)
	}
	t.Cleanup(func() { agent.CloseStateDB(log) })

	seedParentThread(t, log, "thread-1")
	seedParentThread(t, log, "thread-2")

	defaultProv := &sbRecordingProvider{tool: "write"}
	defaultApprover := &sbApprover{allow: false}
	defaultReg := tools.NewEmptyRegistry()
	defaultReg.Register(sbWriteTool{name: "write"})

	sup := agent.NewSupervisor(log, defaultProv, defaultReg)
	sup.SetDefaultModel("default-model")
	sup.SetSubAgentApprover(defaultApprover)
	t.Cleanup(sup.Shutdown)

	prov1 := &sbRecordingProvider{tool: "write_one"}
	app1 := &sbApprover{allow: true}
	reg1 := tools.NewEmptyRegistry()
	reg1.Register(sbWriteTool{name: "write_one"})

	prov2 := &sbRecordingProvider{tool: "write_two"}
	app2 := &sbApprover{allow: true}
	reg2 := tools.NewEmptyRegistry()
	reg2.Register(sbWriteTool{name: "write_two"})

	sup.SetSessionBinding("thread-1", agent.SessionBinding{
		Approver:     app1,
		Provider:     prov1,
		Model:        "model-1",
		Frame:        "personal",
		Mode:         frame.ModeOrchestrator,
		BaseRegistry: reg1,
	})
	// Installing thread-2 binding AFTER thread-1 must not clobber thread-1.
	sup.SetSessionBinding("thread-2", agent.SessionBinding{
		Approver:     app2,
		Provider:     prov2,
		Model:        "model-2",
		Frame:        "work",
		Mode:         frame.ModeOrchestrator,
		BaseRegistry: reg2,
	})

	if got, ok := sup.SessionBindingFor("thread-1"); !ok || got.Model != "model-1" || got.Frame != "personal" {
		t.Fatalf("SessionBindingFor(thread-1) = (%+v, %v)", got, ok)
	}

	var wg sync.WaitGroup
	wg.Add(2)
	go func() {
		defer wg.Done()
		_, ch, err := sup.Spawn(context.Background(), "thread-1", agent.SpawnContract{
			Objective:     "task 1",
			ToolAllowlist: []string{"write_one"},
			MaxTurns:      4,
		})
		if err != nil {
			t.Errorf("spawn 1: %v", err)
			return
		}
		res := <-ch
		if res.Err != nil {
			t.Errorf("run 1: %v", res.Err)
		}
	}()
	go func() {
		defer wg.Done()
		_, ch, err := sup.Spawn(context.Background(), "thread-2", agent.SpawnContract{
			Objective:     "task 2",
			ToolAllowlist: []string{"write_two"},
			MaxTurns:      4,
		})
		if err != nil {
			t.Errorf("spawn 2: %v", err)
			return
		}
		res := <-ch
		if res.Err != nil {
			t.Errorf("run 2: %v", res.Err)
		}
	}()
	wg.Wait()

	if app1.calls.Load() != 1 {
		t.Errorf("app1 calls = %d, want 1", app1.calls.Load())
	}
	if app2.calls.Load() != 1 {
		t.Errorf("app2 calls = %d, want 1", app2.calls.Load())
	}
	if defaultApprover.calls.Load() != 0 {
		t.Errorf("defaultApprover calls = %d, want 0", defaultApprover.calls.Load())
	}
	if m1 := prov1.seenModels(); len(m1) == 0 || m1[0] != "model-1" {
		t.Errorf("prov1 models = %v, want model-1", m1)
	}
	if m2 := prov2.seenModels(); len(m2) == 0 || m2[0] != "model-2" {
		t.Errorf("prov2 models = %v, want model-2", m2)
	}
	if len(defaultProv.seenModels()) != 0 {
		t.Errorf("defaultProv should not be called: %v", defaultProv.seenModels())
	}

	// Clearing thread-1 falls back to supervisor defaults.
	sup.ClearSessionBinding("thread-1")
	if _, ok := sup.SessionBindingFor("thread-1"); ok {
		t.Fatal("thread-1 binding still present after ClearSessionBinding")
	}

	// Contract-level Approver overrides session binding (thread-2).
	contractApp := &sbApprover{allow: true}
	contractProv := &sbRecordingProvider{tool: "write_two"}
	_, ch, err := sup.Spawn(context.Background(), "thread-2", agent.SpawnContract{
		Objective:        "override approver",
		ToolAllowlist:    []string{"write_two"},
		MaxTurns:         4,
		Approver:         contractApp,
		OverrideProvider: contractProv,
	})
	if err != nil {
		t.Fatalf("spawn contract override: %v", err)
	}
	<-ch
	if contractApp.calls.Load() != 1 {
		t.Errorf("contractApp calls = %d, want 1", contractApp.calls.Load())
	}
}

func TestSupervisor_SessionBindingModeAndNestedInheritance(t *testing.T) {
	log, err := agent.OpenStateDB(filepath.Join(t.TempDir(), "state.db"))
	if err != nil {
		t.Fatalf("open db: %v", err)
	}
	t.Cleanup(func() { agent.CloseStateDB(log) })

	seedParentThread(t, log, "solo-thread")
	seedParentThread(t, log, "root-thread")
	now := time.Now().UTC()
	if err := log.InsertAgent(context.Background(), agent.AgentRow{
		ID: "child-1", ParentID: "root-thread", RootID: "root-thread",
		State: agent.StateRunning, Attempt: 1, Title: "c1",
		CreatedAt: now, UpdatedAt: now, LastHeartbeatAt: now,
	}); err != nil {
		t.Fatalf("seed child-1: %v", err)
	}

	reg := tools.NewEmptyRegistry()
	reg.Register(sbWriteTool{name: "write"})
	prov := &sbRecordingProvider{tool: "write"}
	sup := agent.NewSupervisor(log, prov, reg)
	sup.SetMaxSpawnDepth(2)
	sup.SetMode(frame.ModeOrchestrator)
	t.Cleanup(sup.Shutdown)

	sup.SetSessionBinding("solo-thread", agent.SessionBinding{Mode: frame.ModeSolo})
	if _, _, err := sup.Spawn(context.Background(), "solo-thread", agent.SpawnContract{Objective: "denied"}); !errors.Is(err, agent.ErrSpawnRefusedSolo) {
		t.Fatalf("solo binding Spawn err = %v, want ErrSpawnRefusedSolo", err)
	}

	rootApp := &sbApprover{allow: true}
	sup.SetSessionBinding("root-thread", agent.SessionBinding{
		Approver: rootApp,
		Model:    "root-model",
		Mode:     frame.ModeOrchestrator,
	})
	_, ch, err := sup.Spawn(context.Background(), "child-1", agent.SpawnContract{
		Objective:     "grandchild inherits root binding",
		ToolAllowlist: []string{"write"},
		MaxTurns:      4,
	})
	if err != nil {
		t.Fatalf("grandchild spawn: %v", err)
	}
	res := <-ch
	if res.Err != nil {
		t.Fatalf("grandchild run: %v", res.Err)
	}
	if rootApp.calls.Load() != 1 {
		t.Errorf("rootApp calls = %d, want 1", rootApp.calls.Load())
	}
	if models := prov.seenModels(); len(models) == 0 || models[0] != "root-model" {
		t.Errorf("grandchild model = %v, want root-model", models)
	}
}

func TestSupervisor_SetProviderAndBaseRegistryConcurrentWithRunningChild(t *testing.T) {
	log, err := agent.OpenStateDB(filepath.Join(t.TempDir(), "state.db"))
	if err != nil {
		t.Fatalf("open db: %v", err)
	}
	t.Cleanup(func() { agent.CloseStateDB(log) })

	oldProv := &sbRecordingProvider{tool: "old_tool", delay: 30 * time.Millisecond}
	oldReg := tools.NewEmptyRegistry()
	oldReg.Register(sbWriteTool{name: "old_tool"})

	sup := agent.NewSupervisor(log, oldProv, oldReg)
	sup.SetDefaultModel("old-model")
	t.Cleanup(sup.Shutdown)

	_, ch1, err := sup.Spawn(context.Background(), "", agent.SpawnContract{
		Objective:     "in-flight child",
		ToolAllowlist: []string{"old_tool"},
		MaxTurns:      4,
	})
	if err != nil {
		t.Fatalf("spawn 1: %v", err)
	}

	newProv := &sbRecordingProvider{tool: "new_tool"}
	newReg := tools.NewEmptyRegistry()
	newReg.Register(sbWriteTool{name: "new_tool"})
	sup.SetProvider(newProv)
	sup.SetBaseRegistry(newReg)
	sup.SetDefaultModel("new-model")

	if sup.Provider() != newProv {
		t.Fatal("Provider() did not update")
	}
	if sup.BaseRegistry() != newReg {
		t.Fatal("BaseRegistry() did not update")
	}

	_, ch2, err := sup.Spawn(context.Background(), "", agent.SpawnContract{
		Objective:     "post-swap child",
		ToolAllowlist: []string{"new_tool"},
		MaxTurns:      4,
	})
	if err != nil {
		t.Fatalf("spawn 2: %v", err)
	}

	r1 := <-ch1
	r2 := <-ch2
	if r1.Err != nil || r2.Err != nil {
		t.Fatalf("runs failed: r1=%v r2=%v", r1.Err, r2.Err)
	}
	if m1 := oldProv.seenModels(); len(m1) == 0 || m1[0] != "old-model" {
		t.Errorf("in-flight child models = %v, want old-model", m1)
	}
	if m2 := newProv.seenModels(); len(m2) == 0 || m2[0] != "new-model" {
		t.Errorf("post-swap child models = %v, want new-model", m2)
	}

	// Nil supervisor safety on binding methods.
	var nilSup *agent.Supervisor
	nilSup.SetSessionBinding("a", agent.SessionBinding{})
	nilSup.ClearSessionBinding("a")
	if _, ok := nilSup.SessionBindingFor("a"); ok {
		t.Fatal("nil supervisor SessionBindingFor should be false")
	}
}
