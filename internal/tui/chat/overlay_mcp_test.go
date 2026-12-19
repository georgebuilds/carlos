package chat

import (
	"errors"
	"sort"
	"strings"
	"testing"
)

type fakeMCPMgr struct {
	servers    []MCPManagedServer
	allowCalls map[string][]string
	autoCalls  map[string]bool
	allowErr   error // when set, SetAllow fails and records nothing
	autoErr    error // when set, SetAutoApprove fails and records nothing
	capModel   string
	capCap     int
	capExposed int
}

func newFakeMCPMgr(servers []MCPManagedServer) *fakeMCPMgr {
	return &fakeMCPMgr{servers: servers, allowCalls: map[string][]string{}, autoCalls: map[string]bool{}}
}

func (f *fakeMCPMgr) Servers() []MCPManagedServer { return f.servers }
func (f *fakeMCPMgr) SetAllow(server string, allow []string) error {
	if f.allowErr != nil {
		return f.allowErr
	}
	f.allowCalls[server] = allow
	return nil
}
func (f *fakeMCPMgr) SetAutoApprove(server string, on bool) error {
	if f.autoErr != nil {
		return f.autoErr
	}
	f.autoCalls[server] = on
	return nil
}
func (f *fakeMCPMgr) CapStatus() (string, int, int) { return f.capModel, f.capCap, f.capExposed }

func srvWithTools(name string, raws ...string) MCPManagedServer {
	t := make([]MCPManagedTool, len(raws))
	for i, r := range raws {
		t[i] = MCPManagedTool{Raw: r, Enabled: true}
	}
	return MCPManagedServer{Name: name, Connected: true, Tools: t}
}

func TestFlushMCPWorking_SubsetPersistsSortedAllowlist(t *testing.T) {
	mgr := newFakeMCPMgr([]MCPManagedServer{srvWithTools("do", "c", "a", "b")})
	m := &Model{mcpMgr: mgr, mcpOv: mcpOverlay{servers: mgr.servers, workingSrv: "do",
		working: map[string]bool{"a": true, "b": false, "c": true}, dirty: true}}
	m.flushMCPWorking()
	got := mgr.allowCalls["do"]
	sort.Strings(got)
	if strings.Join(got, ",") != "a,c" {
		t.Errorf("SetAllow=%v want [a c]", mgr.allowCalls["do"])
	}
}

func TestFlushMCPWorking_AllEnabledPersistsNil(t *testing.T) {
	mgr := newFakeMCPMgr([]MCPManagedServer{srvWithTools("do", "a", "b")})
	m := &Model{mcpMgr: mgr, mcpOv: mcpOverlay{servers: mgr.servers, workingSrv: "do",
		working: map[string]bool{"a": true, "b": true}, dirty: true}}
	m.flushMCPWorking()
	if got, ok := mgr.allowCalls["do"]; !ok || got != nil {
		t.Errorf("all-enabled should persist nil (expose-all), got %v ok=%v", got, ok)
	}
}

func TestFlushMCPWorking_AllDisabledPersistsHideSentinel(t *testing.T) {
	mgr := newFakeMCPMgr([]MCPManagedServer{srvWithTools("do", "a", "b")})
	m := &Model{mcpMgr: mgr, mcpOv: mcpOverlay{servers: mgr.servers, workingSrv: "do",
		working: map[string]bool{"a": false, "b": false}, dirty: true}}
	m.flushMCPWorking()
	got, ok := mgr.allowCalls["do"]
	if !ok || len(got) != 1 || got[0] != hideAllToolsSentinel {
		t.Errorf("all-disabled should persist the hide-all sentinel [\"\"], got %v ok=%v", got, ok)
	}
}

func TestFlushMCPWorking_NotDirtyNoOp(t *testing.T) {
	mgr := newFakeMCPMgr([]MCPManagedServer{srvWithTools("do", "a")})
	m := &Model{mcpMgr: mgr, mcpOv: mcpOverlay{servers: mgr.servers, workingSrv: "do",
		working: map[string]bool{"a": false}, dirty: false}}
	m.flushMCPWorking()
	if len(mgr.allowCalls) != 0 {
		t.Errorf("clean working set must not persist: %v", mgr.allowCalls)
	}
}

