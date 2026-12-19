package daemon

import (
	"context"
	"path/filepath"
	"testing"
	"time"

	"github.com/georgebuilds/carlos/internal/agent"
	"github.com/georgebuilds/carlos/internal/config"
	"github.com/georgebuilds/carlos/internal/providers"
	"github.com/georgebuilds/carlos/internal/tools"
)

type delayedShutdownProvider struct {
	calls int
}

func (p *delayedShutdownProvider) Name() string { return "fake" }
func (p *delayedShutdownProvider) Capabilities() providers.Capabilities {
	return providers.Capabilities{}
}
func (p *delayedShutdownProvider) Stream(_ context.Context, _ providers.Request) (<-chan providers.Event, error) {
	p.calls++
	ch := make(chan providers.Event, 4)
	if p.calls == 1 {
		tu := &providers.ToolUse{ID: "tu-1", Name: "wait_shutdown", Input: []byte(`{}`)}
		ch <- providers.Event{Kind: providers.EventToolUseStart, ToolUse: tu}
		ch <- providers.Event{Kind: providers.EventToolUseEnd, ToolUse: tu}
		ch <- providers.Event{Kind: providers.EventStopReason, Stop: "tool_use"}
	} else {
		ch <- providers.Event{Kind: providers.EventTextDelta, Text: "done"}
		ch <- providers.Event{Kind: providers.EventStopReason, Stop: "end_turn"}
	}
	close(ch)
	return ch, nil
}

type waitShutdownTool struct {
	started chan struct{}
	delay   time.Duration
}

func (t *waitShutdownTool) Name() string        { return "wait_shutdown" }
func (t *waitShutdownTool) Description() string { return "blocks until shutdown" }
func (t *waitShutdownTool) Schema() []byte      { return []byte(`{"type":"object"}`) }
func (t *waitShutdownTool) Execute(ctx context.Context, _ []byte) ([]byte, error) {
	select {
	case t.started <- struct{}{}:
	default:
	}
	<-ctx.Done()
	time.Sleep(t.delay)
	return nil, ctx.Err()
}

// TestRun_ShutdownJoinsBackgroundGoroutines starts the daemon with the
// gateway enabled and a real state.db, so acceptLoop, the away-watcher, and
// the reminder-watcher are all live and reading d.log. Cancelling the
// context must shut everything down cleanly: Run joins those goroutines
// (d.wg.Wait) before it closes d.log, so under `go test -race` there is no
// data race between a watcher's log.Read() and the log handle being closed.
//
// Before the WaitGroup join this test fails the race detector; it is the
// regression guard for that shutdown-ordering fix.
func TestRun_ShutdownJoinsBackgroundGoroutines(t *testing.T) {
	dir := t.TempDir()
	cfgPath := filepath.Join(dir, "config.yaml")
	cfg := &config.Config{
		UserName:        "Tester",
		Providers:       map[string]config.ProviderConfig{"anthropic": {APIKey: "k"}},
		DefaultProvider: "anthropic",
		Gateway:         config.GatewayConfig{Enabled: true},
	}
	if err := config.Save(cfgPath, cfg); err != nil {
		t.Fatal(err)
	}
	statePath := filepath.Join(dir, "state.db")
	log, openErr := agent.OpenStateDB(statePath)
	if openErr != nil {
		t.Skipf("OpenStateDB unavailable: %v", openErr)
	}
	_ = log.Close()

	d, err := New(Options{
		ConfigPath:     cfgPath,
		StateDBPath:    statePath,
		SocketPath:     shortSock(t),
		Provider:       &fakeProvider{name: "fake"},
		TickInterval:   25 * time.Millisecond,
		DisableSignals: true,
	})
	if err != nil {
		t.Fatal(err)
	}

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- d.Run(ctx) }()
	waitForSocket(t, d.opts.SocketPath, 2*time.Second)
	if !waitForGatewayWired(t, d, 2*time.Second) {
		t.Fatal("gateway runtime should be wired (watchers must be live for this test)")
	}
	// Let the watchers run at least one loop iteration so a close-vs-read
	// race would have a window to manifest.
	time.Sleep(60 * time.Millisecond)

	cancel()
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("Run returned error on shutdown: %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("Run did not exit within 5s - shutdown join may be deadlocked")
	}
}

func TestRun_ShutdownKeepsLogOpenDuringSupervisorShutdown(t *testing.T) {
	dir := t.TempDir()
	cfgPath := filepath.Join(dir, "config.yaml")
	cfg := &config.Config{
		UserName:        "Tester",
		Providers:       map[string]config.ProviderConfig{"anthropic": {APIKey: "k"}},
		DefaultProvider: "anthropic",
	}
	if err := config.Save(cfgPath, cfg); err != nil {
		t.Fatal(err)
	}
	statePath := filepath.Join(dir, "state.db")
	waitTool := &waitShutdownTool{
		started: make(chan struct{}, 1),
		delay:   60 * time.Millisecond,
	}
	reg := tools.NewEmptyRegistry()
	reg.Register(waitTool)

	d, err := New(Options{
		ConfigPath:     cfgPath,
		StateDBPath:    statePath,
		SocketPath:     shortSock(t),
		Provider:       &delayedShutdownProvider{},
		BaseTools:      reg,
		TickInterval:   25 * time.Millisecond,
		DisableSignals: true,
	})
	if err != nil {
		t.Fatal(err)
	}

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- d.Run(ctx) }()
	deadline := time.Now().Add(2 * time.Second)
	for {
		d.mu.Lock()
		started := !d.startedAt.IsZero()
		d.mu.Unlock()
		if started {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("daemon did not finish startup within 2s")
		}
		time.Sleep(10 * time.Millisecond)
	}

	sub, _, err := d.supervisor.Spawn(ctx, "", agent.SpawnContract{
		Objective:     "wait for shutdown",
		ToolAllowlist: []string{"wait_shutdown"},
	})
	if err != nil {
		t.Fatalf("Spawn: %v", err)
	}
	select {
	case <-waitTool.started:
	case <-time.After(2 * time.Second):
		t.Fatal("sub-agent did not reach wait_shutdown tool")
	}

	cancel()
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("Run returned error on shutdown: %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("Run did not exit within 5s")
	}

	reopened, err := agent.OpenStateDB(statePath)
	if err != nil {
		t.Fatalf("reopen state.db: %v", err)
	}
	defer reopened.Close()
	row, ok, err := reopened.GetAgent(context.Background(), sub.ID)
	if err != nil || !ok {
		t.Fatalf("GetAgent(%s): ok=%v err=%v", sub.ID, ok, err)
	}
	if row.TokensIn+row.TokensOut == 0 {
		t.Fatalf("persisted child tokens = 0 (event log was closed before supervisor shutdown)")
	}
}
