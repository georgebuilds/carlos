package main

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	sdkmcp "github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/georgebuilds/carlos/internal/agent"
	"github.com/georgebuilds/carlos/internal/config"
	"github.com/georgebuilds/carlos/internal/frame"
	"github.com/georgebuilds/carlos/internal/mcp"
	"github.com/georgebuilds/carlos/internal/providers"
	"github.com/georgebuilds/carlos/internal/tools"
	"github.com/georgebuilds/carlos/internal/web"
)

type writeChildStubTool struct {
	mu    sync.Mutex
	calls int
}

func (w *writeChildStubTool) Name() string        { return "write" }
func (w *writeChildStubTool) Description() string { return "stub write" }
func (w *writeChildStubTool) Schema() []byte      { return []byte(`{"type":"object"}`) }
func (w *writeChildStubTool) Execute(_ context.Context, _ []byte) ([]byte, error) {
	w.mu.Lock()
	w.calls++
	w.mu.Unlock()
	return []byte(`{"written":true}`), nil
}
func (w *writeChildStubTool) count() int {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.calls
}

type childWriteProvider struct {
	mu    sync.Mutex
	turns map[string]int
}

func (*childWriteProvider) Name() string                         { return "fake" }
func (*childWriteProvider) Capabilities() providers.Capabilities { return providers.Capabilities{} }
func (p *childWriteProvider) Stream(_ context.Context, req providers.Request) (<-chan providers.Event, error) {
	key := req.System
	if len(req.Messages) > 0 {
		for _, b := range req.Messages[0].Content {
			if b.Text != "" {
				key = b.Text
				break
			}
		}
	}
	p.mu.Lock()
	if p.turns == nil {
		p.turns = map[string]int{}
	}
	p.turns[key]++
	turn := p.turns[key]
	p.mu.Unlock()

	var toolResult string
	if len(req.Messages) > 1 {
		last := req.Messages[len(req.Messages)-1]
		for _, b := range last.Content {
			if b.Kind == "tool_result" {
				toolResult = string(b.ToolResult)
			}
		}
	}

	ch := make(chan providers.Event, 4)
	go func() {
		defer close(ch)
		if turn == 1 {
			ch <- providers.Event{Kind: providers.EventToolUseStart, ToolUse: &providers.ToolUse{ID: "tu-w", Name: "write"}}
			ch <- providers.Event{Kind: providers.EventToolUseEnd, ToolUse: &providers.ToolUse{ID: "tu-w", Name: "write", Input: []byte(`{"path":"out.txt","content":"hi"}`)}}
			ch <- providers.Event{Kind: providers.EventStopReason, Stop: "tool_use"}
			return
		}
		ch <- providers.Event{Kind: providers.EventTextDelta, Text: "result=" + toolResult}
		ch <- providers.Event{Kind: providers.EventStopReason, Stop: "end_turn"}
	}()
	return ch, nil
}

type blockingChildProvider struct {
	started chan struct{}
	once    sync.Once
}

func (*blockingChildProvider) Name() string                         { return "fake" }
func (*blockingChildProvider) Capabilities() providers.Capabilities { return providers.Capabilities{} }
func (p *blockingChildProvider) Stream(ctx context.Context, _ providers.Request) (<-chan providers.Event, error) {
	p.once.Do(func() { close(p.started) })
	ch := make(chan providers.Event, 2)
	go func() {
		defer close(ch)
		<-ctx.Done()
		ch <- providers.Event{Kind: providers.EventError, Err: ctx.Err()}
	}()
	return ch, nil
}

func startTestHTTPMCPServer(t *testing.T) string {
	t.Helper()
	srv := sdkmcp.NewServer(&sdkmcp.Implementation{Name: "test-mcp", Version: "1.0.0"}, nil)
	type pingArgs struct {
		Msg string `json:"msg"`
	}
	sdkmcp.AddTool(srv, &sdkmcp.Tool{Name: "ping", Description: "ping tool"}, func(ctx context.Context, req *sdkmcp.CallToolRequest, args pingArgs) (*sdkmcp.CallToolResult, any, error) {
		return &sdkmcp.CallToolResult{
			Content: []sdkmcp.Content{&sdkmcp.TextContent{Text: "pong:" + args.Msg}},
		}, nil, nil
	})
	handler := sdkmcp.NewStreamableHTTPHandler(func(*http.Request) *sdkmcp.Server { return srv }, nil)
	ts := httptest.NewServer(handler)
	t.Cleanup(ts.Close)
	return ts.URL
}