func TestFlushMCPWorking_SurfacesSaveError(t *testing.T) {
	mgr := newFakeMCPMgr([]MCPManagedServer{srvWithTools("do", "a", "b")})
	mgr.allowErr = errors.New("disk full")
	m := &Model{mcpMgr: mgr, mcpOv: mcpOverlay{servers: mgr.servers, workingSrv: "do",
		working: map[string]bool{"a": true, "b": false}, dirty: true}}
	cmd := m.flushMCPWorking()
	if cmd == nil {
		t.Fatal("a failed save must return a status cmd, not be swallowed")
	}
	msg, ok := cmd().(statusMsg)
	if !ok || msg.kind != statusError || !strings.Contains(msg.text, "disk full") {
		t.Errorf("want statusError mentioning the error, got %+v ok=%v", msg, ok)
	}
}

func TestFlushMCPWorking_NilCmdOnSuccess(t *testing.T) {
	mgr := newFakeMCPMgr([]MCPManagedServer{srvWithTools("do", "a", "b")})
	m := &Model{mcpMgr: mgr, mcpOv: mcpOverlay{servers: mgr.servers, workingSrv: "do",
		working: map[string]bool{"a": true, "b": false}, dirty: true}}
	if cmd := m.flushMCPWorking(); cmd != nil {
		t.Errorf("a successful flush should return nil cmd, got %v", cmd())
	}
}

func TestHandleMCPServersKey_AutoApproveSaveErrorSurfaces(t *testing.T) {
	mgr := newFakeMCPMgr([]MCPManagedServer{srvWithTools("do", "a")})
	mgr.autoErr = errors.New("disk full")
	m := &Model{mcpMgr: mgr, mcpOv: mcpOverlay{servers: mgr.servers, active: true}}
	_, cmd, handled := m.handleMCPServersKey(key("a"))
	if !handled {
		t.Fatal("the key must be handled")
	}
	if cmd == nil {
		t.Fatal("an auto-approve save failure must surface a status cmd")
	}
	msg, ok := cmd().(statusMsg)
	if !ok || msg.kind != statusError || !strings.Contains(msg.text, "disk full") {
		t.Errorf("want statusError, got %+v ok=%v", msg, ok)
	}
}

func TestFilteredMCPTools(t *testing.T) {
	m := &Model{
		mcpOv: mcpOverlay{
			servers: []MCPManagedServer{{Name: "do", Tools: []MCPManagedTool{
				{Raw: "droplet_list", Description: "list droplets"},
				{Raw: "database_create", Description: "make a db"},
				{Raw: "app_deploy", Description: "deploy"},
			}}},
			workingSrv: "do",
		},
	}
	m.mcpOv.filter = "droplet"
	got := m.filteredMCPTools()
	if len(got) != 1 || got[0].Raw != "droplet_list" {
		t.Errorf("filter droplet => %v", got)
	}
	m.mcpOv.filter = "db" // matches description "make a db"
	if got := m.filteredMCPTools(); len(got) != 1 || got[0].Raw != "database_create" {
		t.Errorf("filter db => %v", got)
	}
	m.mcpOv.filter = ""
	if got := m.filteredMCPTools(); len(got) != 3 {
		t.Errorf("empty filter => all, got %d", len(got))
	}
}

func TestSetAllMCPWorking(t *testing.T) {
	m := &Model{
		mcpOv: mcpOverlay{
			servers:    []MCPManagedServer{srvWithTools("do", "a", "b", "c")},
			workingSrv: "do",
			working:    map[string]bool{},
		},
	}
	m.setAllMCPWorking(true)
	for _, k := range []string{"a", "b", "c"} {
		if !m.mcpOv.working[k] {
			t.Errorf("setAll(true) missed %q", k)
		}
	}
	if !m.mcpOv.dirty {
		t.Error("setAll should mark dirty")
	}
	m.setAllMCPWorking(false)
	for _, k := range []string{"a", "b", "c"} {
		if m.mcpOv.working[k] {
			t.Errorf("setAll(false) left %q on", k)
		}
	}
}

