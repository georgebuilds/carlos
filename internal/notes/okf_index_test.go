package notes

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/georgebuilds/knopher/okf"
)

func writeTestFile(t *testing.T, root, rel, content string) {
	t.Helper()
	p := filepath.Join(root, filepath.FromSlash(rel))
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(p, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
}

func TestResolveVaultFormat_FourStepRule(t *testing.T) {
	t.Run("explicit wins", func(t *testing.T) {
		dir := t.TempDir()
		writeTestFile(t, dir, "note.md", "# Plain Obsidian\n")
		got, err := ResolveVaultFormat(FormatOKF, dir)
		if err != nil || got != FormatOKF {
			t.Fatalf("ResolveVaultFormat(okf) = (%q, %v), want okf", got, err)
		}
		got, err = ResolveVaultFormat(FormatObsidian, dir)
		if err != nil || got != FormatObsidian {
			t.Fatalf("ResolveVaultFormat(obsidian) = (%q, %v), want obsidian", got, err)
		}
		if _, err := ResolveVaultFormat("bogus", dir); err == nil {
			t.Fatal("expected error for unknown format")
		}
	})

	t.Run("declared okf_version index resolves to okf", func(t *testing.T) {
		dir := t.TempDir()
		writeTestFile(t, dir, "index.md", "---\nokf_version: \"0.3\"\ntitle: \"Notes\"\n---\n\n# Notes\n")
		writeTestFile(t, dir, "personal/a.md", "---\ntype: \"Note\"\ntitle: \"A\"\n---\n\nBody.\n")
		got, err := ResolveVaultFormat("", dir)
		if err != nil || got != FormatOKF {
			t.Fatalf("got (%q, %v), want okf", got, err)
		}
	})

	t.Run("obsidian dir resolves to obsidian", func(t *testing.T) {
		dir := t.TempDir()
		if err := os.MkdirAll(filepath.Join(dir, ".obsidian"), 0o755); err != nil {
			t.Fatal(err)
		}
		got, err := ResolveVaultFormat("", dir)
		if err != nil || got != FormatObsidian {
			t.Fatalf("got (%q, %v), want obsidian", got, err)
		}
	})

	t.Run("existing md files without okf_version resolve to obsidian", func(t *testing.T) {
		dir := t.TempDir()
		writeTestFile(t, dir, "daily/2026-01-01.md", "# Daily\n\n[[Other]]\n")
		got, err := ResolveVaultFormat("", dir)
		if err != nil || got != FormatObsidian {
			t.Fatalf("got (%q, %v), want obsidian", got, err)
		}
	})

	t.Run("empty or missing dir resolves to okf", func(t *testing.T) {
		emptyDir := t.TempDir()
		got, err := ResolveVaultFormat("", emptyDir)
		if err != nil || got != FormatOKF {
			t.Fatalf("empty dir: got (%q, %v), want okf", got, err)
		}
		missingDir := filepath.Join(emptyDir, "brand-new")
		got, err = ResolveVaultFormat("", missingDir)
		if err != nil || got != FormatOKF {
			t.Fatalf("missing dir: got (%q, %v), want okf", got, err)
		}
	})
}

func TestResolveExternalVaultFormat(t *testing.T) {
	empty := t.TempDir()
	if got := ResolveExternalVaultFormat(empty); got != FormatObsidian {
		t.Errorf("empty external vault = %q, want obsidian", got)
	}
	okfDir := t.TempDir()
	writeTestFile(t, okfDir, "index.md", "---\nokf_version: \"0.3\"\n---\n# Root\n")
	if got := ResolveExternalVaultFormat(okfDir); got != FormatOKF {
		t.Errorf("declared okf external vault = %q, want okf", got)
	}
}

func TestScaffoldOKFBundle_ValidAndNonDestructive(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "notes")
	created, err := ScaffoldOKFBundle(dir)
	if err != nil {
		t.Fatalf("ScaffoldOKFBundle: %v", err)
	}
	if !created {
		t.Fatal("expected scaffold to report created=true on new dir")
	}

	// Verify the scaffolded bundle passes knopher okf.Load with 0 errors.
	b, err := okf.Load(dir, okf.LoadOptions{})
	if err != nil {
		t.Fatalf("okf.Load: %v", err)
	}
	if b.HasErrors() {
		t.Fatalf("scaffolded OKF bundle has validation errors: %+v", b.Diagnostics)
	}
	if b.Meta.OKFVersion != "0.3" {
		t.Errorf("okf_version = %q, want 0.3", b.Meta.OKFVersion)
	}
	for _, want := range []string{"index.md", "log.md", "personal/index.md"} {
		if _, ok := b.DocByPath[want]; !ok {
			t.Errorf("expected %s in scaffolded bundle", want)
		}
	}

	// Second call on non-empty dir must be a non-destructive no-op.
	writeTestFile(t, dir, "index.md", "---\nokf_version: \"0.3\"\ntitle: \"Custom\"\n---\n# Custom\n")
	created2, err := ScaffoldOKFBundle(dir)
	if err != nil {
		t.Fatalf("second ScaffoldOKFBundle: %v", err)
	}
	if created2 {
		t.Fatal("expected non-empty dir to return created=false")
	}
	raw, _ := os.ReadFile(filepath.Join(dir, "index.md"))
	if !strings.Contains(string(raw), "Custom") {
		t.Errorf("existing index.md was clobbered: %s", raw)
	}
}