func TestNewCarlosBackend_ResolvesFrameFirstAndWiresMCP(t *testing.T) {
	t.Setenv("CARLOS_FRAME", "work")

	vaultDir := t.TempDir()
	for _, sub := range []string{"personal", "work"} {
		if err := os.MkdirAll(filepath.Join(vaultDir, sub), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(vaultDir, "personal", "pnote.md"), []byte("# P\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(vaultDir, "work", "wnote.md"), []byte("# W\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	mcpURL := startTestHTTPMCPServer(t)

	log, err := agent.OpenSQLiteEventLog(filepath.Join(t.TempDir(), "state.db"))
	if err != nil {
		t.Fatalf("open log: %v", err)
	}
	t.Cleanup(func() { _ = log.Close() })

	cfg := &config.Config{
		UserName:        "George",
		DefaultProvider: "anthropic",
		Providers: map[string]config.ProviderConfig{
			"anthropic": {APIKey: "test-key"},
		},
		Vault: config.VaultConfig{Path: vaultDir, Format: "obsidian"},
		Frames: frame.Config{
			Active:  "personal",
			Default: "personal",
			List: []frame.Frame{
				{Name: "personal", VaultSubtree: "personal"},
				{Name: "work", VaultSubtree: "work"},
			},
		},
		MCP: mcp.Config{
			Servers: []mcp.ServerConfig{
				{Name: "srv", Transport: mcp.TransportHTTP, URL: mcpURL, Frames: []string{"work"}},
			},
		},
	}

	srv := web.NewServer(web.Options{Log: log, Token: "test-token"})
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)

	b, err := newCarlosBackend(ctx, cfg, log, srv)
	if err != nil {
		t.Fatalf("newCarlosBackend: %v", err)
	}
	t.Cleanup(b.Shutdown)

	if b.frameName != "work" {
		t.Fatalf("frameName = %q, want work", b.frameName)
	}
	if _, ok := b.parent.Get("srv__ping"); !ok {
		t.Fatal("expected web backend to wire MCP tool srv__ping for resolved frame work")
	}
	aboutOut, err := b.baseReg.Execute(context.Background(), "carlos_about", []byte(`{"section":"active"}`))
	if err != nil || !strings.Contains(string(aboutOut), `"name":"work"`) {
		t.Fatalf("carlos_about = %s (err=%v), want work", aboutOut, err)
	}
	notesOut, err := b.baseReg.Execute(context.Background(), "notes_get", []byte(`{"note":"wnote"}`))
	if err != nil || !strings.Contains(string(notesOut), "work/wnote.md") {
		t.Fatalf("notes_get(wnote) = %s (err=%v)", notesOut, err)
	}
	todoOut, err := b.baseReg.Execute(context.Background(), "todo_add", []byte(`{"text":"web work todo"}`))
	if err != nil || !strings.Contains(string(todoOut), "work/todos.md") {
		t.Fatalf("todo_add = %s (err=%v)", todoOut, err)
	}
}

func TestCarlosBackend_ConcurrentThreadsIsolateSubAgentApprovals(t *testing.T) {
	t.Setenv("CARLOS_FRAME", "")
	log, err := agent.OpenSQLiteEventLog(filepath.Join(t.TempDir(), "state.db"))
	if err != nil {
		t.Fatalf("open log: %v", err)
	}
	t.Cleanup(func() { _ = log.Close() })

	cfg := &config.Config{
		UserName:        "George",
		DefaultProvider: "anthropic",
		Providers: map[string]config.ProviderConfig{
			"anthropic": {APIKey: "test-key", DefaultModel: "claude-sonnet-4-6"},
		},
		Frames: frame.Config{
			Active: "personal",
			List:   []frame.Frame{{Name: "personal", Mode: frame.ModeOrchestrator}},
		},
	}

	srv := web.NewServer(web.Options{Log: log, Token: "test-token"})
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)

	b, err := newCarlosBackend(ctx, cfg, log, srv)
	if err != nil {
		t.Fatalf("newCarlosBackend: %v", err)
	}
	t.Cleanup(b.Shutdown)

	// Swap in deterministic fake provider + stub write tool so sub-agents hit
	// each thread's WebApprover without calling any network API.
	fakeProv := &childWriteProvider{}
	stubWrite := &writeChildStubTool{}
	b.baseReg.Register(stubWrite)
	b.parent.Register(stubWrite)
	b.dispatch.provider = fakeProv
	b.sup.SetProvider(fakeProv)

	if err := b.Attach(context.Background(), "thread-1"); err != nil {
		t.Fatalf("Attach thread-1: %v", err)
	}
	// Attach thread-2 AFTER thread-1; must NOT steal thread-1's sub-agent approvals.
	if err := b.Attach(context.Background(), "thread-2"); err != nil {
		t.Fatalf("Attach thread-2: %v", err)
	}

	agentTool, ok := b.parent.Get("agent")
	if !ok {
		t.Fatal("missing agent tool on web parent registry")
	}

	type execRes struct {
		out []byte
		err error
	}
	res1Ch := make(chan execRes, 1)
	res2Ch := make(chan execRes, 1)

	go func() {
		in, _ := json.Marshal(map[string]any{
			"objective":      "child one writes",
			"output_format":  "text",
			"tool_allowlist": []string{"write"},
			"max_turns":      4,
		})
		out, err := agentTool.Execute(agent.WithSpawnParent(context.Background(), "thread-1"), in)
		res1Ch <- execRes{out: out, err: err}
	}()
	go func() {
		in, _ := json.Marshal(map[string]any{
			"objective":      "child two writes",
			"output_format":  "text",
			"tool_allowlist": []string{"write"},
			"max_turns":      4,
		})
		out, err := agentTool.Execute(agent.WithSpawnParent(context.Background(), "thread-2"), in)
		res2Ch <- execRes{out: out, err: err}
	}()

	waitPending := func(threadID string) string {
		t.Helper()
		deadline := time.Now().Add(3 * time.Second)
		for time.Now().Before(deadline) {
			pending := b.PendingApprovals(threadID)
			if len(pending) > 0 {
				if data, ok := pending[0].Data.(map[string]any); ok {
					if reqID, _ := data["request_id"].(string); reqID != "" {
						return reqID
					}
				}
			}
			time.Sleep(10 * time.Millisecond)
		}
		t.Fatalf("timed out waiting for pending approval on %s", threadID)
		return ""
	}

	req1 := waitPending("thread-1")
	req2 := waitPending("thread-2")

	// Allow thread-1's child; thread-2 must remain pending and isolated.
	if err := b.Resolve("thread-1", req1, "allow"); err != nil {
		t.Fatalf("Resolve thread-1: %v", err)
	}
	r1 := <-res1Ch
	if len(b.PendingApprovals("thread-2")) == 0 {
		t.Fatal("resolving thread-1 must not resolve thread-2's sub-agent approval")
	}
	if err := b.Resolve("thread-2", req2, "deny"); err != nil {
		t.Fatalf("Resolve thread-2: %v", err)
	}
	r2 := <-res2Ch
	if r1.err != nil || r2.err != nil {
		t.Fatalf("agent executions failed: r1=%v r2=%v", r1.err, r2.err)
	}
	if stubWrite.count() != 1 {
		t.Errorf("write tool executed %d time(s), want 1 (thread-1 allowed, thread-2 denied)", stubWrite.count())
	}
	if !strings.Contains(string(r1.out), `\"written\":true`) {
		t.Errorf("thread-1 child output = %s, want written:true", r1.out)
	}
	if !strings.Contains(string(r2.out), "rejected by user") {
		t.Errorf("thread-2 child output = %s, want rejected by user", r2.out)
	}
}

func TestCarlosBackend_ShutdownJoinsSupervisorChildren(t *testing.T) {
	dir := t.TempDir()
	log, err := agent.OpenSQLiteEventLog(filepath.Join(dir, "state.db"))
	if err != nil {
		t.Fatalf("open log: %v", err)
	}
	defer func() { _ = log.Close() }()

	blocking := &blockingChildProvider{started: make(chan struct{})}
	sup := agent.NewSupervisor(log, blocking, tools.NewEmptyRegistry())
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	sup.Run(ctx)

	srv := web.NewServer(web.Options{Log: log, Token: "test-token"})
	b := &carlosBackend{
		cfg:       &config.Config{UserName: "george"},
		log:       log,
		sup:       sup,
		parent:    tools.NewEmptyRegistry(),
		src:       web.NewWebTextSource(srv.Hub()),
		hub:       srv,
		dispatch:  &dispatch{provider: blocking, name: "fake", model: "fake-model"},
		lifeCtx:   ctx,
		attached:  map[string]*webThread{},
		frameRoot: map[string]string{},
	}

	_, resCh, err := sup.Spawn(context.Background(), "", agent.SpawnContract{
		Objective: "blocking child",
	})
	if err != nil {
		t.Fatalf("Spawn: %v", err)
	}
	<-blocking.started

	b.Shutdown()

	select {
	case <-resCh:
	default:
		t.Fatal("Shutdown returned before blocking child finished and sent SpawnResult")
	}
}
