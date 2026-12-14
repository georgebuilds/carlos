package notes

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"runtime"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/georgebuilds/knopher/mdscan"
	"github.com/georgebuilds/knopher/okf"
	"github.com/georgebuilds/knopher/search"
)

// fileStamp tracks a Markdown file's last-observed mtime and byte length for
// cheap MaybeRefresh polling without reopening unchanged files.
type fileStamp struct {
	modTime time.Time
	size    int64
}

// okfIndex is the OKF v0.3 backend for VaultIndex, powered in-process by
// github.com/georgebuilds/knopher/{okf,search,mdscan}.
type okfIndex struct {
	root     string
	excludes []string

	mu          sync.RWMutex
	bundle      *okf.Bundle
	searchDocs  []search.Document
	stamps      map[string]fileStamp
	notesByPath map[string]*Note
	byTitle     map[string][]*Note
}

func newOKFIndex(root string, excludes []string) (*okfIndex, error) {
	abs, err := filepath.Abs(root)
	if err != nil {
		return nil, fmt.Errorf("notes: abs %s: %w", root, err)
	}
	info, err := os.Stat(abs)
	if err != nil {
		return nil, fmt.Errorf("notes: stat %s: %w", abs, err)
	}
	if !info.IsDir() {
		return nil, fmt.Errorf("notes: %s is not a directory", abs)
	}
	idx := &okfIndex{
		root:     filepath.Clean(abs),
		excludes: append([]string(nil), excludes...),
	}
	if err := idx.load(context.Background()); err != nil {
		return nil, err
	}
	return idx, nil
}

func (o *okfIndex) okfWorkers() int {
	n := runtime.GOMAXPROCS(0)
	if n > 4 {
		n = 4
	}
	if n < 1 {
		n = 1
	}
	return n
}

func (o *okfIndex) skipPath(rel string, isDir bool) bool {
	if len(o.excludes) == 0 {
		return false
	}
	if isDir {
		return isExcluded(rel+"/", o.excludes) || isExcluded(rel, o.excludes)
	}
	return isExcluded(rel, o.excludes)
}

// load invokes okf.LoadContext and builds the immutable in-memory projections
// (search corpus, note wrappers, title lookup, and file stamps).
func (o *okfIndex) load(ctx context.Context) error {
	bundle, err := okf.LoadContext(ctx, o.root, okf.LoadOptions{
		Workers:  o.okfWorkers(),
		SkipPath: o.skipPath,
	})
	if err != nil {
		return fmt.Errorf("notes: load okf bundle %s: %w", o.root, err)
	}

	stamps, err := o.walkStamps()
	if err != nil {
		return err
	}

	searchDocs := bundle.SearchDocuments(0)
	notesByPath := make(map[string]*Note, len(bundle.Docs))
	byTitle := make(map[string][]*Note, len(bundle.Docs))

	for _, doc := range bundle.Docs {
		n := projectOKFDocument(bundle, doc, stamps[doc.Path])
		notesByPath[doc.Path] = n

		titleKey := strings.ToLower(strings.TrimSpace(n.Title))
		if titleKey != "" {
			byTitle[titleKey] = append(byTitle[titleKey], n)
		}
		for _, alias := range n.Aliases {
			aKey := strings.ToLower(strings.TrimSpace(alias))
			if aKey != "" && aKey != titleKey {
				byTitle[aKey] = append(byTitle[aKey], n)
			}
		}
	}
	for k := range byTitle {
		sortNotesShortestFirst(byTitle[k])
	}

	o.mu.Lock()
	o.bundle = bundle
	o.searchDocs = searchDocs
	o.stamps = stamps
	o.notesByPath = notesByPath
	o.byTitle = byTitle
	o.mu.Unlock()
	return nil
}

