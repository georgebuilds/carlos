package notes

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/georgebuilds/knopher/okf"
)

func TestRunMigration_EndToEndSyntheticMatrix(t *testing.T) {
	src := t.TempDir()
	dst := filepath.Join(t.TempDir(), "okf-notes")
	manifestDir := filepath.Join(t.TempDir(), "migrations")
	todosDir := filepath.Join(t.TempDir(), "todos")

	// Seed a realistic Obsidian vault with spaces, Unicode, wikilinks, heading
	// anchors, assets, inline tags, code-block wikilinks, mixed tasks, and
	// standalone todos.md.
	if err := os.MkdirAll(filepath.Join(src, ".obsidian"), 0o755); err != nil {
		t.Fatal(err)
	}
	writeTestFile(t, src, ".obsidian/app.json", `{"strictLineBreaks":false}`)
	writeTestFile(t, src, "personal/Café Notes.md", `---
title: "Café Notes"
tags: [travel]
---

# Café Notes

Favorite espresso spots. Mentioned in #coffee prose.

## Morning Brew

Best pour-over in town.
`)
	writeTestFile(t, src, "personal/overview.md", `# Overview

See [[Café Notes#Morning Brew|the café guide]] and ![[diagram.png]].
Do not rewrite `+"`[[inline-code]]`"+` or:

`+"```markdown\n[[fenced-code]]\n```\n"+`
Also links to [[Ghost Note|future spec]].

- [ ] call roaster 📅 2026-12-20 ^todo-abc123
`)
	writeTestFile(t, src, "personal/todos.md", "- [ ] buy filters ^todo-def456\n- [x] clean grinder ^todo-ghi789\n")
	writeTestFile(t, src, "assets/diagram.png", "PNGDATA12345")

	now := time.Date(2026, 12, 14, 12, 0, 0, 0, time.UTC)

	// Stage 1: Dry-run produces inventory without creating destination.
	dryManifest, dryPath, err := RunMigration(context.Background(), MigrateOptions{
		SourceDir:   src,
		TargetDir:   dst,
		ManifestDir: manifestDir,
		DryRun:      true,
		Now:         now,
	})
	if err != nil {
		t.Fatalf("dry-run RunMigration: %v", err)
	}
	if !dryManifest.DryRun || dryPath == "" {
		t.Fatalf("expected dry-run manifest saved, got dry=%v path=%q", dryManifest.DryRun, dryPath)
	}
	if _, err := os.Stat(dst); !os.IsNotExist(err) {
		t.Fatalf("dry-run must not create destination directory")
	}
	if dryManifest.Summary.TodoFilesSkipped != 1 || dryManifest.Summary.TasksDetected != 3 {
		t.Errorf("dry-run task summary unexpected: %+v", dryManifest.Summary)
	}
	if dryManifest.Summary.UnresolvedLinks != 1 {
		t.Errorf("expected 1 unresolved ghost link warning, got %+v", dryManifest.Summary)
	}

	// Stage 2 + 3: Full export with --export-todos.
	manifest, mPath, err := RunMigration(context.Background(), MigrateOptions{
		SourceDir:   src,
		TargetDir:   dst,
		ManifestDir: manifestDir,
		TodosDir:    todosDir,
		ExportTodos: true,
		DryRun:      false,
		Now:         now.Add(time.Second),
	})
	if err != nil {
		t.Fatalf("export RunMigration: %v", err)
	}
	if mPath == "" || manifest.DryRun {
		t.Fatalf("expected published manifest, got path=%q dry=%v", mPath, manifest.DryRun)
	}

	// Exported bundle must pass strict knopher okf.Load with zero errors.
	bundle, err := okf.Load(dst, okf.LoadOptions{})
	if err != nil {
		t.Fatalf("okf.Load exported bundle: %v", err)
	}
	if bundle.HasErrors() {
		t.Fatalf("exported OKF bundle has errors: %+v", bundle.Diagnostics)
	}
	if bundle.Meta.OKFVersion != "0.3" {
		t.Errorf("okf_version = %q, want 0.3", bundle.Meta.OKFVersion)
	}

	// Check percent-encoded Unicode link + GitHub slug + preserved code wikilinks.
	overviewBytes, err := os.ReadFile(filepath.Join(dst, "personal", "overview.md"))
	if err != nil {
		t.Fatal(err)
	}
	overviewStr := string(overviewBytes)
	if !strings.Contains(overviewStr, `[the café guide](./Caf%C3%A9%20Notes.md#morning-brew)`) {
		t.Errorf("expected percent-encoded Unicode link with slug, got:\n%s", overviewStr)
	}
	if !strings.Contains(overviewStr, `![diagram.png](../assets/diagram.png)`) {
		t.Errorf("expected rewritten image embed, got:\n%s", overviewStr)
	}
	if !strings.Contains(overviewStr, "`[[inline-code]]`") || !strings.Contains(overviewStr, "[[fenced-code]]") {
		t.Errorf("code wikilinks must stay untouched, got:\n%s", overviewStr)
	}
	if strings.Contains(overviewStr, "[[Ghost Note") || !strings.Contains(overviewStr, "future spec") {
		t.Errorf("unresolved ghost wikilink should convert to plain display text, got:\n%s", overviewStr)
	}

	// Inline #coffee tag was merged into frontmatter tags.
	cafeDoc := bundle.ConceptByPath["personal/Café Notes.md"]
	if cafeDoc == nil {
		t.Fatalf("missing concept personal/Café Notes.md")
	}
	hasCoffee := false
	for _, tg := range cafeDoc.Tags {
		if tg == "coffee" {
			hasCoffee = true
		}
	}
	if !hasCoffee {
		t.Errorf("expected inline #coffee tag merged into frontmatter tags, got %v", cafeDoc.Tags)
	}

	// Asset copied intact and .obsidian excluded.
	assetBytes, err := os.ReadFile(filepath.Join(dst, "assets", "diagram.png"))
	if err != nil || string(assetBytes) != "PNGDATA12345" {
		t.Errorf("asset copy mismatch: err=%v got=%q", err, assetBytes)
	}
	if _, err := os.Stat(filepath.Join(dst, ".obsidian")); !os.IsNotExist(err) {
		t.Errorf(".obsidian must not be copied into OKF bundle")
	}
	// Standalone todos.md skipped from OKF bundle and exported outside bundle.
	if _, err := os.Stat(filepath.Join(dst, "personal", "todos.md")); !os.IsNotExist(err) {
		t.Errorf("personal/todos.md must not exist inside OKF bundle")
	}
	exportedTodos, err := os.ReadFile(filepath.Join(todosDir, "personal", "todos.md"))
	if err != nil {
		t.Fatalf("exported todos missing: %v", err)
	}
	if !strings.Contains(string(exportedTodos), "buy filters") || !strings.Contains(string(exportedTodos), "call roaster") {
		t.Errorf("exported todos missing expected tasks:\n%s", exportedTodos)
	}

	// Original source vault was not touched (still has .obsidian and todos.md).
	if _, err := os.Stat(filepath.Join(src, "personal", "todos.md")); err != nil {
		t.Errorf("source vault todos.md missing: %v", err)
	}

	// Three-way rollback check is clean before edits, and flags post-migration edits.
	chkClean, err := CheckRollback(manifest)
	if err != nil || !chkClean.Clean {
		t.Fatalf("expected clean rollback check immediately after export, got (%+v, %v)", chkClean, err)
	}

	// Edit one file and add a new file in dst -> CheckRollback detects both.
	writeTestFile(t, dst, "personal/overview.md", overviewStr+"\nPost-migration edit.\n")
	writeTestFile(t, dst, "personal/brand-new.md", "---\ntype: \"Note\"\n---\nNew.\n")
	chkDirty, err := CheckRollback(manifest)
	if err != nil {
		t.Fatal(err)
	}
	if chkDirty.Clean || len(chkDirty.Modified) != 1 || len(chkDirty.Added) != 1 {
		t.Errorf("expected 1 modified and 1 added in rollback check, got %+v", chkDirty)
	}
}

