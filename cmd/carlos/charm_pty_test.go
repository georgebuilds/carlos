package main

import (
	"bytes"
	"context"
	"fmt"
	"image"
	"image/png"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"charm.land/cvt"
	"github.com/creack/pty"

	"github.com/georgebuilds/carlos/internal/agent"
	"github.com/georgebuilds/carlos/internal/config"
)

func TestCharmV2PTY(t *testing.T) {
	if testing.Short() {
		t.Skip("requires building and running the CLI in a PTY")
	}
	bin := filepath.Join(t.TempDir(), "carlos")
	if out, err := exec.Command("go", "build", "-buildvcs=false", "-o", bin, ".").CombinedOutput(); err != nil {
		t.Fatalf("build carlos: %v\n%s", err, out)
	}

	t.Run("chat and hosted manage", func(t *testing.T) {
		home := terminalTestHome(t)
		term := launchTerminal(t, bin, home, nil)
		term.expectOutput("\x1b[?1049h")
		term.expectOutput("\x1b[?1002h")
		term.expect("Hey Terminal Tester")
		term.send("\x1bm")
		term.expectOutput("\x1b[?1002l")
		term.send("\x1bm")
		term.expectOutput("\x1b[?1002h")

		term.send("/agents\r")
		term.expect("sort:")
		term.send("/")
		term.expect("fuzzy: intent")
		term.paste("unmatched café")
		term.expectCount("unmatched café", 2)
		term.send("\r")
		term.expectCount("unmatched café", 1)
		term.send("q")
		term.expect("Hey Terminal Tester")

		term.resize(55, 12)
		term.expect("55x12")
		term.resize(120, 36)
		term.expect("Hey Terminal Tester")
		term.send("hello ")
		term.paste("café\nsecond line")
		term.expect("hello café")
		term.expect("second line")
		term.send("\x03")
		term.expectOutput("\x1b[?1049l")
		term.exit()
	})

	t.Run("resume filter and mouse wheel", func(t *testing.T) {
		home := terminalTestHome(t)
		log, err := agent.OpenStateDB(filepath.Join(home, ".carlos", "state.db"))
		if err != nil {
			t.Fatal(err)
		}
		const first = "01HY0000000000000000000001"
		const second = "01HY0000000000000000000002"
		seedCmdAgent(t, log, first, "", first, staleHB())
		seedCmdAgent(t, log, second, "", second, staleHB())
		seedCmdUserMsg(t, log, first, "other session")
		for i := range 30 {
			seedCmdUserMsg(t, log, second, fmt.Sprintf("café timeline entry %02d", i))
		}
		if err := log.Close(); err != nil {
			t.Fatal(err)
		}

		term := launchTerminal(t, bin, home, nil, "--resume")
		term.expect("pick one to continue")
		term.send("/")
		term.expect("filter:")
		term.paste("no such session")
		term.expect("no matches")
		term.send(strings.Repeat("\x7f", len("no such session")))
		term.paste("café")
		term.expect("30 msgs")
		term.expectMissing("other session")
		term.send("\r")
		term.expect("café timeline entry 29")
		term.send(strings.Repeat("\x1b[<64;20;10M", 30))
		term.expect("café timeline entry 00")
		term.send("\x03")
		term.exit()
	})

	t.Run("clipboard text and unavailable clipboard", func(t *testing.T) {
		if runtime.GOOS != "linux" {
			t.Skip("clipboard fixture exercises the Linux xclip backend")
		}
		home := terminalTestHome(t)
		fixture := t.TempDir()
		xclip := filepath.Join(fixture, "xclip")
		env := []string{"PATH=" + fixture}
		display := os.Getenv("CARLOS_TEST_X11_DISPLAY")
		if display != "" {
			var err error
			xclip, err = exec.LookPath("xclip")
			if err != nil {
				t.Fatal(err)
			}
			seedX11Clipboard(t, xclip, display, "UTF8_STRING", strings.NewReader("clipboard café"))
			env = []string{"PATH=" + filepath.Dir(xclip), "DISPLAY=" + display}
		} else {
			if err := os.WriteFile(xclip, []byte("#!/bin/sh\nprintf 'clipboard café'\n"), 0o700); err != nil {
				t.Fatal(err)
			}
		}

		term := launchTerminal(t, bin, home, env)
		term.expect("Hey Terminal Tester")
		term.send("\x16")
		term.expect("clipboard café")
		term.send("\x03")
		term.exit()

		if display != "" {
			var contents bytes.Buffer
			if err := png.Encode(&contents, image.NewRGBA(image.Rect(0, 0, 2, 3))); err != nil {
				t.Fatal(err)
			}
			seedX11Clipboard(t, xclip, display, "image/png", &contents)
			term = launchTerminal(t, bin, home, env)
			term.expect("Hey Terminal Tester")
			term.send("\x16")
			term.expect("▣ image (2×3 png")
			term.send("\x03")
			term.exit()
		}

		term = launchTerminal(t, bin, home, []string{"PATH=" + t.TempDir()})
		term.expect("Hey Terminal Tester")
		term.send("\x16")
		term.expect("Clipboard text is unavailable")
		term.send("still editable")
		term.expect("still editable")
		term.send("\x03")
		term.exit()
	})
}