func TestWrapCursor(t *testing.T) {
	if wrapCursor(-1, 3) != 2 {
		t.Error("wrap up")
	}
	if wrapCursor(3, 3) != 0 {
		t.Error("wrap down")
	}
	if wrapCursor(1, 3) != 1 {
		t.Error("middle")
	}
	if wrapCursor(5, 0) != 0 {
		t.Error("empty")
	}
}

func TestScrollWindow(t *testing.T) {
	rows := []string{"0", "1", "2", "3", "4", "5"}
	w, below := scrollWindow(rows, 0, 3)
	if strings.Join(w, "") != "012" || below != 3 {
		t.Errorf("top window=%v below=%d", w, below)
	}
	w, below = scrollWindow(rows, 5, 3)
	if strings.Join(w, "") != "345" || below != 0 {
		t.Errorf("bottom window=%v below=%d", w, below)
	}
	w, below = scrollWindow(rows[:2], 0, 3)
	if len(w) != 2 || below != 0 {
		t.Errorf("under capacity window=%v below=%d", w, below)
	}
}

func TestEnabledCount(t *testing.T) {
	s := MCPManagedServer{Tools: []MCPManagedTool{{Enabled: true}, {Enabled: false}, {Enabled: true}}}
	if enabledCount(s) != 2 {
		t.Errorf("enabledCount=%d want 2", enabledCount(s))
	}
}

func TestWithMCPManager(t *testing.T) {
	mgr := newFakeMCPMgr(nil)
	m := &Model{}
	WithMCPManager(mgr)(m)
	if m.mcpMgr != mgr {
		t.Error("WithMCPManager did not set mcpMgr")
	}
}

func TestOpenCloseMCPOverlay(t *testing.T) {
	mgr := newFakeMCPMgr([]MCPManagedServer{srvWithTools("do", "a")})
	m := &Model{mcpMgr: mgr}
	m.openMCPOverlay()
	if !m.mcpOv.active || m.mcpOv.level != 0 || len(m.mcpOv.servers) != 1 {
		t.Fatalf("open: active=%v level=%d servers=%d", m.mcpOv.active, m.mcpOv.level, len(m.mcpOv.servers))
	}
	m.closeMCPOverlay()
	if m.mcpOv.active || m.mcpOv.servers != nil {
		t.Errorf("close did not reset state")
	}
}

func TestHandleMCPServersKey_NavEnterEscAuto(t *testing.T) {
	mgr := newFakeMCPMgr([]MCPManagedServer{srvWithTools("a", "x"), srvWithTools("b", "y")})
	m := &Model{mcpMgr: mgr, mcpOv: mcpOverlay{servers: mgr.servers, active: true}}

	m.handleMCPServersKey(key("down"))
	if m.mcpOv.srvCursor != 1 {
		t.Errorf("down: cursor=%d", m.mcpOv.srvCursor)
	}
	m.handleMCPServersKey(key("up"))
	if m.mcpOv.srvCursor != 0 {
		t.Errorf("up: cursor=%d", m.mcpOv.srvCursor)
	}
	// `a` toggles the focused server's auto-approve (was false -> true).
	m.handleMCPServersKey(key("a"))
	if v, ok := mgr.autoCalls["a"]; !ok || !v {
		t.Errorf("auto toggle: %v ok=%v", v, ok)
	}
	// enter drills into the tool picker.
	m.handleMCPServersKey(key("enter"))
	if m.mcpOv.level != 1 || m.mcpOv.workingSrv != "a" {
		t.Errorf("enter: level=%d srv=%q", m.mcpOv.level, m.mcpOv.workingSrv)
	}
	// esc from the servers level closes the overlay.
	m.mcpOv.level = 0
	m.handleMCPServersKey(key("esc"))
	if m.mcpOv.active {
		t.Error("esc should close")
	}
}