func TestRunMigration_BlockersAndGuards(t *testing.T) {
	t.Run("duplicate YAML keys block export", func(t *testing.T) {
		src := t.TempDir()
		dst := filepath.Join(t.TempDir(), "dst")
		writeTestFile(t, src, "dup.md", "---\ntitle: \"A\"\ntitle: \"B\"\n---\n\nBody.\n")
		m, _, err := RunMigration(context.Background(), MigrateOptions{SourceDir: src, TargetDir: dst})
		if err == nil {
			t.Fatal("expected duplicate YAML key to block export")
		}
		if len(m.Blockers) == 0 || m.Blockers[0].Code != "migrate/duplicate-yaml-key" {
			t.Errorf("expected migrate/duplicate-yaml-key blocker, got %+v", m.Blockers)
		}
		if _, serr := os.Stat(dst); !os.IsNotExist(serr) {
			t.Error("blocked migration must not create target dir")
		}
	})

	t.Run("ambiguous wikilinks block unless AllowAmbiguous", func(t *testing.T) {
		src := t.TempDir()
		dst := filepath.Join(t.TempDir(), "dst")
		writeTestFile(t, src, "a/notes.md", "# Notes\n")
		writeTestFile(t, src, "b/notes.md", "# Notes\n")
		writeTestFile(t, src, "home.md", "See [[notes]].\n")

		m, _, err := RunMigration(context.Background(), MigrateOptions{SourceDir: src, TargetDir: dst})
		if err == nil {
			t.Fatal("expected ambiguous wikilink blocker")
		}
		if m.Summary.AmbiguousWikilinks != 1 {
			t.Errorf("expected 1 ambiguous wikilink, got %+v", m.Summary)
		}

		// With AllowAmbiguous=true it succeeds with a warning.
		m2, _, err := RunMigration(context.Background(), MigrateOptions{
			SourceDir:      src,
			TargetDir:      dst,
			AllowAmbiguous: true,
		})
		if err != nil {
			t.Fatalf("expected AllowAmbiguous export to succeed: %v", err)
		}
		if m2.Summary.Warnings == 0 {
			t.Error("expected warning recorded for ambiguous tiebreak")
		}
	})

	t.Run("refuses occupied destination and overlapping paths", func(t *testing.T) {
		src := t.TempDir()
		writeTestFile(t, src, "a.md", "# A\n")

		occupied := t.TempDir()
		writeTestFile(t, occupied, "existing.txt", "keep me")
		if _, _, err := RunMigration(context.Background(), MigrateOptions{SourceDir: src, TargetDir: occupied}); err == nil {
			t.Fatal("expected occupied destination refusal")
		}
		if _, _, err := RunMigration(context.Background(), MigrateOptions{SourceDir: src, TargetDir: filepath.Join(src, "nested")}); err == nil {
			t.Fatal("expected overlapping nested destination refusal")
		}
	})
}

