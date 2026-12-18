package web

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http/httptest"
	"os/exec"
	"strings"
	"testing"
	"time"
)

// driveBackend returns a CCBackend with driving enabled over a throwaway
// hub, so the approval bridge can be exercised without spawning claude.
func driveBackend(t *testing.T) *CCBackend {
	t.Helper()
	b := newCCBackendAt(t.TempDir())
	b.EnableDrive(context.Background(), newEphemeralHub(), "http://127.0.0.1:0", "tok", "/bin/carlos")
	return b
}

func TestCCBackend_CapsReflectDrive(t *testing.T) {
	observe := newCCBackendAt(t.TempDir())
	if observe.Caps()["send"] {
		t.Error("observe-only backend must not advertise send")
	}
	drive := driveBackend(t)
	caps := drive.Caps()
	if !caps["send"] || !caps["approve"] {
		t.Errorf("drive backend caps = %v, want send+approve", caps)
	}
}

// The approval bridge: RequestApproval (the hook's side) blocks until
// Resolve (the browser's side) answers, surfacing approval_request and
// approval_resolved on the hub in between.
func TestCCBackend_ApprovalRoundTrip(t *testing.T) {
	b := driveBackend(t)
	ch, unsub := b.hub.subscribe("cc:t1")
	defer unsub()

	got := make(chan string, 1)
	go func() {
		got <- b.RequestApproval("cc:t1", "Bash", json.RawMessage(`{"command":"ls"}`))
	}()

	// The approval_request reaches the SSE hub with a request_id we can
	// resolve.
	var reqID string
	select {
	case ev := <-ch:
		if ev.Kind != "approval_request" {
			t.Fatalf("first hub event = %q, want approval_request", ev.Kind)
		}
		reqID = ev.Data.(map[string]any)["request_id"].(string)
	case <-time.After(2 * time.Second):
		t.Fatal("no approval_request on the hub")
	}

	// It is visible to a reconnecting client until resolved.
	if pend := b.PendingApprovals("cc:t1"); len(pend) != 1 {
		t.Errorf("PendingApprovals = %d, want 1 while blocked", len(pend))
	}

	if err := b.Resolve("cc:t1", reqID, "allow"); err != nil {
		t.Fatalf("Resolve: %v", err)
	}
	select {
	case d := <-got:
		if d != "allow" {
			t.Errorf("decision = %q, want allow", d)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("RequestApproval never returned after Resolve")
	}
	if pend := b.PendingApprovals("cc:t1"); len(pend) != 0 {
		t.Errorf("PendingApprovals = %d after resolve, want 0", len(pend))
	}
}

// allow_always collapses to allow for CC (the hook cannot express a durable
// always); deny and unknown decisions deny.
func TestCCBackend_ResolveDecisionMapping(t *testing.T) {
	for _, tc := range []struct{ in, want string }{
		{"allow", "allow"}, {"allow_always", "allow"}, {"deny", "deny"},
	} {
		b := driveBackend(t)
		got := make(chan string, 1)
		go func() { got <- b.RequestApproval("cc:t1", "Edit", nil) }()
		// wait for the pending registration
		var rid string
		for i := 0; i < 100 && rid == ""; i++ {
			b.driveMu.Lock()
			for id := range b.pending {
				rid = id
			}
			b.driveMu.Unlock()
			time.Sleep(time.Millisecond)
		}
		if rid == "" {
			t.Fatal("approval never registered")
		}
		_ = b.Resolve("cc:t1", rid, tc.in)
		if d := <-got; d != tc.want {
			t.Errorf("Resolve(%q) -> %q, want %q", tc.in, d, tc.want)
		}
	}
}

// Detaching a thread denies any approval still blocked on it (so the hook
// unblocks and claude reports the tool as denied).
func TestCCBackend_DetachDeniesPending(t *testing.T) {
	b := driveBackend(t)
	got := make(chan string, 1)
	go func() { got <- b.RequestApproval("cc:t1", "Bash", nil) }()
	for i := 0; i < 100; i++ {
		if len(b.PendingApprovals("cc:t1")) == 1 {
			break
		}
		time.Sleep(time.Millisecond)
	}
	_ = b.Detach("cc:t1")
	select {
	case d := <-got:
		if d != "deny" {
			t.Errorf("detach decision = %q, want deny", d)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("detach did not unblock the pending approval")
	}
}

// The HTTP intake handler blocks until the browser resolves, then returns
// the decision the hook relays to claude.
func TestServer_CCHookEndpoint(t *testing.T) {
	log, path := newTestLog(t)
	gs := newTestGroups(t, path)
	cc := driveBackend(t)
	s := NewServer(Options{Log: log, Groups: gs, Token: testToken})
	s.Register(cc)

	// Fire the hook request on a goroutine (it blocks on the human).
	rec := httptest.NewRecorder()
	done := make(chan struct{})
	go func() {
		body := `{"thread":"cc:t1","tool_name":"Bash","tool_input":{"command":"ls"}}`
		req := httptest.NewRequest("POST", "/api/cc/hook", strings.NewReader(body))
		req.Header.Set("Authorization", "Bearer "+testToken)
		s.Handler().ServeHTTP(rec, req)
		close(done)
	}()

	// Resolve it from "the browser".
	var rid string
	for i := 0; i < 200 && rid == ""; i++ {
		for _, ev := range cc.PendingApprovals("cc:t1") {
			rid = ev.Data.(map[string]any)["request_id"].(string)
		}
		time.Sleep(time.Millisecond)
	}
	if rid == "" {
		t.Fatal("hook never registered a pending approval")
	}
	_ = cc.Resolve("cc:t1", rid, "deny")

	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("hook endpoint never returned")
	}
	if rec.Code != 200 {
		t.Fatalf("hook status = %d", rec.Code)
	}
	var out struct {
		Decision string `json:"decision"`
	}
	_ = json.Unmarshal(rec.Body.Bytes(), &out)
	if out.Decision != "deny" {
		t.Errorf("hook decision = %q, want deny", out.Decision)
	}
}

func TestCCBackend_ResolveRejectsCrossThreadAndDuplicate(t *testing.T) {
	b := driveBackend(t)
	got := make(chan string, 1)
	go func() {
		got <- b.RequestApproval("cc:t1", "Bash", json.RawMessage(`{"command":"ls"}`))
	}()

	var reqID string
	for i := 0; i < 200 && reqID == ""; i++ {
		for _, ev := range b.PendingApprovals("cc:t1") {
			reqID = ev.Data.(map[string]any)["request_id"].(string)
		}
		time.Sleep(time.Millisecond)
	}
	if reqID == "" {
		t.Fatal("approval never registered")
	}

	// Wrong thread must be rejected and must not resolve cc:t1's prompt.
	if err := b.Resolve("cc:t2", reqID, "allow"); err == nil {
		t.Fatalf("Resolve with wrong thread succeeded, want error")
	}
	if pend := b.PendingApprovals("cc:t1"); len(pend) != 1 {
		t.Fatalf("PendingApprovals(cc:t1) = %d after wrong-thread resolve, want 1", len(pend))
	}

	// Right thread resolves once; a duplicate call must return an error.
	if err := b.Resolve("cc:t1", reqID, "allow"); err != nil {
		t.Fatalf("Resolve on owning thread failed: %v", err)
	}
	if err := b.Resolve("cc:t1", reqID, "deny"); err == nil {
		t.Fatalf("duplicate Resolve succeeded, want error")
	}
	select {
	case d := <-got:
		if d != "allow" {
			t.Fatalf("decision = %q, want allow", d)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("RequestApproval never returned")
	}
}

func TestCCBackend_RequestApprovalUnblocksOnLifeCtxCancel(t *testing.T) {
	lifeCtx, cancel := context.WithCancel(context.Background())
	b := newCCBackendAt(t.TempDir())
	b.EnableDrive(lifeCtx, newEphemeralHub(), "http://127.0.0.1:0", "tok", "/bin/carlos")

	got := make(chan string, 1)
	go func() {
		got <- b.RequestApproval("cc:t1", "Bash", nil)
	}()
	for i := 0; i < 200; i++ {
		if len(b.PendingApprovals("cc:t1")) == 1 {
			break
		}
		time.Sleep(time.Millisecond)
	}
	cancel()

	select {
	case d := <-got:
		if d != "deny" {
			t.Fatalf("decision on lifeCtx cancel = %q, want deny", d)
		}
	case <-time.After(500 * time.Millisecond):
		t.Fatal("RequestApproval blocked after lifeCtx cancellation")
	}
	if pend := b.PendingApprovals("cc:t1"); len(pend) != 0 {
		t.Fatalf("PendingApprovals = %d after shutdown, want 0", len(pend))
	}
}

func TestCCBackend_ShutdownStopsDriversAndDeniesPending(t *testing.T) {
	orig := newCCCommand
	newCCCommand = func(ctx context.Context, _ ...string) *exec.Cmd {
		return exec.CommandContext(ctx, "/bin/sh", "-c", "exec sleep 30")
	}
	t.Cleanup(func() { newCCCommand = orig })

	b := driveBackend(t)
	summary, err := b.CreateThread(context.Background(), "shutdown test")
	if err != nil {
		t.Fatalf("CreateThread: %v", err)
	}
	if !b.Attached(summary.ID) {
		t.Fatalf("thread %s should be attached", summary.ID)
	}

	b.driveMu.Lock()
	drv := b.drivers[summary.ID]
	b.driveMu.Unlock()

	got := make(chan string, 1)
	go func() {
		got <- b.RequestApproval(summary.ID, "Bash", nil)
	}()
	for i := 0; i < 200; i++ {
		if len(b.PendingApprovals(summary.ID)) == 1 {
			break
		}
		time.Sleep(time.Millisecond)
	}

	b.Shutdown()

	if b.Attached(summary.ID) {
		t.Fatalf("thread %s still attached after Shutdown", summary.ID)
	}
	select {
	case d := <-got:
		if d != "deny" {
			t.Fatalf("decision after Shutdown = %q, want deny", d)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("RequestApproval did not unblock on Shutdown")
	}
	if drv.cmd.ProcessState == nil {
		t.Fatalf("driver subprocess was not reaped on Shutdown")
	}
}

func TestCCBackend_DriverExitReapsDetachesAndDeniesPending(t *testing.T) {
	orig := newCCCommand
	var derivedCtx context.Context
	newCCCommand = func(ctx context.Context, _ ...string) *exec.Cmd {
		derivedCtx = ctx
		// Exit as soon as one line is read from stdin.
		return exec.CommandContext(ctx, "/bin/sh", "-c", "IFS= read -r _")
	}
	t.Cleanup(func() { newCCCommand = orig })

	b := driveBackend(t)
	summary, err := b.CreateThread(context.Background(), "exit test")
	if err != nil {
		t.Fatalf("CreateThread: %v", err)
	}
	b.driveMu.Lock()
	drv := b.drivers[summary.ID]
	b.driveMu.Unlock()

	got := make(chan string, 1)
	go func() {
		got <- b.RequestApproval(summary.ID, "Bash", nil)
	}()
	for i := 0; i < 200; i++ {
		if len(b.PendingApprovals(summary.ID)) == 1 {
			break
		}
		time.Sleep(time.Millisecond)
	}

	// Sending a turn causes the fake subprocess to exit cleanly on its own.
	if _, err := b.Send(context.Background(), summary.ID, "trigger exit"); err != nil {
		t.Fatalf("Send: %v", err)
	}

	// Driver exit callback must reap the process, cancel the derived context,
	// detach the thread, and deny pending approvals.
	deadline := time.Now().Add(2 * time.Second)
	for b.Attached(summary.ID) && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}
	if b.Attached(summary.ID) {
		t.Fatalf("thread %s remained attached after subprocess exit", summary.ID)
	}
	if _, err := b.Send(context.Background(), summary.ID, "after exit"); err == nil {
		t.Fatalf("Send after subprocess exit succeeded, want not-attached error")
	}
	select {
	case d := <-got:
		if d != "deny" {
			t.Fatalf("decision after driver exit = %q, want deny", d)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("pending approval was not denied when driver exited")
	}
	select {
	case <-drv.done:
	case <-time.After(2 * time.Second):
		t.Fatal("driver done channel not closed")
	}
	if drv.cmd.ProcessState == nil {
		t.Fatalf("exited driver subprocess was not reaped by cmd.Wait()")
	}
	if derivedCtx.Err() == nil {
		t.Fatalf("derived driver context leaked (not cancelled) after subprocess self-exit")
	}
}

func TestCCBackend_DriverScannerErrorCancelsLiveProcessAndDetaches(t *testing.T) {
	origCmd := newCCCommand
	origMax := ccMaxScanTokenSize
	ccMaxScanTokenSize = 128
	var derivedCtx context.Context
	newCCCommand = func(ctx context.Context, _ ...string) *exec.Cmd {
		derivedCtx = ctx
		// After reading one turn, emit an oversized line (>128 bytes) to
		// trigger bufio.ErrTooLong, then remain alive so Wait() would block
		// unless readLoop cancels first.
		return exec.CommandContext(ctx, "/bin/sh", "-c", "IFS= read -r _; printf '%0256d\n' 0; exec sleep 30")
	}
	t.Cleanup(func() {
		newCCCommand = origCmd
		ccMaxScanTokenSize = origMax
	})

	b := driveBackend(t)
	summary, err := b.CreateThread(context.Background(), "scanner err test")
	if err != nil {
		t.Fatalf("CreateThread: %v", err)
	}
	b.driveMu.Lock()
	drv := b.drivers[summary.ID]
	b.driveMu.Unlock()
	if drv == nil {
		t.Fatal("expected live driver after CreateThread")
	}

	if _, err := b.Send(context.Background(), summary.ID, "trigger long line"); err != nil {
		t.Fatalf("Send: %v", err)
	}

	select {
	case <-drv.done:
	case <-time.After(2 * time.Second):
		drv.stop()
		t.Fatal("readLoop blocked in Wait() after bufio.ErrTooLong on a live child")
	}
	if drv.cmd.ProcessState == nil {
		t.Fatalf("subprocess was not reaped after scanner error")
	}
	if derivedCtx.Err() == nil {
		t.Fatalf("derived driver context was not cancelled after scanner error")
	}
	deadline := time.Now().Add(2 * time.Second)
	for b.Attached(summary.ID) && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}
	if b.Attached(summary.ID) {
		t.Fatalf("thread %s remained attached after scanner error", summary.ID)
	}
}

func TestCCBackend_ObserveOnlyShutdownIsNoOp(t *testing.T) {
	b := newCCBackendAt(t.TempDir())
	b.Shutdown()
	if b.Attached("cc:x") {
		t.Fatal("observe-only backend must remain unattached after Shutdown")
	}
}

func TestCCBackend_AttachLifecycleAndIdempotent(t *testing.T) {
	orig := newCCCommand
	var derivedCtx context.Context
	newCCCommand = func(ctx context.Context, _ ...string) *exec.Cmd {
		derivedCtx = ctx
		return exec.CommandContext(ctx, "/bin/sh", "-c", "IFS= read -r _")
	}
	t.Cleanup(func() { newCCCommand = orig })

	workDir := t.TempDir()
	fixture := fmt.Sprintf(`{"type":"user","timestamp":"2026-06-13T10:00:00.000Z","cwd":%q,"message":{"role":"user","content":"hello"}}`, workDir)
	root, id := writeCCSession(t, "attach-uuid-1", fixture)

	b := newCCBackendAt(root)
	b.EnableDrive(context.Background(), newEphemeralHub(), "http://127.0.0.1:0", "tok", "/bin/carlos")

	if err := b.Attach(context.Background(), "cc:nonexistent-session"); err == nil {
		t.Fatal("Attach on missing session succeeded, want error")
	}

	if err := b.Attach(context.Background(), id); err != nil {
		t.Fatalf("Attach: %v", err)
	}
	if !b.Attached(id) {
		t.Fatalf("thread %s not attached after Attach", id)
	}
	// Idempotent attach returns nil without spawning a duplicate driver.
	if err := b.Attach(context.Background(), id); err != nil {
		t.Fatalf("second Attach: %v", err)
	}

	// Trigger subprocess exit so the Attach onExit callback detaches it.
	if _, err := b.Send(context.Background(), id, "quit"); err != nil {
		t.Fatalf("Send: %v", err)
	}
	deadline := time.Now().Add(2 * time.Second)
	for b.Attached(id) && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}
	if b.Attached(id) {
		t.Fatalf("thread %s remained attached after driver exit", id)
	}
	if derivedCtx == nil || derivedCtx.Err() == nil {
		t.Fatalf("derived driver context was not cancelled on exit")
	}
}

func TestCCBackend_AttachAndCreateThreadImmediateExit(t *testing.T) {
	orig := newCCCommand
	t.Cleanup(func() { newCCCommand = orig })

	workDir := t.TempDir()
	fixture := fmt.Sprintf(`{"type":"user","timestamp":"2026-06-13T10:00:00.000Z","cwd":%q,"message":{"role":"user","content":"hello"}}`, workDir)
	root, id := writeCCSession(t, "attach-imm-exit", fixture)

	b := newCCBackendAt(root)
	b.EnableDrive(context.Background(), newEphemeralHub(), "http://127.0.0.1:0", "tok", "/bin/carlos")

	// Start-failure path (nonexistent binary) in both Attach and CreateThread.
	newCCCommand = func(ctx context.Context, _ ...string) *exec.Cmd {
		return exec.CommandContext(ctx, "/nonexistent-carlos-cc-binary")
	}
	if err := b.Attach(context.Background(), id); err == nil {
		t.Fatal("Attach with failing start succeeded, want error")
	}
	if _, err := b.CreateThread(context.Background(), "fail start"); err == nil {
		t.Fatal("CreateThread with failing start succeeded, want error")
	}

	// Gate b.driveMu across startCCDriver so the child exits and closes
	// drv.done before Attach / CreateThread checks select { case <-drv.done: }.
	gateImmediateExit := func() {
		newCCCommand = func(ctx context.Context, _ ...string) *exec.Cmd {
			b.driveMu.Lock()
			go func() {
				<-ctx.Done()
				// readLoop calls d.cancel() right before close(d.done).
				time.Sleep(10 * time.Millisecond)
				b.driveMu.Unlock()
			}()
			return exec.CommandContext(ctx, "/bin/sh", "-c", "exit 0")
		}
	}

	gateImmediateExit()
	pendingAttach := make(chan string, 1)
	go func() {
		pendingAttach <- b.RequestApproval(id, "Bash", nil)
	}()
	for i := 0; i < 200 && len(b.PendingApprovals(id)) == 0; i++ {
		time.Sleep(time.Millisecond)
	}
	if err := b.Attach(context.Background(), id); err == nil || !strings.Contains(err.Error(), "exited immediately") {
		t.Fatalf("Attach immediate exit err = %v, want exited immediately", err)
	}
	if b.Attached(id) {
		t.Fatalf("thread %s must not be attached after immediate exit", id)
	}
	select {
	case d := <-pendingAttach:
		if d != "deny" {
			t.Fatalf("pending approval on immediate Attach exit = %q, want deny", d)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("pending approval did not unblock after immediate Attach exit")
	}

	gateImmediateExit()
	if _, err := b.CreateThread(context.Background(), "imm exit"); err == nil || !strings.Contains(err.Error(), "exited immediately") {
		t.Fatalf("CreateThread immediate exit err = %v, want exited immediately", err)
	}
	b.driveMu.Lock()
	createdLen := len(b.created)
	driversLen := len(b.drivers)
	b.driveMu.Unlock()
	if createdLen != 0 || driversLen != 0 {
		t.Fatalf("stale state left after CreateThread immediate exit: created=%d drivers=%d", createdLen, driversLen)
	}
}