func TestHandleMCPToolsKey_ToggleAllNoneFilterBack(t *testing.T) {
	mgr := newFakeMCPMgr([]MCPManagedServer{srvWithTools("do", "a", "b")})
	m := &Model{mcpMgr: mgr, mcpOv: mcpOverlay{servers: mgr.servers}}
	m.enterMCPTools() // loads working set from server 0 ("do")
	if m.mcpOv.level != 1 {
		t.Fatalf("enterMCPTools level=%d", m.mcpOv.level)
	}
	// space toggles the cursor tool off.
	m.handleMCPToolsKey(key(" "))
	tools := m.filteredMCPTools()
	if m.mcpOv.working[tools[0].Raw] {
		t.Error("space should toggle off")
	}
	// n disables all, a enables all.
	m.handleMCPToolsKey(key("n"))
	if m.mcpOv.working["a"] || m.mcpOv.working["b"] {
		t.Error("n should disable all")
	}
	m.handleMCPToolsKey(key("a"))
	if !m.mcpOv.working["a"] || !m.mcpOv.working["b"] {
		t.Error("a should enable all")
	}
	// / enters filter mode; a rune types into the filter; esc exits filter.
	m.handleMCPToolsKey(key("/"))
	if !m.mcpOv.filterMode {
		t.Error("/ should enter filter mode")
	}
	m.handleMCPToolsKey(key("a"))
	if m.mcpOv.filter != "a" {
		t.Errorf("filter=%q want a", m.mcpOv.filter)
	}
	m.handleMCPToolsKey(key("backspace"))
	if m.mcpOv.filter != "" {
		t.Errorf("backspace: filter=%q", m.mcpOv.filter)
	}
	m.handleMCPToolsKey(key("esc"))
	if m.mcpOv.filterMode {
		t.Error("esc should exit filter mode")
	}
	// esc again flushes and returns to the servers level.
	m.handleMCPToolsKey(key("esc"))
	if m.mcpOv.level != 0 {
		t.Errorf("esc should go back to servers, level=%d", m.mcpOv.level)
	}
}

// If the working server vanishes from the snapshot (config edited elsewhere
// while the overlay is open), the tools level says so instead of rendering a
// bare "name · 0/0 enabled".
func TestRenderMCPOverlay_WorkingServerGone(t *testing.T) {
	mgr := newFakeMCPMgr([]MCPManagedServer{srvWithTools("do", "a", "b")})
	m := &Model{mcpMgr: mgr, mcpOv: mcpOverlay{servers: mgr.servers}}
	m.enterMCPTools()        // working server = "do"
	m.mcpOv.servers = nil    // server disappeared from the snapshot
	out := renderMCPOverlay(m, 80, 20)
	if !strings.Contains(out, "no longer configured") {
		t.Errorf("vanished server should render a clear note, got:\n%s", out)
	}
}

func TestHandleMCPOverlayKey_CtrlCFallsThrough(t *testing.T) {
	m := &Model{mcpOv: mcpOverlay{servers: []MCPManagedServer{srvWithTools("do", "a")}}}
	_, _, handled := m.handleMCPOverlayKey(key("ctrl+c"))
	if handled {
		t.Error("ctrl+c must fall through (handled=false) so the user can quit")
	}
}

func TestRenderMCPOverlay_BothLevelsAndBanner(t *testing.T) {
	mgr := newFakeMCPMgr([]MCPManagedServer{srvWithTools("digitalocean", "droplet_list", "db_create")})
	mgr.capModel, mgr.capCap, mgr.capExposed = "x-ai/grok-4", 200, 240
	m := &Model{mcpMgr: mgr, mcpOv: mcpOverlay{servers: mgr.servers}}

	out := renderMCPOverlay(m, 80, 20) // servers level
	if !strings.Contains(out, "digitalocean") {
		t.Error("servers render missing server name")
	}
	if !strings.Contains(out, "grok") {
		t.Error("cap banner missing on overflow")
	}

	m.enterMCPTools()
	out = renderMCPOverlay(m, 80, 20) // tools level
	if !strings.Contains(out, "droplet_list") || !strings.Contains(out, "db_create") {
		t.Error("tools render missing tool names")
	}
}
