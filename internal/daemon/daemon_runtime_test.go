package daemon

import (
	"bytes"
	"context"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	sdkmcp "github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/georgebuilds/carlos/internal/agent"
	"github.com/georgebuilds/carlos/internal/config"
	"github.com/georgebuilds/carlos/internal/frame"
	"github.com/georgebuilds/carlos/internal/mcp"
	"github.com/georgebuilds/carlos/internal/schedule"
)

type captureContractSpawner struct {
	captured  agent.SpawnContract
	hasMCP    bool
	hasSecret bool
	toolCount int
}

func (s *captureContractSpawner) Spawn(_ context.Context, _ string, c agent.SpawnContract) (*agent.SubAgent, <-chan agent.SpawnResult, error) {
	s.captured = c
	if c.OverrideRegistry != nil {
		_, s.hasMCP = c.OverrideRegistry.Get("srv__ping")
		_, s.hasSecret = c.OverrideRegistry.Get("srv__secret")
		s.toolCount = len(c.OverrideRegistry.All())
	}
	ch := make(chan agent.SpawnResult, 1)
	ch <- agent.SpawnResult{AgentID: "a-1"}
	close(ch)
	return &agent.SubAgent{ID: "a-1", State: agent.StateDone}, ch, nil
}

func startDaemonTestMCP(t *testing.T, extraTools ...string) string {
	t.Helper()
	srv := sdkmcp.NewServer(&sdkmcp.Implementation{Name: "daemon-mcp", Version: "1.0.0"}, nil)
	type pingArgs struct{}
	sdkmcp.AddTool(srv, &sdkmcp.Tool{Name: "ping", Description: "ping"}, func(ctx context.Context, req *sdkmcp.CallToolRequest, _ pingArgs) (*sdkmcp.CallToolResult, any, error) {
		return &sdkmcp.CallToolResult{Content: []sdkmcp.Content{&sdkmcp.TextContent{Text: "pong"}}}, nil, nil
	})
	for _, et := range extraTools {
		name := et
		sdkmcp.AddTool(srv, &sdkmcp.Tool{Name: name, Description: name}, func(ctx context.Context, req *sdkmcp.CallToolRequest, _ pingArgs) (*sdkmcp.CallToolResult, any, error) {
			return &sdkmcp.CallToolResult{Content: []sdkmcp.Content{&sdkmcp.TextContent{Text: name}}}, nil, nil
		})
	}
	handler := sdkmcp.NewStreamableHTTPHandler(func(*http.Request) *sdkmcp.Server { return srv }, nil)
	ts := httptest.NewServer(handler)
	t.Cleanup(ts.Close)
	return ts.URL
}

func TestDaemon_FireWiresTodosIdentitySkillsAndMCP(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("HOME", dir)
	todosDir := filepath.Join(dir, "todos")
	skillsDir := filepath.Join(dir, ".carlos", "skills", "work-digest")
	if err := os.MkdirAll(skillsDir, 0o755); err != nil {
		t.Fatal(err)
	}
	skillMD := "---\nname: work-digest\ndescription: digest work items\nframes:\n  - work\n---\n\nRun digest.\n"
	if err := os.WriteFile(filepath.Join(skillsDir, "SKILL.md"), []byte(skillMD), 0o644); err != nil {
		t.Fatal(err)
	}

	mcpURL := startDaemonTestMCP(t)
	cfgPath := filepath.Join(dir, "config.yaml")
	cfg := &config.Config{
		UserName:        "George",
		DefaultProvider: "anthropic",
		Providers: map[string]config.ProviderConfig{
			"anthropic": {APIKey: "sk-ant", DefaultModel: "claude-sonnet-4-6"},
		},
		Todos: config.TodosConfig{Path: todosDir},
		Frames: frame.Config{
			Active:  "personal",
			Default: "personal",
			List: []frame.Frame{
				{Name: "personal"},
				{
					Name: "work",
					Capabilities: map[string]map[string]any{
						"calendar": {"backend": "caldav"},
					},
				},
			},
		},
		MCP: mcp.Config{
			Servers: []mcp.ServerConfig{
				{Name: "srv", Transport: mcp.TransportHTTP, URL: mcpURL, Frames: []string{"work"}},
			},
		},
	}
	if err := config.Save(cfgPath, cfg); err != nil {
		t.Fatalf("save config: %v", err)
	}

	spawner := &captureContractSpawner{}
	d, err := New(Options{
		ConfigPath:     cfgPath,
		SocketPath:     filepath.Join(dir, "daemon.sock"),
		Spawner:        spawner,
		DisableSignals: true,
		TickInterval:   time.Hour,
	})
	if err != nil {
		t.Fatalf("daemon.New: %v", err)
	}
	d.spawner = spawner
	if err := d.loadConfig(); err != nil {
		t.Fatalf("loadConfig: %v", err)
	}

	sched := schedule.Schedule{
		Name:   "work-check",
		Spec:   "0 9 * * *",
		Frame:  "work",
		Prompt: "summarize work",
	}

	// Verify resolveFrameForFire populates FrameInfo + full toolset.
	name, info, reg, _, _ := d.resolveFrameForFire(sched)
	if name != "work" {
		t.Fatalf("resolved frame = %q, want work", name)
	}
	if info.Capabilities["calendar"] != "caldav" {
		t.Errorf("FrameInfo.Capabilities = %+v, want calendar=caldav", info.Capabilities)
	}
	if len(info.Skills) == 0 {
		t.Errorf("expected FrameInfo.Skills to be populated")
	}

	aboutOut, err := reg.Execute(context.Background(), "carlos_about", []byte(`{}`))
	if err != nil || !strings.Contains(string(aboutOut), `"user":"George"`) || !strings.Contains(string(aboutOut), `"anthropic"`) {
		t.Fatalf("carlos_about = %s (err=%v)", aboutOut, err)
	}
	skillOut, err := reg.Execute(context.Background(), "skill_use", []byte(`{"name":"work-digest"}`))
	if err != nil || !strings.Contains(string(skillOut), "Run digest.") {
		t.Fatalf("skill_use = %s (err=%v)", skillOut, err)
	}
	todoOut, err := reg.Execute(context.Background(), "todo_add", []byte(`{"text":"daemon task"}`))
	if err != nil || !strings.Contains(string(todoOut), filepath.Join("work", "todos.md")) {
		t.Fatalf("todo_add = %s (err=%v)", todoOut, err)
	}

	// Verify fire() wires MCP tools onto contract.OverrideRegistry.
	if ok := d.fire(context.Background(), sched); !ok {
		t.Fatal("fire() returned false")
	}
	if !spawner.hasMCP {
		t.Fatal("expected fire() OverrideRegistry to carry MCP tool srv__ping for work frame")
	}
}