func TestRunMigration_WikilinkToSkippedTodosEmitsWarningAndPlainText(t *testing.T) {
	src := t.TempDir()
	dst := filepath.Join(t.TempDir(), "okf-out")

	writeTestFile(t, src, "personal/todos.md", "- [ ] buy milk ^todo-aa1111\n")
	writeTestFile(t, src, "personal/plan.md", "# Plan\n\nCheck [[todos]] and [[personal/todos|my task list]] daily.\n")

	m, _, err := RunMigration(context.Background(), MigrateOptions{
		SourceDir: src,
		TargetDir: dst,
	})
	if err != nil {
		t.Fatalf("RunMigration: %v", err)
	}

	raw, err := os.ReadFile(filepath.Join(dst, "personal", "plan.md"))
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(raw), "todos.md") || strings.Contains(string(raw), "[[") {
		t.Errorf("expected skipped todos wikilinks converted to plain text without dangling links:\n%s", raw)
	}
	if !strings.Contains(string(raw), "Check todos and my task list daily.") {
		t.Errorf("unexpected rewritten body:\n%s", raw)
	}
	foundWarn := false
	for _, w := range m.Warnings {
		if w.Code == "migrate/skipped-todo-wikilink" {
			foundWarn = true
		}
	}
	if !foundWarn {
		t.Errorf("expected migrate/skipped-todo-wikilink warning, got %+v", m.Warnings)
	}

	// Verify strict okf.Load reports zero unresolved links.
	b, err := okf.Load(dst, okf.LoadOptions{Policy: okf.Policy{FailOnUnresolved: true}})
	if err != nil {
		t.Fatal(err)
	}
	if b.HasErrors() {
		t.Errorf("exported bundle should pass FailOnUnresolved, got %+v", b.Diagnostics)
	}
}

