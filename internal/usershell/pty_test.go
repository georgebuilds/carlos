package usershell

import (
	"bytes"
	"context"
	"io"
	"os"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"
)

func TestRingBuffer_AppendsBelowCap(t *testing.T) {
	rb := NewRingBuffer(16)
	n, err := rb.Write([]byte("hello"))
	if err != nil || n != 5 {
		t.Fatalf("Write: n=%d err=%v", n, err)
	}
	if string(rb.Snapshot()) != "hello" {
		t.Errorf("snapshot: %q", string(rb.Snapshot()))
	}
	if rb.Len() != 5 {
		t.Errorf("Len: %d", rb.Len())
	}
}

func TestRingBuffer_OverflowDropsOldest(t *testing.T) {
	rb := NewRingBuffer(8)
	_, _ = rb.Write([]byte("12345"))
	_, _ = rb.Write([]byte("67890"))
	got := rb.Snapshot()
	if len(got) != 8 {
		t.Errorf("len after overflow: want 8, got %d", len(got))
	}
	if string(got) != "34567890" {
		t.Errorf("oldest should drop: got %q", string(got))
	}
}

func TestRingBuffer_HugeSingleWriteKeepsTail(t *testing.T) {
	rb := NewRingBuffer(8)
	huge := []byte(strings.Repeat("a", 100))
	huge = append(huge, []byte("TAIL1234")...)
	_, _ = rb.Write(huge)
	if got := string(rb.Snapshot()); got != "TAIL1234" {
		t.Errorf("huge write tail: got %q", got)
	}
}

func TestRingBuffer_DefaultCap(t *testing.T) {
	rb := NewRingBuffer(0)
	if rb.Cap() != 64*1024 {
		t.Errorf("default cap: got %d", rb.Cap())
	}
	rb = NewRingBuffer(-5)
	if rb.Cap() != 64*1024 {
		t.Errorf("negative cap should normalize to default: got %d", rb.Cap())
	}
}

func TestRingBuffer_EmptyWrite(t *testing.T) {
	rb := NewRingBuffer(8)
	n, err := rb.Write(nil)
	if n != 0 || err != nil {
		t.Errorf("empty write: n=%d err=%v", n, err)
	}
}

func TestRingBuffer_ConcurrentWritesSafe(t *testing.T) {
	rb := NewRingBuffer(1024)
	done := make(chan struct{})
	go func() {
		for i := 0; i < 1000; i++ {
			_, _ = rb.Write([]byte("a"))
		}
		close(done)
	}()
	for i := 0; i < 1000; i++ {
		_ = rb.Snapshot()
	}
	<-done
	// Buffer should be full of 'a' bytes; final length capped at 1024.
	got := rb.Snapshot()
	if len(got) > 1024 {
		t.Errorf("len after concurrent: %d (> 1024)", len(got))
	}
	if !bytes.Equal(got, bytes.Repeat([]byte("a"), len(got))) {
		t.Errorf("concurrent writes left non-'a' bytes in buffer")
	}
}