func TestDaemon_FireFiltersToolExposedCapsToolsAndLogsMCPWarnings(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("HOME", dir)

	extra := make([]string, 0, 211)
	extra = append(extra, "secret")
	for i := 0; i < 210; i++ {
		extra = append(extra, fmt.Sprintf("extra_%03d", i))
	}
	mcpURL := startDaemonTestMCP(t, extra...)

	allowed := make([]string, 0, 211)
	allowed = append(allowed, "ping")
	for i := 0; i < 210; i++ {
		allowed = append(allowed, fmt.Sprintf("extra_%03d", i))
	}

	cfgPath := filepath.Join(dir, "config.yaml")
	cfg := &config.Config{
		UserName:        "George",
		DefaultProvider: "openrouter",
		Providers: map[string]config.ProviderConfig{
			"openrouter": {APIKey: "sk-or", DefaultModel: "x-ai/grok-4"},
		},
		Frames: frame.Config{
			Active:  "work",
			Default: "work",
			List:    []frame.Frame{{Name: "work", Provider: "openrouter", Model: "x-ai/grok-4"}},
		},
		MCP: mcp.Config{
			Servers: []mcp.ServerConfig{
				{Name: "srv", Transport: mcp.TransportHTTP, URL: mcpURL, Tools: allowed, Frames: []string{"work"}},
				{Name: "broken", Command: "/path/that/does/not/exist/mcp-bin", Frames: []string{"work"}},
			},
		},
	}
	if err := config.Save(cfgPath, cfg); err != nil {
		t.Fatalf("save config: %v", err)
	}

	var logBuf bytes.Buffer
	spawner := &captureContractSpawner{}
	d, err := New(Options{
		ConfigPath:     cfgPath,
		SocketPath:     filepath.Join(dir, "daemon.sock"),
		Spawner:        spawner,
		DisableSignals: true,
		TickInterval:   time.Hour,
		Logger:         slog.New(slog.NewTextHandler(&logBuf, nil)),
	})
	if err != nil {
		t.Fatalf("daemon.New: %v", err)
	}
	d.spawner = spawner
	if err := d.loadConfig(); err != nil {
		t.Fatalf("loadConfig: %v", err)
	}

	sched := schedule.Schedule{Name: "capped", Spec: "0 9 * * *", Frame: "work", Prompt: "run"}
	if ok := d.fire(context.Background(), sched); !ok {
		t.Fatal("fire() returned false")
	}
	if spawner.hasSecret {
		t.Fatal("srv__secret bypassed ToolExposed allowlist into OverrideRegistry")
	}
	if spawner.toolCount > 200 {
		t.Fatalf("OverrideRegistry has %d tools, want <= 200 cap for x-ai/grok-4", spawner.toolCount)
	}
	if !strings.Contains(logBuf.String(), "carlos: mcp:") || !strings.Contains(logBuf.String(), "dropped") {
		t.Fatalf("expected MCP connect & cap warnings in daemon slog output, got %q", logBuf.String())
	}
}
