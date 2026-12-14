package tools

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/georgebuilds/carlos/internal/config"
	"github.com/georgebuilds/carlos/internal/frame"
	"github.com/georgebuilds/carlos/internal/notes"
	"github.com/georgebuilds/knopher/frontmatter"
	"github.com/georgebuilds/knopher/okf"
)

func seedOKFBundle(t *testing.T) string {
	t.Helper()
	root := filepath.Join(t.TempDir(), "notes")
	if _, err := notes.ScaffoldOKFBundle(root); err != nil {
		t.Fatalf("ScaffoldOKFBundle: %v", err)
	}
	writeFile := func(rel, body string) {
		p := filepath.Join(root, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	writeFile("personal/orders.md", `---
type: "Concept"
title: "Orders"
description: "Customer order flow."
tags: ["commerce", "core"]
status: "stable"
---

# Orders

Processed by [Payments](./payments.md).
See [Ghost](./ghost.md).

## SLA

Ship within 24 hours.
`)
	writeFile("personal/payments.md", `---
type: "Concept"
title: "Payments"
description: "Card settlement."
tags: ["commerce"]
status: "stable"
---

# Payments

Settles [Orders](./orders.md#sla).
`)
	writeFile("work/runbook.md", `---
type: "Runbook"
title: "Orders Runbook"
description: "Incident response for orders."
tags: ["ops"]
status: "stable"
---

# Orders Runbook

Escalation guide for orders incidents.
`)
	return root
}

func okfTestFrames() frame.Config {
	return frame.Config{
		Default: "personal",
		Active:  "personal",
		List: []frame.Frame{
			{Name: "root", VaultSubtree: ""},
			{Name: "personal", VaultSubtree: "personal"},
			{Name: "work", VaultSubtree: "work"},
		},
	}
}

func TestNotesTools_OKFEndToEndAndMostSpecificFrameAttribution(t *testing.T) {
	root := seedOKFBundle(t)
	env := newNotesEnvWithFrames(
		config.VaultConfig{Path: root, Format: config.VaultFormatOKF},
		okfTestFrames(),
		"personal",
	)

	// notes_get on concept + section slug.
	out, err := NewNotesGetTool(env).Execute(context.Background(), []byte(`{"note":"orders","section":"sla"}`))
	if err != nil {
		t.Fatal(err)
	}
	m := asMap(t, out)
	if m["path"] != "personal/orders.md" {
		t.Errorf("notes_get path = %v", m["path"])
	}
	if body, _ := m["body"].(string); !strings.Contains(body, "24 hours") {
		t.Errorf("notes_get section body = %q", body)
	}

	// notes_search cross-frame fanout attributes work/runbook.md to "work"
	// (most-specific subtree) rather than "root" (empty subtree).
	sout, err := NewNotesSearchTool(env).Execute(context.Background(), []byte(`{"query":"orders"}`))
	if err != nil {
		t.Fatal(err)
	}
	sm := asMap(t, sout)
	matches, _ := sm["matches"].([]any)
	foundWork := false
	foundPersonal := false
	for _, item := range matches {
		mm := item.(map[string]any)
		switch mm["path"] {
		case "work/runbook.md":
			foundWork = true
			if mm["frame"] != "work" {
				t.Errorf("work/runbook.md attributed to frame %v, want work", mm["frame"])
			}
		case "personal/orders.md":
			foundPersonal = true
			if mm["frame"] != "personal" {
				t.Errorf("personal/orders.md attributed to frame %v, want personal", mm["frame"])
			}
		}
	}
	if !foundWork || !foundPersonal {
		t.Fatalf("expected both work and personal hits, got %+v", matches)
	}

	// notes_search with explicit frame scopes via Prefix directly.
	wout, err := NewNotesSearchTool(env).Execute(context.Background(), []byte(`{"query":"orders","frame":"work"}`))
	if err != nil {
		t.Fatal(err)
	}
	wm := asMap(t, wout)
	if wm["total"].(float64) != 1 {
		t.Errorf("work frame search total = %v, want 1", wm["total"])
	}

	// notes_backlinks
	bout, err := NewNotesBacklinksTool(env).Execute(context.Background(), []byte(`{"note":"personal/orders.md"}`))
	if err != nil {
		t.Fatal(err)
	}
	bm := asMap(t, bout)
	if bm["total"].(float64) != 1 {
		t.Errorf("backlinks total = %v, want 1 (%+v)", bm["total"], bm)
	}

	// notes_neighbors surfaces unresolved_out from OKF diagnostics.
	nout, err := NewNotesNeighborsTool(env).Execute(context.Background(), []byte(`{"note":"personal/orders.md"}`))
	if err != nil {
		t.Fatal(err)
	}
	nm := asMap(t, nout)
	unres, _ := nm["unresolved_out"].([]any)
	if len(unres) != 1 {
		t.Errorf("unresolved_out = %+v, want 1", unres)
	}

	// notes_tagged
	tout, err := NewNotesTaggedTool(env).Execute(context.Background(), []byte(`{"tag":"ops"}`))
	if err != nil {
		t.Fatal(err)
	}
	tm := asMap(t, tout)
	if tm["total"].(float64) != 1 {
		t.Errorf("tagged total = %v, want 1", tm["total"])
	}

	// notes_recent
	rout, err := NewNotesRecentTool(env).Execute(context.Background(), []byte(`{"limit":5}`))
	if err != nil {
		t.Fatal(err)
	}
	rm := asMap(t, rout)
	if rnotes, _ := rm["notes"].([]any); len(rnotes) != 3 {
		t.Errorf("recent notes count = %d, want 3", len(rnotes))
	}

	// notes_resolve accepts relative CommonMark link with fragment.
	resOut, err := NewNotesResolveTool(env).Execute(context.Background(), []byte(`{"link":"./personal/orders.md#sla"}`))
	if err != nil {
		t.Fatal(err)
	}
	resM := asMap(t, resOut)
	if resM["resolved"] != "personal/orders.md" {
		t.Errorf("resolve = %+v", resM)
	}
}

func TestNotesWrite_OKFPreflightSynthesisPreserveAndGuards(t *testing.T) {
	root := filepath.Join(t.TempDir(), "notes")
	if _, err := notes.ScaffoldOKFBundle(root); err != nil {
		t.Fatal(err)
	}
	env := newNotesEnvWithFrames(
		config.VaultConfig{Path: root, Format: config.VaultFormatOKF},
		frame.Config{
			Default: "personal",
			Active:  "personal",
			List:    []frame.Frame{{Name: "personal", VaultSubtree: "personal"}},
		},
		"personal",
	)
	tool := NewNotesWriteTool(env)

	t.Run("create synthesizes YAML 1.2 frontmatter when omitted", func(t *testing.T) {
		resp := mustWrite(t, tool, notesWriteInput{
			Path:    "devices.md",
			Content: "# Home Devices\n\nRouter and NAS.\n",
		})
		if resp.Path != "personal/devices.md" {
			t.Fatalf("path = %q", resp.Path)
		}
		raw, err := os.ReadFile(filepath.Join(root, "personal", "devices.md"))
		if err != nil {
			t.Fatal(err)
		}
		doc, err := frontmatter.Parse(raw)
		if err != nil || !doc.HasFrontmatter {
			t.Fatalf("expected valid synthesized frontmatter: err=%v raw=%s", err, raw)
		}
		if v, ok := doc.Root.Get("type").AsString(); !ok || v != "Note" {
			t.Errorf("type = (%q, %v), want Note", v, ok)
		}
		if v, ok := doc.Root.Get("title").AsString(); !ok || v != "Home Devices" {
			t.Errorf("title = (%q, %v), want Home Devices", v, ok)
		}
		if v, ok := doc.Root.Get("status").AsString(); !ok || v != "stable" {
			t.Errorf("status = (%q, %v), want stable", v, ok)
		}
		if genBy, _, ok := doc.Root.LookupPath("generated.by"); !ok || genBy.Value != "agent:carlos" {
			t.Errorf("generated.by missing or wrong: %v", genBy)
		}
	})

	t.Run("rejects wikilinks in prose but allows them in code blocks and inline code", func(t *testing.T) {
		b, _ := json.Marshal(notesWriteInput{
			Path:    "bad-link.md",
			Content: "# Bad\n\nSee [[Other Note]] for details.\n",
		})
		if _, err := tool.Execute(context.Background(), b); err == nil {
			t.Fatal("expected wikilink error")
		} else if !strings.Contains(err.Error(), "CommonMark") {
			t.Errorf("expected CommonMark hint, got %v", err)
		}
		if _, err := os.Stat(filepath.Join(root, "personal", "bad-link.md")); !os.IsNotExist(err) {
			t.Error("rejected wikilink note must not touch disk")
		}

		// Wikilinks inside inline code and fenced code blocks are allowed.
		mustWrite(t, tool, notesWriteInput{
			Path: "code-example.md",
			Content: "# Migration Notes\n\nAvoid `[[wikilinks]]` in prose.\n\n```markdown\n[[example-inside-code]]\n```\n",
		})
	})

	t.Run("rejects duplicate keys and non-string type before touching disk", func(t *testing.T) {
		b, _ := json.Marshal(notesWriteInput{
			Path:    "dup.md",
			Content: "---\ntype: \"Note\"\ntype: \"Concept\"\n---\n\nBody.\n",
		})
		if _, err := tool.Execute(context.Background(), b); err == nil {
			t.Fatal("expected duplicate key error")
		} else if !strings.Contains(err.Error(), frontmatter.CodeDuplicateKey) {
			t.Errorf("expected %s error, got %v", frontmatter.CodeDuplicateKey, err)
		}

		b2, _ := json.Marshal(notesWriteInput{
			Path:    "bad-type.md",
			Content: "---\ntype: 123\n---\n\nBody.\n",
		})
		if _, err := tool.Execute(context.Background(), b2); err == nil {
			t.Fatal("expected non-string type error")
		}
	})

	t.Run("reserved filename rules enforce frontmatter-free subdir index.md and log.md", func(t *testing.T) {
		b, _ := json.Marshal(notesWriteInput{
			Path:    "index.md",
			Mode:    "overwrite",
			Content: "---\ntype: \"Note\"\n---\n\n# Personal\n",
		})
		if _, err := tool.Execute(context.Background(), b); err == nil {
			t.Fatal("expected subdir index frontmatter rejection")
		} else if !strings.Contains(err.Error(), okf.CodeSubdirIndexFrontmatter) {
			t.Errorf("expected %s, got %v", okf.CodeSubdirIndexFrontmatter, err)
		}

		bLog, _ := json.Marshal(notesWriteInput{
			Path:    "log.md",
			Content: "---\ntype: \"Note\"\n---\n\n# Log\n",
		})
		if _, err := tool.Execute(context.Background(), bLog); err == nil {
			t.Fatal("expected log.md frontmatter rejection")
		} else if !strings.Contains(err.Error(), okf.CodeLogFrontmatter) {
			t.Errorf("expected %s, got %v", okf.CodeLogFrontmatter, err)
		}
	})

	t.Run("overwrite preserves omitted provenance and extension keys and refreshes generated.at", func(t *testing.T) {
		initial := `---
type: "Concept"
title: "Billing"
status: "stable"
verified:
  - by: "human:george"
    at: "2026-01-10T00:00:00Z"
x-owner: "finance"
aliases: ["invoices"]
generated:
  by: "agent:carlos"
  at: "2026-01-01T00:00:00Z"
---

# Billing

Initial body.
`
		mustWrite(t, tool, notesWriteInput{Path: "billing.md", Content: initial})

		// Overwrite with body only -> preserves frontmatter + refreshes generated.at.
		mustWrite(t, tool, notesWriteInput{
			Path:    "billing.md",
			Mode:    "overwrite",
			Content: "# Billing\n\nUpdated body.\n",
		})
		raw, err := os.ReadFile(filepath.Join(root, "personal", "billing.md"))
		if err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(string(raw), `x-owner: "finance"`) || !strings.Contains(string(raw), `human:george`) {
			t.Fatalf("expected preserved x-owner and verified block, got:\n%s", raw)
		}
		if strings.Contains(string(raw), `2026-01-01T00:00:00Z`) {
			t.Fatalf("expected generated.at to be refreshed, got:\n%s", raw)
		}
		if !strings.Contains(string(raw), "Updated body.") {
			t.Fatalf("expected updated body, got:\n%s", raw)
		}

		// Overwrite with partial frontmatter omitting x-owner/verified/aliases.
		mustWrite(t, tool, notesWriteInput{
			Path:    "billing.md",
			Mode:    "overwrite",
			Content: "---\ntype: \"Concept\"\ntitle: \"Billing v2\"\nstatus: \"stable\"\n---\n\n# Billing v2\n\nSecond revision.\n",
		})
		raw2, err := os.ReadFile(filepath.Join(root, "personal", "billing.md"))
		if err != nil {
			t.Fatal(err)
		}
		doc2, err := frontmatter.Parse(raw2)
		if err != nil {
			t.Fatalf("Parse after partial overwrite: %v\n%s", err, raw2)
		}
		if v, _ := doc2.Root.Get("title").AsString(); v != "Billing v2" {
			t.Errorf("title = %q, want Billing v2", v)
		}
		if doc2.Root.Get("x-owner") == nil || doc2.Root.Get("verified") == nil || doc2.Root.Get("aliases") == nil {
			t.Errorf("omitted preserved keys lost on partial overwrite:\n%s", raw2)
		}
	})

	t.Run("root index.md requires quoted okf_version and preserves x-* and license", func(t *testing.T) {
		rootEnv := newNotesEnv(config.VaultConfig{Path: root, Format: config.VaultFormatOKF})
		rootTool := NewNotesWriteTool(rootEnv)

		// Seed x-knopher and license on root index.md.
		mustWrite(t, rootTool, notesWriteInput{
			Path:    "index.md",
			Mode:    "overwrite",
			Content: "---\nokf_version: \"0.3\"\ntitle: \"Notes\"\nlicense: \"MIT\"\nx-knopher:\n  check_orphans: true\n---\n\n# Notes\n",
		})

		// Unquoted okf_version must be rejected.
		bBad, _ := json.Marshal(notesWriteInput{
			Path:    "index.md",
			Mode:    "overwrite",
			Content: "---\nokf_version: 0.3\ntitle: \"Notes\"\n---\n\n# Notes\n",
		})
		if _, err := rootTool.Execute(context.Background(), bBad); err == nil {
			t.Fatal("expected unquoted okf_version rejection")
		}

		// Valid overwrite omitting license and x-knopher preserves both.
		mustWrite(t, rootTool, notesWriteInput{
			Path:    "index.md",
			Mode:    "overwrite",
			Content: "---\nokf_version: \"0.3\"\ntitle: \"Updated Notes\"\n---\n\n# Updated Notes\n",
		})
		raw, _ := os.ReadFile(filepath.Join(root, "index.md"))
		if !strings.Contains(string(raw), `license: "MIT"`) || !strings.Contains(string(raw), "x-knopher:") {
			t.Errorf("expected license and x-knopher preserved on root index.md:\n%s", raw)
		}
	})
}

func TestTodoIsolation_OKFSetupStoresTasksOutsideBundle(t *testing.T) {
	home := t.TempDir()
	t.Setenv("CARLOS_CONFIG", filepath.Join(home, ".carlos", "config.yaml"))

	notesRoot := filepath.Join(home, ".carlos", "notes")
	if _, err := notes.ScaffoldOKFBundle(notesRoot); err != nil {
		t.Fatal(err)
	}

	frames := frame.Config{
		Default: "personal",
		Active:  "personal",
		List: []frame.Frame{
			{Name: "personal", VaultSubtree: "personal"},
			{Name: "work", VaultSubtree: "work/notes"},
		},
	}
	env := newTodoEnv(
		config.VaultConfig{Path: notesRoot, Format: config.VaultFormatOKF},
		config.TodosConfig{},
		frames,
		"personal",
		notes.NewCache(nil),
	)

	// Add tasks to personal and work frames.
	addTool := NewTodoAddTool(env)
	if _, err := addTool.Execute(context.Background(), []byte(`{"text":"renew passport","due":"2026-12-31"}`)); err != nil {
		t.Fatal(err)
	}
	if _, err := addTool.Execute(context.Background(), []byte(`{"text":"ship release","frame":"work"}`)); err != nil {
		t.Fatal(err)
	}

	// Verify tasks landed under ~/.carlos/todos/<frame>/todos.md.
	personalTodos := filepath.Join(home, ".carlos", "todos", "personal", "todos.md")
	workTodos := filepath.Join(home, ".carlos", "todos", "work", "todos.md")
	if b, err := os.ReadFile(personalTodos); err != nil || !strings.Contains(string(b), "renew passport") {
		t.Fatalf("expected personal task at %s, err=%v body=%q", personalTodos, err, b)
	}
	if b, err := os.ReadFile(workTodos); err != nil || !strings.Contains(string(b), "ship release") {
		t.Fatalf("expected work task at %s, err=%v body=%q", workTodos, err, b)
	}

	// Verify OKF bundle stays 100% free of todos.md files.
	if _, err := os.Stat(filepath.Join(notesRoot, "personal", "todos.md")); !os.IsNotExist(err) {
		t.Errorf("OKF bundle must not contain personal/todos.md")
	}
	if _, err := os.Stat(filepath.Join(notesRoot, "work", "notes", "todos.md")); !os.IsNotExist(err) {
		t.Errorf("OKF bundle must not contain work/notes/todos.md")
	}

	// Verify OKF bundle still passes strict knopher validation cleanly.
	bundle, err := okf.Load(notesRoot, okf.LoadOptions{Policy: okf.Policy{WarnNonConcepts: true}})
	if err != nil {
		t.Fatal(err)
	}
	if len(bundle.Diagnostics) != 0 {
		t.Errorf("expected 0 diagnostics in OKF bundle after todo writes, got %+v", bundle.Diagnostics)
	}
}

func TestCarlosAbout_SurfacesVaultFormat(t *testing.T) {
	okfRoot := seedOKFBundle(t)
	aboutOKF := NewCarlosAboutTool(config.VaultConfig{Path: okfRoot}, okfTestFrames(), "personal", nil, "Boss")
	out, err := aboutOKF.Execute(context.Background(), []byte(`{"section":"vault"}`))
	if err != nil {
		t.Fatal(err)
	}
	m := asMap(t, out)
	v := m["vault"].(map[string]any)
	if v["format"] != "okf" {
		t.Errorf("carlos_about vault.format = %v, want okf", v["format"])
	}

	obsRoot := testVaultPath(t)
	aboutObs := NewCarlosAboutTool(config.VaultConfig{Path: obsRoot}, okfTestFrames(), "personal", nil, "Boss")
	out2, err := aboutObs.Execute(context.Background(), []byte(`{"section":"vault"}`))
	if err != nil {
		t.Fatal(err)
	}
	m2 := asMap(t, out2)
	v2 := m2["vault"].(map[string]any)
	if v2["format"] != "obsidian" {
		t.Errorf("carlos_about legacy vault.format = %v, want obsidian", v2["format"])
	}
}

func TestNotesWrite_OKFOverwriteEdgeCasesAndConcurrency(t *testing.T) {
	root := filepath.Join(t.TempDir(), "notes")
	if _, err := notes.ScaffoldOKFBundle(root); err != nil {
		t.Fatal(err)
	}
	env := newNotesEnvWithFrames(
		config.VaultConfig{Path: root, Format: config.VaultFormatOKF},
		frame.Config{
			Default: "personal",
			Active:  "personal",
			List:    []frame.Frame{{Name: "personal", VaultSubtree: "personal"}},
		},
		"personal",
	)
	tool := NewNotesWriteTool(env)

	t.Run("removing non-preserved keys drops them while keeping preserved keys", func(t *testing.T) {
		initial := `---
type: "Concept"
title: "Service"
description: "Old description"
tags: ["legacy"]
status: "draft"
x-owner: "platform"
---

# Service

Original.
`
		mustWrite(t, tool, notesWriteInput{Path: "service.md", Content: initial})

		// Overwrite omitting description and tags (non-preserved) and omitting x-owner (preserved).
		mustWrite(t, tool, notesWriteInput{
			Path:    "service.md",
			Mode:    "overwrite",
			Content: "---\ntype: \"Concept\"\ntitle: \"Service v2\"\nstatus: \"stable\"\n---\n\n# Service v2\n\nUpdated.\n",
		})
		raw, err := os.ReadFile(filepath.Join(root, "personal", "service.md"))
		if err != nil {
			t.Fatal(err)
		}
		doc, err := frontmatter.Parse(raw)
		if err != nil {
			t.Fatalf("Parse: %v\n%s", err, raw)
		}
		if doc.Root.Get("description") != nil {
			t.Errorf("removed non-preserved key 'description' should not be retained:\n%s", raw)
		}
		if doc.Root.Get("tags") != nil {
			t.Errorf("removed non-preserved key 'tags' should not be retained:\n%s", raw)
		}
		if doc.Root.Get("x-owner") == nil {
			t.Errorf("preserved key 'x-owner' should be kept:\n%s", raw)
		}
	})

	t.Run("dotted top-level keys are not corrupted into nested mappings", func(t *testing.T) {
		initial := `---
type: "Concept"
title: "Dotted"
x-owner: "team"
---

# Dotted
`
		mustWrite(t, tool, notesWriteInput{Path: "dotted.md", Content: initial})
		mustWrite(t, tool, notesWriteInput{
			Path:    "dotted.md",
			Mode:    "overwrite",
			Content: "---\ntype: \"Concept\"\ntitle: \"Dotted\"\nx-meta.v1: \"ok\"\n---\n\n# Dotted\n",
		})
		raw, _ := os.ReadFile(filepath.Join(root, "personal", "dotted.md"))
		doc, err := frontmatter.Parse(raw)
		if err != nil {
			t.Fatalf("Parse dotted: %v\n%s", err, raw)
		}
		if v, ok := doc.Root.Get("x-meta.v1").AsString(); !ok || v != "ok" {
			t.Errorf("dotted key corrupted:\n%s", raw)
		}
	})

	t.Run("empty generated list does not fail overwrite", func(t *testing.T) {
		initial := "---\ntype: \"Concept\"\ntitle: \"EmptyGen\"\ngenerated: []\nx-keep: \"yes\"\n---\n\n# EmptyGen\n"
		mustWrite(t, tool, notesWriteInput{Path: "emptygen.md", Content: initial})
		mustWrite(t, tool, notesWriteInput{
			Path:    "emptygen.md",
			Mode:    "overwrite",
			Content: "# EmptyGen\n\nBody updated.\n",
		})
		raw, _ := os.ReadFile(filepath.Join(root, "personal", "emptygen.md"))
		if !strings.Contains(string(raw), "Body updated.") || !strings.Contains(string(raw), `x-keep: "yes"`) {
			t.Errorf("unexpected output for empty generated list:\n%s", raw)
		}
	})

	t.Run("flow-mapping existing frontmatter preserves omitted keys via FormatHeader", func(t *testing.T) {
		initial := "---\n{ type: \"Concept\", title: \"Flow\", x-owner: \"fin\", aliases: [\"f1\"] }\n---\n\n# Flow\n"
		mustWrite(t, tool, notesWriteInput{Path: "flow.md", Content: initial})
		mustWrite(t, tool, notesWriteInput{
			Path:    "flow.md",
			Mode:    "overwrite",
			Content: "---\ntype: \"Concept\"\ntitle: \"Flow v2\"\n---\n\n# Flow v2\n",
		})
		raw, _ := os.ReadFile(filepath.Join(root, "personal", "flow.md"))
		doc, err := frontmatter.Parse(raw)
		if err != nil {
			t.Fatalf("Parse flow overwrite: %v\n%s", err, raw)
		}
		if v, ok := doc.Root.Get("x-owner").AsString(); !ok || v != "fin" {
			t.Errorf("flow-mapping x-owner lost:\n%s", raw)
		}
		if doc.Root.Get("aliases") == nil {
			t.Errorf("flow-mapping aliases lost:\n%s", raw)
		}
	})

	t.Run("concurrent overwrites on same note do not race or leave temp files", func(t *testing.T) {
		mustWrite(t, tool, notesWriteInput{
			Path:    "concurrent.md",
			Content: "---\ntype: \"Concept\"\ntitle: \"Concurrent\"\nx-owner: \"ops\"\n---\n\n# Concurrent\n",
		})

		const workers = 12
		errs := make(chan error, workers)
		for i := 0; i < workers; i++ {
			go func(id int) {
				payload, _ := json.Marshal(notesWriteInput{
					Path:    "concurrent.md",
					Mode:    "overwrite",
					Content: "# Concurrent\n\nRevision body.\n",
				})
				_, err := tool.Execute(context.Background(), payload)
				errs <- err
			}(i)
		}
		for i := 0; i < workers; i++ {
			if err := <-errs; err != nil {
				t.Errorf("concurrent write failed: %v", err)
			}
		}

		entries, err := os.ReadDir(filepath.Join(root, "personal"))
		if err != nil {
			t.Fatal(err)
		}
		for _, e := range entries {
			if strings.Contains(e.Name(), ".tmp-") {
				t.Errorf("leftover temp file found: %s", e.Name())
			}
		}
		raw, _ := os.ReadFile(filepath.Join(root, "personal", "concurrent.md"))
		doc, err := frontmatter.Parse(raw)
		if err != nil || doc.Root.Get("x-owner") == nil {
			t.Errorf("final concurrent note invalid or lost preserved key: err=%v\n%s", err, raw)
		}
	})
}