func (o *okfIndex) walkStamps() (map[string]fileStamp, error) {
	stamps := map[string]fileStamp{}
	err := filepath.WalkDir(o.root, func(p string, d fs.DirEntry, werr error) error {
		if werr != nil {
			return werr
		}
		if p == o.root {
			return nil
		}
		name := d.Name()
		// OKF §3.2 excludes all dot-prefixed entries.
		if strings.HasPrefix(name, ".") {
			if d.IsDir() {
				return filepath.SkipDir
			}
			return nil
		}
		rel := relPath(o.root, p)
		if d.IsDir() {
			if o.skipPath(rel, true) {
				return filepath.SkipDir
			}
			return nil
		}
		// Never follow directory symlinks, matching okf.LoadContext.
		if d.Type()&os.ModeSymlink != 0 {
			if targetInfo, serr := os.Stat(p); serr == nil && targetInfo.IsDir() {
				return nil
			}
		}
		if !strings.HasSuffix(strings.ToLower(name), ".md") {
			return nil
		}
		if o.skipPath(rel, false) {
			return nil
		}
		info, ierr := os.Stat(p)
		if ierr != nil {
			return nil
		}
		stamps[rel] = fileStamp{modTime: info.ModTime(), size: info.Size()}
		return nil
	})
	if err != nil {
		return nil, fmt.Errorf("notes: walk %s: %w", o.root, err)
	}
	return stamps, nil
}

func (o *okfIndex) Refresh() error {
	return o.load(context.Background())
}

func (o *okfIndex) MaybeRefresh() error {
	current, err := o.walkStamps()
	if err != nil {
		return err
	}

	o.mu.RLock()
	prev := o.stamps
	changed := len(current) != len(prev)
	if !changed {
		for rel, cur := range current {
			p, ok := prev[rel]
			if !ok || !cur.modTime.Equal(p.modTime) || cur.size != p.size {
				changed = true
				break
			}
		}
	}
	o.mu.RUnlock()

	if !changed {
		return nil
	}
	return o.load(context.Background())
}

func (o *okfIndex) Bundle() *okf.Bundle {
	o.mu.RLock()
	defer o.mu.RUnlock()
	return o.bundle
}