func TestOKFIndex_EndToEndQueriesAndRefresh(t *testing.T) {
	root := t.TempDir()
	if _, err := ScaffoldOKFBundle(root); err != nil {
		t.Fatal(err)
	}
	writeTestFile(t, root, "personal/orders.md", `---
type: "Concept"
title: "Orders Pipeline"
description: "How customer orders flow through fulfillment."
tags: ["commerce", "ops"]
status: "stable"
aliases: ["order-flow"]
---

# Orders Pipeline

Orders enter via checkout and settle via [Payments](./payments.md).
Inline #not-a-tag should not be indexed as a frontmatter tag.

## SLA Targets

Fulfillment SLA is 24 hours.

## Ghost Links

See [Missing Spec](./missing.md) for drafts.
`)
	writeTestFile(t, root, "personal/payments.md", `---
type: "Concept"
title: "Payments Engine"
description: "Card settlement and retries."
tags: ["commerce"]
status: "stable"
---

# Payments Engine

Handles authorization and settlement for [Orders](./orders.md#sla-targets).
`)
	writeTestFile(t, root, "work/legacy-orders.md", `---
type: "Concept"
title: "Legacy Orders"
description: "Old fulfillment flow."
tags: ["commerce"]
status: "deprecated"
---

# Legacy Orders

Deprecated orders fulfillment pipeline.
`)
	writeTestFile(t, root, "templates/ignored.md", `---
type: "Concept"
title: "Template"
tags: ["commerce"]
---

Should be excluded by vault.exclude.
`)

	cache := NewCache([]string{"templates/**"})
	v, err := cache.Open(root)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	if v.Format() != FormatOKF {
		t.Fatalf("Format = %q, want okf", v.Format())
	}
	if v.Bundle() == nil {
		t.Fatal("expected non-nil Bundle() in OKF mode")
	}

	// Templates excluded via SkipPath.
	if _, err := v.Get("templates/ignored.md"); err == nil {
		t.Error("excluded template should not be indexed")
	}

	// Get works for concepts and reserved index.md/log.md.
	orders, err := v.Get("personal/orders.md")
	if err != nil {
		t.Fatalf("Get orders: %v", err)
	}
	if orders.Title != "Orders Pipeline" {
		t.Errorf("title = %q", orders.Title)
	}
	if orders.Frontmatter["type"] != "Concept" {
		t.Errorf("frontmatter type = %v", orders.Frontmatter["type"])
	}
	// Frontmatter-only tags (inline #not-a-tag excluded).
	for _, tg := range orders.Tags {
		if tg == "not-a-tag" {
			t.Errorf("inline #not-a-tag must not appear in OKF Tags: %v", orders.Tags)
		}
	}
	if idxDoc, err := v.Get("index.md"); err != nil || idxDoc.Path != "index.md" {
		t.Errorf("Get reserved index.md failed: (%v, %v)", idxDoc, err)
	}
	if logDoc, err := v.Get("log.md"); err != nil || logDoc.Path != "log.md" {
		t.Errorf("Get reserved log.md failed: (%v, %v)", logDoc, err)
	}

	// SectionBody resolves via mdscan (both text and GitHub slug).
	if sec := SectionBody(orders, "sla-targets"); !strings.Contains(sec, "24 hours") {
		t.Errorf("SectionBody(slug) = %q, want 24 hours", sec)
	}
	if sec := SectionBody(orders, "SLA Targets"); !strings.Contains(sec, "24 hours") {
		t.Errorf("SectionBody(heading) = %q, want 24 hours", sec)
	}

	// Search uses BM25F with lifecycle demotion (stable ranks above deprecated)
	// and supports Prefix + Where + Tag + Line coordinates.
	hits, total, err := v.SearchWithTotal("orders fulfillment", SearchOptions{Limit: 10})
	if err != nil {
		t.Fatalf("SearchWithTotal: %v", err)
	}
	if total < 2 || len(hits) < 2 {
		t.Fatalf("expected >= 2 hits, got total=%d hits=%+v", total, hits)
	}
	if hits[0].Path != "personal/orders.md" {
		t.Errorf("expected stable personal/orders.md ranked first over deprecated, got %+v", hits)
	}
	if hits[0].Line <= 0 {
		t.Errorf("expected 1-based line coordinate on hit, got %+v", hits[0])
	}

	// Prefix filter scopes to work/.
	workHits, workTotal, err := v.SearchWithTotal("orders", SearchOptions{Prefix: "work"})
	if err != nil || workTotal != 1 || len(workHits) != 1 || workHits[0].Path != "work/legacy-orders.md" {
		t.Errorf("Prefix search = (hits=%+v, total=%d, err=%v)", workHits, workTotal, err)
	}

	// Where filter checks frontmatter values.
	whereHits, _, err := v.SearchWithTotal("orders", SearchOptions{Where: map[string]any{"status": "deprecated"}})
	if err != nil || len(whereHits) != 1 || whereHits[0].Path != "work/legacy-orders.md" {
		t.Errorf("Where search = (%+v, %v)", whereHits, err)
	}

	// Backlinks returns source context line.
	bl, err := v.Backlinks("personal/orders.md", 10)
	if err != nil {
		t.Fatalf("Backlinks: %v", err)
	}
	if len(bl) != 1 || bl[0].Path != "personal/payments.md" || !strings.Contains(bl[0].Context, "./orders.md#sla-targets") {
		t.Errorf("Backlinks = %+v", bl)
	}

	// Neighbors surfaces outgoing, incoming, and unresolved diagnostics.
	out, in, unres, err := v.Neighbors("personal/orders.md")
	if err != nil {
		t.Fatalf("Neighbors: %v", err)
	}
	if len(out) != 1 || out[0].Path != "personal/payments.md" {
		t.Errorf("Neighbors out = %+v", out)
	}
	if len(in) != 1 || in[0].Path != "personal/payments.md" {
		t.Errorf("Neighbors in = %+v", in)
	}
	if len(unres) != 1 || !strings.Contains(unres[0].Display, "missing.md") {
		t.Errorf("Neighbors unresolved = %+v", unres)
	}

	// Tagged is case-insensitive on frontmatter tags only.
	tagged, err := v.Tagged("#OPS", 10)
	if err != nil || len(tagged) != 1 || tagged[0].Path != "personal/orders.md" {
		t.Errorf("Tagged(#OPS) = (%+v, %v)", tagged, err)
	}
	notTagged, err := v.Tagged("not-a-tag", 10)
	if err != nil || len(notTagged) != 0 {
		t.Errorf("Tagged(not-a-tag) should be empty, got %+v", notTagged)
	}

	// Recent returns concepts only (not reserved index.md / log.md).
	recent := v.Recent(10, time.Hour)
	if len(recent) != 3 {
		t.Errorf("Recent count = %d, want 3 concepts", len(recent))
	}

	// Resolve supports relative links with fragments and aliases.
	resPath, cands, err := v.Resolve("./personal/orders.md#sla-targets")
	if err != nil || resPath != "personal/orders.md" || len(cands) != 1 {
		t.Errorf("Resolve relative = (%q, %d, %v)", resPath, len(cands), err)
	}
	resAlias, _, err := v.Resolve("order-flow")
	if err != nil || resAlias != "personal/orders.md" {
		t.Errorf("Resolve alias = (%q, %v)", resAlias, err)
	}

	// MaybeRefresh picks up newly added concept files.
	writeTestFile(t, root, "personal/refunds.md", "---\ntype: \"Concept\"\ntitle: \"Refunds\"\n---\n\n# Refunds\n\nRefund flow.\n")
	if err := v.MaybeRefresh(); err != nil {
		t.Fatalf("MaybeRefresh: %v", err)
	}
	if _, err := v.Get("personal/refunds.md"); err != nil {
		t.Errorf("newly added concept not visible after MaybeRefresh: %v", err)
	}
}