func TestRunMigration_ExportTodosSafetyDedupeAndFrameNormalization(t *testing.T) {
	t.Run("non-ErrNotExist read error aborts before publishing target", func(t *testing.T) {
		src := t.TempDir()
		dst := filepath.Join(t.TempDir(), "okf-out")
		todosDir := t.TempDir()

		writeTestFile(t, src, "personal/todos.md", "- [ ] task one ^todo-111111\n")
		writeTestFile(t, src, "personal/note.md", "# Note\n")

		// Make <todosDir>/personal/todos.md a DIRECTORY so os.ReadFile returns EISDIR.
		if err := os.MkdirAll(filepath.Join(todosDir, "personal", "todos.md"), 0o755); err != nil {
			t.Fatal(err)
		}

		_, _, err := RunMigration(context.Background(), MigrateOptions{
			SourceDir:   src,
			TargetDir:   dst,
			TodosDir:    todosDir,
			ExportTodos: true,
		})
		if err == nil {
			t.Fatal("expected non-ErrNotExist read error to fail migration")
		}
		if _, serr := os.Stat(dst); !os.IsNotExist(serr) {
			t.Errorf("failed pre-publish todo read must not publish %s", dst)
		}
	})

	t.Run("deduplicates ^todo-* IDs and normalizes invalid folder names to defaultFrame", func(t *testing.T) {
		src := t.TempDir()
		dst := filepath.Join(t.TempDir(), "okf-out")
		todosDir := t.TempDir()
		manifestDir := filepath.Join(t.TempDir(), "migrations")

		// Pre-populate existing todo with ^todo-dup1.
		writeTestFile(t, todosDir, "personal/todos.md", "- [ ] existing task ^todo-dup1\n")

		// Source vault has duplicate ^todo-dup1, uppercase "Work" folder, and
		// invalid frame folder name "2026 Plans".
		writeTestFile(t, src, "personal/todos.md", "- [ ] existing task ^todo-dup1\n- [ ] fresh personal ^todo-new1\n")
		writeTestFile(t, src, "Work/todos.md", "- [ ] work task ^todo-wrk1\n")
		writeTestFile(t, src, "2026 Plans/todos.md", "- [ ] fallback task ^todo-fbk1\n")
		writeTestFile(t, src, "personal/note.md", "# Note\n")

		m, mPath, err := RunMigration(context.Background(), MigrateOptions{
			SourceDir:    src,
			TargetDir:    dst,
			TodosDir:     todosDir,
			ManifestDir:  manifestDir,
			ExportTodos:  true,
			DefaultFrame: "personal",
		})
		if err != nil {
			t.Fatalf("RunMigration: %v", err)
		}
		if mPath == "" || m.TodosExported != 3 {
			t.Fatalf("expected 3 new deduplicated todos exported + manifest saved, got exported=%d path=%q", m.TodosExported, mPath)
		}

		pBytes, err := os.ReadFile(filepath.Join(todosDir, "personal", "todos.md"))
		if err != nil {
			t.Fatal(err)
		}
		if strings.Count(string(pBytes), "^todo-dup1") != 1 {
			t.Errorf("expected ^todo-dup1 deduplicated to 1 occurrence:\n%s", pBytes)
		}
		if !strings.Contains(string(pBytes), "^todo-new1") || !strings.Contains(string(pBytes), "^todo-fbk1") {
			t.Errorf("expected personal + fallback tasks in personal/todos.md:\n%s", pBytes)
		}

		wBytes, err := os.ReadFile(filepath.Join(todosDir, "work", "todos.md"))
		if err != nil {
			t.Fatalf("expected uppercase Work normalized to work/todos.md: %v", err)
		}
		if !strings.Contains(string(wBytes), "^todo-wrk1") {
			t.Errorf("missing work task:\n%s", wBytes)
		}
		if _, err := os.Stat(filepath.Join(todosDir, "2026 Plans")); !os.IsNotExist(err) {
			t.Errorf("invalid frame folder '2026 Plans' must not be created under todosDir")
		}
	})
}