func (o *okfIndex) Keys() []string {
	o.mu.RLock()
	defer o.mu.RUnlock()
	out := make([]string, 0, len(o.notesByPath))
	for k := range o.notesByPath {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

func projectOKFDocument(b *okf.Bundle, doc *okf.Document, st fileStamp) *Note {
	fm := map[string]any{}
	if doc.Frontmatter != nil {
		if m := doc.Frontmatter.ToMap(); m != nil {
			fm = m
		}
	}
	aliases := stringSliceField(fm, "aliases")
	if aliases == nil {
		aliases = []string{}
	}

	// Per OKF v0.3 §4.1, tags come strictly from YAML 1.2 frontmatter.
	tags := []string{}
	if doc.Concept != nil && len(doc.Concept.Tags) > 0 {
		tags = append(tags, doc.Concept.Tags...)
	}

	headings := make([]Heading, 0, len(doc.Scan.Headings))
	for _, h := range doc.Scan.Headings {
		headings = append(headings, Heading{
			Level: h.Level,
			Text:  h.Text,
			Line:  h.Line,
		})
	}

	outEdges := b.DocOutbound[doc.Path]
	links := make([]Link, 0, len(outEdges))
	for _, e := range outEdges {
		links = append(links, Link{
			Target:  e.To,
			Display: e.To,
			Line:    e.Line,
		})
	}

	inEdges := b.DocInbound[doc.Path]
	backlinks := make([]Link, 0, len(inEdges))
	for _, e := range inEdges {
		ctxLine := ""
		if srcDoc := b.DocByPath[e.From]; srcDoc != nil {
			ctxLine = strings.TrimSpace(mdscan.LineText(srcDoc.RawBytes, e.Line))
		}
		backlinks = append(backlinks, Link{
			Target:  doc.Path,
			Source:  e.From,
			Display: e.To,
			Line:    e.Line,
			Context: ctxLine,
		})
	}

	body := ""
	if doc.BodyStart >= 0 && doc.BodyStart <= len(doc.RawBytes) {
		body = string(doc.RawBytes[doc.BodyStart:])
	}
	headerLines := 0
	if doc.BodyStartLine > 1 {
		headerLines = doc.BodyStartLine - 1
	}

	scanCopy := doc.Scan
	return &Note{
		Path:        doc.Path,
		Title:       doc.DisplayTitle(),
		Aliases:     aliases,
		Tags:        tags,
		Frontmatter: fm,
		Headings:    headings,
		Links:       links,
		Backlinks:   backlinks,
		ModTime:     st.modTime,
		Size:        st.size,
		body:        body,
		bodyOffset:  doc.BodyStart,
		headerLines: headerLines,
		rawBytes:    doc.RawBytes,
		mdScan:      &scanCopy,
	}
}

// cleanOKFRef normalizes user/model link references (CommonMark relative paths,
// optional fragments, optional legacy [[brackets]]) before resolving against
// the OKF bundle.
func cleanOKFRef(raw string) string {
	s := strings.TrimSpace(raw)
	s = strings.TrimPrefix(s, "[[")
	s = strings.TrimSuffix(s, "]]")
	if i := strings.Index(s, "|"); i >= 0 {
		s = s[:i]
	}
	if i := strings.Index(s, "#"); i >= 0 {
		s = s[:i]
	}
	s = strings.TrimSpace(s)
	if unescaped, err := url.PathUnescape(s); err == nil {
		s = unescaped
	}
	s = strings.TrimPrefix(s, "./")
	s = strings.TrimPrefix(s, "/")
	return strings.TrimSpace(s)
}

// resolveLocked resolves rawRef under o.mu.RLock, returning the primary path
// and all matching candidate notes (sorted shortest path first).
func (o *okfIndex) resolveLocked(rawRef string) (string, []*Note, error) {
	cleaned := cleanOKFRef(rawRef)
	if cleaned == "" {
		return "", nil, fmt.Errorf("%w: %q", ErrNotFound, rawRef)
	}

	doc, err := o.bundle.ResolveRef(cleaned, okf.ResolveOptions{AllowReserved: true})
	if err == nil && doc != nil {
		primary := o.notesByPath[doc.Path]
		if primary == nil {
			return "", nil, fmt.Errorf("%w: %q", ErrNotFound, rawRef)
		}
		// If the caller passed a bare stem (no slash, no .md) also widen
		// candidates with any title/alias matches so notes_resolve surfaces
		// ambiguity consistently.
		cands := []*Note{primary}
		if !strings.Contains(cleaned, "/") && !strings.HasSuffix(strings.ToLower(cleaned), ".md") {
			seen := map[string]bool{primary.Path: true}
			for _, c := range o.byTitle[strings.ToLower(cleaned)] {
				if !seen[c.Path] {
					seen[c.Path] = true
					cands = append(cands, c)
				}
			}
			sortNotesShortestFirst(cands)
		}
		return primary.Path, cands, nil
	}

	var refErr *okf.RefError
	if errors.As(err, &refErr) && errors.Is(err, okf.ErrRefAmbiguous) && len(refErr.Candidates) > 0 {
		cands := make([]*Note, 0, len(refErr.Candidates))
		for _, p := range refErr.Candidates {
			if n := o.notesByPath[p]; n != nil {
				cands = append(cands, n)
			}
		}
		if len(cands) > 0 {
			sortNotesShortestFirst(cands)
			return cands[0].Path, cands, nil
		}
	}

	// Fall back to case-insensitive title / alias lookup.
	key := strings.ToLower(strings.TrimSuffix(path.Base(cleaned), ".md"))
	if hits := o.byTitle[key]; len(hits) > 0 {
		cands := append([]*Note(nil), hits...)
		sortNotesShortestFirst(cands)
		return cands[0].Path, cands, nil
	}
	if keyFull := strings.ToLower(cleaned); keyFull != key {
		if hits := o.byTitle[keyFull]; len(hits) > 0 {
			cands := append([]*Note(nil), hits...)
			sortNotesShortestFirst(cands)
			return cands[0].Path, cands, nil
		}
	}

	return "", nil, fmt.Errorf("%w: %q", ErrNotFound, rawRef)
}

func (o *okfIndex) Get(name string) (*Note, error) {
	o.mu.RLock()
	defer o.mu.RUnlock()
	resolved, _, err := o.resolveLocked(name)
	if err != nil {
		return nil, err
	}
	n := o.notesByPath[resolved]
	if n == nil {
		return nil, fmt.Errorf("%w: %q", ErrNotFound, name)
	}
	return n, nil
}

func (o *okfIndex) Resolve(link string) (string, []*Note, error) {
	o.mu.RLock()
	defer o.mu.RUnlock()
	return o.resolveLocked(link)
}

func (o *okfIndex) SearchWithTotal(query string, opts SearchOptions) ([]Match, int, error) {
	o.mu.RLock()
	defer o.mu.RUnlock()

	q := strings.TrimSpace(query)
	if q == "" {
		return nil, 0, fmt.Errorf("notes: empty query")
	}
	limit := opts.Limit
	if limit <= 0 {
		limit = 10
	}
	if limit > 50 {
		limit = 50
	}

	sOpts := search.Options{
		Prefix: opts.Prefix,
		Limit:  limit,
	}
	if tag := strings.TrimPrefix(strings.TrimSpace(opts.Tag), "#"); tag != "" {
		sOpts.Tags = []string{tag}
	}
	if len(opts.Where) > 0 {
		sOpts.Filter = func(d search.Document) bool {
			n := o.notesByPath[d.Path]
			if n == nil {
				return false
			}
			return matchesWhere(n.Frontmatter, opts.Where)
		}
	}

	resp := search.Search(o.searchDocs, q, sOpts)
	out := make([]Match, 0, len(resp.Hits))
	for _, h := range resp.Hits {
		out = append(out, Match{
			Path:    h.Path,
			Title:   h.Title,
			Snippet: h.Snippet,
			Line:    h.Line,
			Score:   h.Score,
		})
	}
	return out, resp.Total, nil
}

func (o *okfIndex) Search(query string, opts SearchOptions) ([]Match, error) {
	hits, _, err := o.SearchWithTotal(query, opts)
	return hits, err
}

func (o *okfIndex) SearchTotal(query string, opts SearchOptions) (int, error) {
	_, total, err := o.SearchWithTotal(query, opts)
	return total, err
}

func (o *okfIndex) Backlinks(target string, limit int) ([]Backlink, error) {
	o.mu.RLock()
	defer o.mu.RUnlock()

	resolved, _, err := o.resolveLocked(target)
	if err != nil {
		return nil, err
	}
	if limit <= 0 {
		limit = 50
	}
	edges := o.bundle.DocInbound[resolved]
	out := make([]Backlink, 0, len(edges))
	for _, e := range edges {
		srcDoc := o.bundle.DocByPath[e.From]
		if srcDoc == nil {
			continue
		}
		out = append(out, Backlink{
			Path:    srcDoc.Path,
			Title:   srcDoc.DisplayTitle(),
			Context: strings.TrimSpace(mdscan.LineText(srcDoc.RawBytes, e.Line)),
			Line:    e.Line,
		})
	}
	sort.SliceStable(out, func(i, j int) bool {
		if out[i].Path != out[j].Path {
			return out[i].Path < out[j].Path
		}
		return out[i].Line < out[j].Line
	})
	if len(out) > limit {
		out = out[:limit]
	}
	return out, nil
}

func (o *okfIndex) Tagged(tag string, limit int) ([]*Note, error) {
	o.mu.RLock()
	defer o.mu.RUnlock()

	t := strings.TrimPrefix(strings.TrimSpace(tag), "#")
	if t == "" {
		return nil, fmt.Errorf("notes: empty tag")
	}
	if limit <= 0 {
		limit = 50
	}
	var out []*Note
	for _, c := range o.bundle.Concepts {
		matched := false
		for _, ct := range c.Tags {
			if strings.EqualFold(ct, t) {
				matched = true
				break
			}
		}
		if !matched {
			continue
		}
		if n := o.notesByPath[c.Path]; n != nil {
			out = append(out, n)
		}
	}
	sort.SliceStable(out, func(i, j int) bool {
		if !out[i].ModTime.Equal(out[j].ModTime) {
			return out[i].ModTime.After(out[j].ModTime)
		}
		return out[i].Path < out[j].Path
	})
	if len(out) > limit {
		out = out[:limit]
	}
	return out, nil
}

func (o *okfIndex) Recent(limit int, since time.Duration) []*Note {
	o.mu.RLock()
	defer o.mu.RUnlock()

	if limit <= 0 {
		limit = 10
	}
	cutoff := time.Time{}
	if since > 0 {
		cutoff = time.Now().Add(-since)
	}
	out := make([]*Note, 0, len(o.bundle.Concepts))
	for _, c := range o.bundle.Concepts {
		n := o.notesByPath[c.Path]
		if n == nil {
			continue
		}
		if !cutoff.IsZero() && n.ModTime.Before(cutoff) {
			continue
		}
		out = append(out, n)
	}
	sort.SliceStable(out, func(i, j int) bool {
		if !out[i].ModTime.Equal(out[j].ModTime) {
			return out[i].ModTime.After(out[j].ModTime)
		}
		return out[i].Path < out[j].Path
	})
	if len(out) > limit {
		out = out[:limit]
	}
	return out
}

func (o *okfIndex) Neighbors(name string) (out, in []*Note, unresolved []Link, err error) {
	o.mu.RLock()
	defer o.mu.RUnlock()

	resolved, _, err := o.resolveLocked(name)
	if err != nil {
		return nil, nil, nil, err
	}

	doc := o.bundle.DocByPath[resolved]
	if doc != nil && doc.Kind == okf.DocConcept {
		for _, p := range o.bundle.UniqueOutboundConcepts(resolved, nil) {
			if n := o.notesByPath[p]; n != nil {
				out = append(out, n)
			}
		}
		for _, p := range o.bundle.UniqueInboundConcepts(resolved, nil) {
			if n := o.notesByPath[p]; n != nil {
				in = append(in, n)
			}
		}
	} else {
		seenOut := map[string]bool{}
		for _, e := range o.bundle.DocOutbound[resolved] {
			if seenOut[e.To] {
				continue
			}
			seenOut[e.To] = true
			if n := o.notesByPath[e.To]; n != nil {
				out = append(out, n)
			}
		}
		seenIn := map[string]bool{}
		for _, e := range o.bundle.DocInbound[resolved] {
			if seenIn[e.From] {
				continue
			}
			seenIn[e.From] = true
			if n := o.notesByPath[e.From]; n != nil {
				in = append(in, n)
			}
		}
	}

	sort.SliceStable(out, func(i, j int) bool { return out[i].Path < out[j].Path })
	sort.SliceStable(in, func(i, j int) bool { return in[i].Path < in[j].Path })

	for _, d := range o.bundle.Diagnostics {
		if d.Path != resolved {
			continue
		}
		if d.Code != okf.CodeUnresolvedLink && d.Code != okf.CodeUnresolvedPath {
			continue
		}
		display := d.Message
		if doc != nil {
			for _, ml := range doc.Scan.Links {
				if ml.Line == d.Line && strings.Contains(d.Message, ml.Target) {
					display = ml.Target
					break
				}
			}
		}
		unresolved = append(unresolved, Link{
			Display: display,
			Line:    d.Line,
		})
	}
	return out, in, unresolved, nil
}

func sortNotesShortestFirst(cands []*Note) {
	sort.SliceStable(cands, func(i, j int) bool {
		li, lj := len(cands[i].Path), len(cands[j].Path)
		if li != lj {
			return li < lj
		}
		return cands[i].Path < cands[j].Path
	})
}