// TestPTYRunner_Smoke is a real-shell smoke test. Skipped when $SHELL
// isn't available or when running in a CI environment without a tty.
// Verifies the production runner can actually spawn, capture output,
// and exit cleanly.
func TestPTYRunner_Smoke(t *testing.T) {
	if testing.Short() {
		t.Skip("smoke: -short")
	}
	if _, err := os.Stat(shellPicker()); err != nil {
		t.Skipf("smoke: shell %s unavailable: %v", shellPicker(), err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	reader, wait, _, err := ptyRunner{}.Start(ctx, "echo hello-from-pty", "")
	if err != nil {
		t.Fatalf("Start: %v", err)
	}
	defer closeIfCloser(reader)
	buf := make([]byte, 4096)
	out := []byte{}
	for {
		n, err := reader.Read(buf)
		if n > 0 {
			out = append(out, buf[:n]...)
		}
		if err != nil {
			break
		}
	}
	exit, werr := wait()
	if werr != nil {
		t.Fatalf("wait: %v", werr)
	}
	if exit != 0 {
		t.Errorf("exit: want 0 got %d", exit)
	}
	if !strings.Contains(string(out), "hello-from-pty") {
		t.Errorf("output missing expected marker: %q", string(out))
	}
}

// TestPTYRunner_Cancel verifies SIGTERM→SIGKILL on cancel actually
// reaps a long-running process. Uses sleep — should die within the
// killGrace window plus tolerance.
func TestPTYRunner_Cancel(t *testing.T) {
	if testing.Short() {
		t.Skip("cancel: -short")
	}
	if _, err := os.Stat(shellPicker()); err != nil {
		t.Skipf("cancel: shell %s unavailable: %v", shellPicker(), err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	reader, wait, kill, err := ptyRunner{}.Start(ctx, "sleep 30", "")
	if err != nil {
		t.Fatalf("Start: %v", err)
	}
	defer closeIfCloser(reader)
	go func() {
		time.Sleep(50 * time.Millisecond)
		cancel()
	}()
	done := make(chan int, 1)
	go func() {
		ec, _ := wait()
		done <- ec
	}()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		kill()
		t.Fatal("process did not die after cancel within 2s")
	}
}

// TestPTYRunner_OrphanedCallerDoesNotLeak exercises the defensive
// cleanup path: an "orphaned" caller invokes kill, lets ctx fire,
// then later calls wait. Pre-fix, the ctx-watcher only ran doKill
// while wait() did cmd.Wait + tty.Close — if both ran (kill + cancel
// + late wait), tty.Close ran from inside wait() while cmd was
// already dead, no double-close concern; but the ordering was racy:
// the watcher exited on ctx.Done having done nothing about the cmd,
// and the only path to reap cmd / close tty was through wait().
//
// Post-fix:
//
//   - doWait is wrapped in sync.Once so the watcher's pre-emptive
//     cmd.Wait races safely with the caller's wait()
//   - closeTTY is wrapped in sync.Once so the two paths don't
//     double-close (which would log a "pty close" warning)
//
// The directly observable post-condition we assert: an interleaved
// orphaned-caller pattern (kill → cancel → late wait) does NOT
// emit any "pty close" warnings into the package errLog. Pre-fix,
// the only close was in wait() so this was already true; post-fix,
// the sync.Once means the ctx-watcher's defensive close + wait()'s
// close don't both run. Either way the warning surface stays
// silent, but we exercise the code path under -race to flush out
// data races on cmd / tty / sync internals.
func TestPTYRunner_OrphanedCallerDoesNotLeak(t *testing.T) {
	if testing.Short() {
		t.Skip("orphaned-caller: -short")
	}
	if _, err := os.Stat(shellPicker()); err != nil {
		t.Skipf("orphaned-caller: shell %s unavailable: %v", shellPicker(), err)
	}

	buf, restore := captureErrLog(t)
	defer restore()

	// Warm up so caches / one-time init land before baseline.
	{
		ctx, cancel := context.WithCancel(context.Background())
		r, w, k, err := ptyRunner{}.Start(ctx, "true", "")
		if err != nil {
			t.Fatalf("warmup Start: %v", err)
		}
		_, _ = w()
		closeIfCloser(r)
		k()
		cancel()
		time.Sleep(20 * time.Millisecond)
	}

	runtime.GC()
	time.Sleep(50 * time.Millisecond)
	baseline := runtime.NumGoroutine()

	const iterations = 5
	for i := range iterations {
		ctx, cancel := context.WithCancel(context.Background())
		reader, wait, kill, err := ptyRunner{}.Start(ctx, "sleep 30", "")
		if err != nil {
			cancel()
			t.Fatalf("iteration %d: Start: %v", i, err)
		}

		// Orphaned-caller pattern: caller invokes kill, ctx
		// fires (triggers defensive cleanup post-fix), then a
		// late wait() arrives. sync.Once must make the close
		// path single-shot OR the second close attempt will
		// emit a "pty close ... bad file descriptor" warning.
		kill()
		cancel()

		// Reader drains in parallel — the slave fd closes when
		// the subprocess dies (SIGKILL'd), so reads return EIO.
		readDone := make(chan struct{})
		go func() {
			_, _ = io.Copy(io.Discard, reader)
			close(readDone)
		}()

		// Give the ctx-watcher its cleanup window so its
		// defensive doKill→doWait→closeTTY can race with the
		// late wait() below. This is the interleaving sync.Once
		// guards: without it, both paths would tty.Close → the
		// second close logs a warning.
		time.Sleep(killGrace + 100*time.Millisecond)

		// Late wait() — must not hang.
		waitReturned := make(chan struct{})
		go func() {
			_, _ = wait()
			close(waitReturned)
		}()
		select {
		case <-waitReturned:
		case <-time.After(3 * time.Second):
			t.Fatalf("iteration %d: late wait() hung after ctx-driven cleanup", i)
		}

		<-readDone
		closeIfCloser(reader)
	}

	// Assert no "pty close" warnings landed. Pre-fix this also
	// passes (only one close site), but post-fix without
	// sync.Once we'd see N warnings here from the second close.
	out := buf.String()
	if strings.Contains(out, "pty close") {
		t.Errorf("unexpected pty close warning(s) emitted — sync.Once on tty.Close is not holding:\n%s", out)
	}

	runtime.GC()
	time.Sleep(100 * time.Millisecond)
	after := runtime.NumGoroutine()
	if delta := after - baseline; delta > iterations*2 {
		t.Errorf("goroutine count grew unexpectedly: baseline=%d after=%d delta=%d",
			baseline, after, delta)
	}
}

func TestPickShell_RespectsEnv(t *testing.T) {
	t.Setenv("SHELL", "/usr/local/bin/whatever")
	if got := pickShell(); got != "/usr/local/bin/whatever" {
		t.Errorf("pickShell: got %q", got)
	}
}

func TestPickShell_FallbackWhenUnset(t *testing.T) {
	t.Setenv("SHELL", "")
	got := pickShell()
	if got == "" {
		t.Error("pickShell with empty SHELL should fall back")
	}
}

// TestPTYRunner_WaitBeforeReadPreservesBufferedOutput pins the regression
// where wait() closed the PTY master fd immediately after cmd.Wait()
// returned, racing with Manager.runJob's reader goroutine and silently
// dropping fast command output. Waiting first and reading second forces the
// exact losing interleaving deterministically.
func TestPTYRunner_WaitBeforeReadPreservesBufferedOutput(t *testing.T) {
	if testing.Short() {
		t.Skip("pty: -short")
	}
	if _, err := os.Stat(shellPicker()); err != nil {
		t.Skipf("pty: shell %s unavailable: %v", shellPicker(), err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	reader, wait, _, err := ptyRunner{}.Start(ctx, "echo hello-after-wait", "")
	if err != nil {
		t.Fatalf("Start: %v", err)
	}
	defer closeIfCloser(reader)

	// Reap the subprocess BEFORE reading a single byte from the PTY.
	exit, werr := wait()
	if werr != nil {
		t.Fatalf("wait: %v", werr)
	}
	if exit != 0 {
		t.Fatalf("exit: want 0 got %d", exit)
	}

	var out bytes.Buffer
	buf := make([]byte, 4096)
	for {
		n, rerr := reader.Read(buf)
		if n > 0 {
			out.Write(buf[:n])
		}
		if rerr != nil {
			break
		}
	}
	if !strings.Contains(out.String(), "hello-after-wait") {
		t.Fatalf("output missing expected marker after wait-before-read: %q", out.String())
	}
}

// hangingReaderRunner simulates a subprocess whose direct child exits while
// a detached grandchild keeps the PTY slave fd open, so Read stays blocked
// until Close is called.
type hangingReaderRunner struct {
	initial string
	closed  chan struct{}
}

func closeIfCloser(r io.Reader) {
	if c, ok := r.(io.Closer); ok {
		_ = c.Close()
	}
}

func (r *hangingReaderRunner) Start(ctx context.Context, command, cwd string) (io.Reader, func() (int, error), func(), error) {
	pr, pw := io.Pipe()
	wrote := make(chan struct{})
	go func() {
		if r.initial != "" {
			_, _ = pw.Write([]byte(r.initial))
		}
		close(wrote)
		// Keep pw open until the reader closes pr (simulating a detached
		// grandchild holding the PTY slave fd open).
	}()
	rc := &trackingReadCloser{
		ReadCloser: pr,
		onClose: func() {
			_ = pw.Close()
			select {
			case <-r.closed:
			default:
				close(r.closed)
			}
		},
	}
	wait := func() (int, error) {
		select {
		case <-wrote:
		case <-ctx.Done():
		}
		return 0, nil
	}
	kill := func() {}
	return rc, wait, kill, nil
}

type trackingReadCloser struct {
	io.ReadCloser
	once    sync.Once
	onClose func()
}

func (t *trackingReadCloser) Close() error {
	t.once.Do(func() {
		if t.onClose != nil {
			t.onClose()
		}
	})
	return t.ReadCloser.Close()
}

// TestManager_DrainReaderUnblocksHangingStream verifies that when a child
// exits while its stream never hits EOF (e.g. a detached grandchild still
// holds the PTY slave fd), Manager.runJob closes the reader after
// drainGrace, preserves the already-read output, and transitions to Done.
func TestManager_DrainReaderUnblocksHangingStream(t *testing.T) {
	hr := &hangingReaderRunner{
		initial: "partial-output\n",
		closed:  make(chan struct{}),
	}
	m := New(Options{Runner: hr})
	m.drainGrace = 40 * time.Millisecond
	defer m.Close()

	job, err := m.Submit(context.Background(), "echo partial; sleep 30 &", Background)
	if err != nil {
		t.Fatalf("Submit: %v", err)
	}
	if err := waitForState(t, m, job.ID, StateDone, 2*time.Second); err != nil {
		t.Fatalf("job hung with open stream: %v", err)
	}
	select {
	case <-hr.closed:
	case <-time.After(time.Second):
		t.Fatal("expected reader to be closed after drainGrace")
	}
	if got := string(m.Output(job.ID)); !strings.Contains(got, "partial-output") {
		t.Errorf("output missing initial bytes: %q", got)
	}
}

// delayedEOFRunner emits its output AFTER wait() returns, then closes the
// stream cleanly. Exercises drainReader's non-timeout drain path
// deterministically without relying on OS PTY scheduling.
type delayedEOFRunner struct {
	output string
	delay  time.Duration
}

func (r *delayedEOFRunner) Start(ctx context.Context, command, cwd string) (io.Reader, func() (int, error), func(), error) {
	pr, pw := io.Pipe()
	waited := make(chan struct{})
	go func() {
		defer pw.Close()
		select {
		case <-waited:
		case <-ctx.Done():
			return
		}
		time.Sleep(r.delay)
		_, _ = pw.Write([]byte(r.output))
	}()
	wait := func() (int, error) {
		close(waited)
		return 0, nil
	}
	return pr, wait, func() { _ = pw.Close() }, nil
}

// TestManager_DrainReaderWaitsForTrailingOutput verifies that Manager.runJob
// waits for the reader goroutine to finish draining trailing output after
// wait() returns rather than closing the reader prematurely.
func TestManager_DrainReaderWaitsForTrailingOutput(t *testing.T) {
	dr := &delayedEOFRunner{
		output: "trailing-output\n",
		delay:  15 * time.Millisecond,
	}
	m := New(Options{Runner: dr})
	m.drainGrace = 500 * time.Millisecond
	defer m.Close()

	job, err := m.Submit(context.Background(), "echo trailing", Background)
	if err != nil {
		t.Fatalf("Submit: %v", err)
	}
	if err := waitForState(t, m, job.ID, StateDone, 2*time.Second); err != nil {
		t.Fatalf("job did not complete: %v", err)
	}
	if got := string(m.Output(job.ID)); got != "trailing-output\n" {
		t.Errorf("captured output: want %q got %q", "trailing-output\n", got)
	}
}

// TestPTYReader_CloseLogsWarningWhenMasterAlreadyClosed verifies that
// closeTTY logs via warnf when tty.Close fails (for example, if the master fd
// was already closed before closeTTY runs).
func TestPTYReader_CloseLogsWarningWhenMasterAlreadyClosed(t *testing.T) {
	if _, err := os.Stat(shellPicker()); err != nil {
		t.Skipf("shell %s unavailable: %v", shellPicker(), err)
	}
	var buf bytes.Buffer
	var mu sync.Mutex
	prev := SetErrLog(&syncWriter{mu: &mu, buf: &buf})
	t.Cleanup(func() { SetErrLog(prev) })

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	reader, wait, _, err := ptyRunner{}.Start(ctx, "true", "")
	if err != nil {
		t.Fatalf("Start: %v", err)
	}
	if _, err := wait(); err != nil {
		t.Fatalf("wait: %v", err)
	}
	pr, ok := reader.(*ptyReader)
	if !ok {
		t.Fatalf("reader type = %T, want *ptyReader", reader)
	}
	// Close the underlying fd directly so closeTTY observes an error on Close.
	if err := pr.tty.Close(); err != nil {
		t.Fatalf("direct tty close: %v", err)
	}
	if err := pr.Close(); err != nil {
		t.Fatalf("ptyReader.Close: %v", err)
	}

	mu.Lock()
	logged := buf.String()
	mu.Unlock()
	if !strings.Contains(logged, "pty close (pid") {
		t.Errorf("expected pty close warning in log, got %q", logged)
	}
}

type syncWriter struct {
	mu  *sync.Mutex
	buf *bytes.Buffer
}

func (w *syncWriter) Write(p []byte) (int, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.buf.Write(p)
}