func seedX11Clipboard(t *testing.T, xclip, display, target string, data io.Reader) {
	t.Helper()
	cmd := exec.Command(xclip, "-in", "-selection", "clipboard", "-target", target)
	cmd.Env = append(os.Environ(), "DISPLAY="+display)
	cmd.Stdin = data
	if err := cmd.Run(); err != nil {
		t.Fatalf("seed X11 clipboard (%s): %v", target, err)
	}
}

func terminalTestHome(t *testing.T) string {
	t.Helper()
	home := t.TempDir()
	cfg := &config.Config{
		UserName:        "Terminal Tester",
		DefaultProvider: "anthropic",
		Providers: map[string]config.ProviderConfig{
			"anthropic": {APIKey: "terminal-test-key", DefaultModel: "terminal-test-model"},
		},
	}
	if err := config.Save(filepath.Join(home, ".carlos", "config.yaml"), cfg); err != nil {
		t.Fatal(err)
	}
	return home
}

type testTerminal struct {
	t       *testing.T
	file    *os.File
	chunks  chan string
	done    chan error
	pending string
	screen  *cvt.Emulator
}

func launchTerminal(t *testing.T, bin, home string, env []string, args ...string) *testTerminal {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
	t.Cleanup(cancel)
	cmd := exec.CommandContext(ctx, bin, args...)
	cmd.Dir = home
	cmd.Env = append([]string{
		"HOME=" + home,
		"TERM=xterm-256color",
		"NO_COLOR=1",
		"PREFERS_REDUCED_MOTION=1",
		"PATH=/usr/bin:/bin",
	}, env...)
	f, err := pty.StartWithSize(cmd, &pty.Winsize{Cols: 120, Rows: 36})
	if err != nil {
		t.Skipf("pty unavailable: %v", err)
	}
	term := &testTerminal{
		t: t, file: f, chunks: make(chan string, 32), done: make(chan error, 1), screen: cvt.NewEmulator(120, 36),
	}
	// Respond to the program's terminal capability queries as a terminal would.
	go func() { _, _ = io.Copy(f, term.screen) }()
	go func() {
		defer close(term.chunks)
		buf := make([]byte, 4096)
		for {
			n, err := f.Read(buf)
			if n != 0 {
				select {
				case term.chunks <- string(buf[:n]):
				case <-ctx.Done():
					return
				}
			}
			if err != nil {
				return
			}
		}
	}()
	go func() { term.done <- cmd.Wait(); close(term.done) }()
	t.Cleanup(func() {
		cancel()
		_ = f.Close()
		_ = term.screen.Close()
		<-term.done
	})
	return term
}

func (term *testTerminal) expect(want string) {
	term.t.Helper()
	term.waitFor(fmt.Sprintf("screen containing %q", want), func() bool {
		return strings.Contains(term.screen.String(), want)
	})
}

func (term *testTerminal) expectMissing(text string) {
	term.t.Helper()
	term.expectCount(text, 0)
}

func (term *testTerminal) expectCount(text string, want int) {
	term.t.Helper()
	term.waitFor(fmt.Sprintf("%d screen occurrences of %q", want, text), func() bool {
		return strings.Count(term.screen.String(), text) == want
	})
}

func (term *testTerminal) expectOutput(want string) {
	term.t.Helper()
	term.waitFor(fmt.Sprintf("terminal sequence %q", want), func() bool {
		_, after, found := strings.Cut(term.pending, want)
		if found {
			term.pending = after
		}
		return found
	})
}

func (term *testTerminal) waitFor(want string, found func() bool) {
	term.t.Helper()
	timeout := time.NewTimer(20 * time.Second)
	defer timeout.Stop()
	for !found() {
		select {
		case out, ok := <-term.chunks:
			if !ok {
				term.t.Fatalf("terminal exited before %s\n%s", want, term.screen.String())
			}
			_, _ = term.screen.WriteString(out)
			term.pending += out
		case <-timeout.C:
			term.t.Fatalf("waiting for %s\n%s\nlast terminal output %q", want, term.screen.String(), term.pending[max(0, len(term.pending)-1200):])
		}
	}
}

func (term *testTerminal) send(text string) {
	term.t.Helper()
	if _, err := term.file.WriteString(text); err != nil {
		term.t.Fatalf("send terminal input: %v", err)
	}
}

func (term *testTerminal) paste(text string) {
	term.t.Helper()
	term.send("\x1b[200~" + text + "\x1b[201~")
}

func (term *testTerminal) resize(cols, rows uint16) {
	term.t.Helper()
	term.screen.Resize(int(cols), int(rows))
	if err := pty.Setsize(term.file, &pty.Winsize{Cols: cols, Rows: rows}); err != nil {
		term.t.Fatalf("resize terminal: %v", err)
	}
}

func (term *testTerminal) exit() {
	term.t.Helper()
	select {
	case err := <-term.done:
		if err != nil {
			term.t.Fatalf("carlos exited: %v", err)
		}
	case <-time.After(10 * time.Second):
		term.t.Fatal("carlos did not exit")
	}
}
