package chat

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	tea "github.com/charmbracelet/bubbletea"

	"github.com/georgebuilds/carlos/internal/workspace"
)

func newTrustModelInDir(t *testing.T, dir string) *Model {
	t.Helper()
	pol := workspace.NewPolicy(
		workspace.NewStore(filepath.Join(t.TempDir(), "trusted.json")),
		dir,
	)
	m := newFramedModel(t, FrameUI{})
	WithWorkspacePolicy(pol)(m)
	return m
}

func TestShouldOfferFirstTrustPrompt_GitDirTriggers(t *testing.T) {
	dir := t.TempDir()
	if err := os.Mkdir(filepath.Join(dir, ".git"), 0o755); err != nil {
		t.Fatal(err)
	}
	m := newTrustModelInDir(t, dir)
	if !m.shouldOfferFirstTrustPrompt() {
		t.Error("git dir should trigger the prompt")
	}
}

func TestShouldOfferFirstTrustPrompt_GoModTriggers(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "go.mod"), []byte("module x"), 0o600); err != nil {
		t.Fatal(err)
	}
	m := newTrustModelInDir(t, dir)
	if !m.shouldOfferFirstTrustPrompt() {
		t.Error("go.mod should trigger the prompt")
	}
}

func TestShouldOfferFirstTrustPrompt_PlainDirSilent(t *testing.T) {
	m := newTrustModelInDir(t, t.TempDir())
	if m.shouldOfferFirstTrustPrompt() {
		t.Error("plain dir should not trigger the prompt")
	}
}

func TestShouldOfferFirstTrustPrompt_TrustedDirSilent(t *testing.T) {
	dir := t.TempDir()
	if err := os.Mkdir(filepath.Join(dir, ".git"), 0o755); err != nil {
		t.Fatal(err)
	}
	m := newTrustModelInDir(t, dir)
	m.workspace.SetTrusted(true)
	if m.shouldOfferFirstTrustPrompt() {
		t.Error("trusted dir should not re-trigger the prompt")
	}
}

func TestShouldOfferFirstTrustPrompt_NilWorkspaceSilent(t *testing.T) {
	m := newFramedModel(t, FrameUI{})
	if m.shouldOfferFirstTrustPrompt() {
		t.Error("nil workspace should not trigger the prompt")
	}
}

func TestHandleFirstTrustKey_YTrustsAndDismisses(t *testing.T) {
	dir := t.TempDir()
	if err := os.Mkdir(filepath.Join(dir, ".git"), 0o755); err != nil {
		t.Fatal(err)
	}
	m := newTrustModelInDir(t, dir)
	m.initFirstTrustPrompt()
	if !m.firstTrustOv.active {
		t.Fatal("prompt should be open before key")
	}
	cmd, consumed := m.firstTrustOv.HandleKey(m, tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune{'y'}})
	if !consumed {
		t.Error("y should be consumed")
	}
	if m.firstTrustOv.active {
		t.Error("y should close the prompt")
	}
	if !m.firstTrustOv.dismissed {
		t.Error("y should mark dismissed for the session")
	}
	if cmd == nil {
		t.Error("y should return the trustSlashEnable command")
	}
}

func TestHandleFirstTrustKey_NDismissesWithoutTrusting(t *testing.T) {
	dir := t.TempDir()
	if err := os.Mkdir(filepath.Join(dir, ".git"), 0o755); err != nil {
		t.Fatal(err)
	}
	m := newTrustModelInDir(t, dir)
	m.initFirstTrustPrompt()
	if _, consumed := m.firstTrustOv.HandleKey(m, tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune{'n'}}); !consumed {
		t.Error("n should be consumed")
	}
	if m.workspace.IsTrusted() {
		t.Error("n should not flip the trust flag")
	}
	if !m.firstTrustOv.dismissed {
		t.Error("n should mark dismissed")
	}
}

func TestHandleFirstTrustKey_EscDismisses(t *testing.T) {
	dir := t.TempDir()
	if err := os.Mkdir(filepath.Join(dir, ".git"), 0o755); err != nil {
		t.Fatal(err)
	}
	m := newTrustModelInDir(t, dir)
	m.initFirstTrustPrompt()
	if _, consumed := m.firstTrustOv.HandleKey(m, tea.KeyMsg{Type: tea.KeyEsc}); !consumed {
		t.Error("esc should be consumed")
	}
	if !m.firstTrustOv.dismissed {
		t.Error("esc should mark dismissed")
	}
}

func TestHandleFirstTrustKey_UnrelatedKeyPassesThrough(t *testing.T) {
	dir := t.TempDir()
	if err := os.Mkdir(filepath.Join(dir, ".git"), 0o755); err != nil {
		t.Fatal(err)
	}
	m := newTrustModelInDir(t, dir)
	m.initFirstTrustPrompt()
	if _, consumed := m.firstTrustOv.HandleKey(m, tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune{'a'}}); consumed {
		t.Error("unrelated key should not be consumed")
	}
	if !m.firstTrustOv.active {
		t.Error("unrelated key should leave the prompt open")
	}
}

func TestRenderFirstTrustPrompt_ContainsExpectedCopy(t *testing.T) {
	out := renderFirstTrustPrompt("/Users/george/Code/carlos", 80)
	for _, want := range []string{"trust this workspace", "/Users/george/Code/carlos", "y", "n", "esc"} {
		if !strings.Contains(out, want) {
			t.Errorf("missing %q in:\n%s", want, out)
		}
	}
}
