package tools

import (
	"bytes"
	"errors"
	"fmt"
	"os"
	"path"
	"strings"
	"time"

	"github.com/georgebuilds/knopher/frontmatter"
	"github.com/georgebuilds/knopher/mdscan"
	"github.com/georgebuilds/knopher/okf"
)

// prepareOKFWrite validates and normalizes content for an OKF v0.3 bundle
// before any bytes touch disk.
//
// Invariants enforced:
//  1. Reserved filenames (OKF §3.1, §8, §9): subdirectory */index.md and any
//     log.md reject frontmatter (citing okf/subdir-index-frontmatter and
//     okf/log-frontmatter); root index.md requires quoted string okf_version
//     and preserves omitted x-* and license keys on overwrite.
//  2. Create / new-file synthesis: non-reserved .md files without frontmatter
//     receive a minimal YAML 1.2 header (type: "Note", title, status: "stable",
//     generated: {by: "agent:carlos", at: "<RFC3339 UTC>"}).
//  3. Overwrite preservation: overwriting an existing concept preserves omitted
//     provenance/extension keys (x-*, verified, sources, stale_after,
//     superseded_by, aliases) and refreshes generated.at via frontmatter.SpliceScalar.
//  4. Wikilink guard: unescaped [[...]] wikilinks outside code blocks / spans
//     are rejected with an actionable CommonMark link hint.
func prepareOKFWrite(relPath, target, rawContent, mode string, now time.Time) (string, error) {
	rel := path.Clean(strings.TrimPrefix(relPath, "/"))
	base := path.Base(rel)
	raw := []byte(rawContent)
	ts := now.UTC().Format(time.RFC3339)

	// 1. Reserved log.md (any depth) and subdirectory */index.md must never
	// carry YAML frontmatter.
	if base == "log.md" {
		if hasLeadingFrontmatterFence(raw) {
			return "", fmt.Errorf("notes_write: %s: %s: log.md must not have YAML frontmatter", rel, okf.CodeLogFrontmatter)
		}
		if err := checkOKFWikilinks(rel, raw, 0, 1); err != nil {
			return "", err
		}
		return validateOKFDocumentBytes(rel, raw, now, false)
	}
	if base == "index.md" && rel != "index.md" {
		if hasLeadingFrontmatterFence(raw) {
			return "", fmt.Errorf("notes_write: %s: %s: subdirectory index.md must not have YAML frontmatter", rel, okf.CodeSubdirIndexFrontmatter)
		}
		if err := checkOKFWikilinks(rel, raw, 0, 1); err != nil {
			return "", err
		}
		return validateOKFDocumentBytes(rel, raw, now, false)
	}

	// Root bundle index.md requires quoted string okf_version and preserves
	// omitted x-* and license keys on overwrite.
	if rel == "index.md" {
		fmDoc, err := frontmatter.Parse(raw)
		if err != nil {
			return "", formatFrontmatterErr(rel, err)
		}
		if !fmDoc.HasFrontmatter || fmDoc.Root == nil {
			return "", fmt.Errorf("notes_write: %s: root index.md requires YAML 1.2 frontmatter with quoted okf_version: \"0.3\"", rel)
		}
		verNode := fmDoc.Root.Get("okf_version")
		verStr, ok := "", false
		if verNode != nil {
			verStr, ok = verNode.AsString()
		}
		if !ok || strings.TrimSpace(verStr) == "" {
			return "", fmt.Errorf("notes_write: %s: root index.md requires quoted string okf_version (e.g. okf_version: \"0.3\")", rel)
		}
		finalBytes := raw
		if mode == "overwrite" {
			if existingRaw, rerr := os.ReadFile(target); rerr == nil {
				if merged, merr := mergePreservedFrontmatterKeys(existingRaw, finalBytes, isRootIndexPreservedKey); merr == nil {
					finalBytes = merged
				}
			}
		}
		finalDoc, err := frontmatter.Parse(finalBytes)
		if err != nil {
			return "", formatFrontmatterErr(rel, err)
		}
		if err := checkOKFWikilinks(rel, finalBytes, finalDoc.BodyStart, finalDoc.BodyStartLine); err != nil {
			return "", err
		}
		return validateOKFDocumentBytes(rel, finalBytes, now, false)
	}

	// Non-reserved concept Markdown file.
	var existingRaw []byte
	hasExisting := false
	if mode == "overwrite" {
		if b, err := os.ReadFile(target); err == nil {
			existingRaw = b
			hasExisting = true
		}
	}

	var finalBytes []byte
	if hasExisting {
		var err error
		finalBytes, err = mergeConceptOverwrite(rel, existingRaw, raw, ts)
		if err != nil {
			return "", err
		}
	} else {
		var err error
		finalBytes, err = prepareNewConcept(rel, raw, ts)
		if err != nil {
			return "", err
		}
	}

	finalDoc, err := frontmatter.Parse(finalBytes)
	if err != nil {
		return "", formatFrontmatterErr(rel, err)
	}
	if err := checkOKFWikilinks(rel, finalBytes, finalDoc.BodyStart, finalDoc.BodyStartLine); err != nil {
		return "", err
	}
	return validateOKFDocumentBytes(rel, finalBytes, now, true)
}

func prepareNewConcept(rel string, raw []byte, ts string) ([]byte, error) {
	if !hasLeadingFrontmatterFence(raw) {
		title := inferConceptTitle(rel, string(raw))
		header, err := frontmatter.FormatHeader([]frontmatter.HeaderField{
			{Key: "type", Value: "Note"},
			{Key: "title", Value: title},
			{Key: "status", Value: "stable"},
			{Key: "generated", Value: []frontmatter.HeaderField{
				{Key: "by", Value: "agent:carlos"},
				{Key: "at", Value: ts},
			}},
		})
		if err != nil {
			return nil, fmt.Errorf("notes_write: format frontmatter: %w", err)
		}
		body := strings.TrimLeft(string(raw), "\r\n")
		var out bytes.Buffer
		out.Write(header)
		out.WriteByte('\n')
		out.WriteString(body)
		return out.Bytes(), nil
	}
	if _, err := frontmatter.Parse(raw); err != nil {
		return nil, formatFrontmatterErr(rel, err)
	}
	return raw, nil
}

func mergeConceptOverwrite(rel string, existingRaw, incomingRaw []byte, ts string) ([]byte, error) {
	existingFM, existingErr := frontmatter.Parse(existingRaw)
	existingValid := existingErr == nil && existingFM.HasFrontmatter && existingFM.Root != nil

	// Caller supplied body without frontmatter: preserve existing frontmatter
	// byte-for-byte and refresh generated.at via frontmatter.SpliceScalar.
	if !hasLeadingFrontmatterFence(incomingRaw) {
		if !existingValid {
			return prepareNewConcept(rel, incomingRaw, ts)
		}
		headerOnly := append([]byte(nil), existingRaw[:existingFM.BodyStart]...)
		patched, err := refreshGeneratedTimestamp(headerOnly, ts)
		if err != nil {
			return nil, fmt.Errorf("notes_write: splice frontmatter: %w", err)
		}
		body := strings.TrimLeft(string(incomingRaw), "\r\n")
		var out bytes.Buffer
		out.Write(patched)
		if !bytes.HasSuffix(patched, []byte("\n\n")) {
			if !bytes.HasSuffix(patched, []byte("\n")) {
				out.WriteByte('\n')
			}
			out.WriteByte('\n')
		}
		out.WriteString(body)
		return out.Bytes(), nil
	}

	// Caller supplied frontmatter: validate it first.
	incomingFM, err := frontmatter.Parse(incomingRaw)
	if err != nil {
		return nil, formatFrontmatterErr(rel, err)
	}
	if !existingValid {
		return incomingRaw, nil
	}

	// Only use the SpliceScalar byte-range fast path when:
	//  - every incoming key is a top-level string scalar with no '.' in its name
	//    (SpliceScalar interprets '.' as a nested path separator),
	//  - no existing non-preserved key (e.g. tags, status, description) was
	//    removed by the caller,
	//  - existing frontmatter is a block mapping (not a flow mapping), and
	//  - at least one preserved key was omitted so byte-range patching adds value.
	if allSafeSpliceScalars(incomingFM.Root) &&
		!hasRemovedNonPreservedKey(existingFM.Root, incomingFM.Root, isConceptPreservedKey) &&
		!isFlowRootMapping(existingRaw, existingFM) &&
		hasAnyOmittedPreservedKey(existingFM.Root, incomingFM.Root, isConceptPreservedKey) {
		patched := append([]byte(nil), existingRaw[:existingFM.BodyStart]...)
		for _, entry := range incomingFM.Root.Entries {
			val, _ := entry.Value.AsString()
			var serr error
			patched, serr = frontmatter.SpliceScalar(patched, entry.Key, val)
			if serr != nil {
				return nil, fmt.Errorf("notes_write: splice %s: %w", entry.Key, serr)
			}
		}
		if incomingFM.Root.Get("generated") == nil {
			patched, err = refreshGeneratedTimestamp(patched, ts)
			if err != nil {
				return nil, fmt.Errorf("notes_write: refresh generated.at: %w", err)
			}
		}
		body := incomingRaw[incomingFM.BodyStart:]
		var out bytes.Buffer
		out.Write(patched)
		if len(body) > 0 && !bytes.HasSuffix(patched, []byte("\n")) && !bytes.HasPrefix(body, []byte("\n")) {
			out.WriteByte('\n')
		}
		out.Write(body)
		return out.Bytes(), nil
	}

	// General case: splice any omitted preserved blocks (x-*, verified,
	// sources, stale_after, superseded_by, aliases) from existingRaw into
	// incomingRaw, and refresh generated.at when not explicitly updated.
	merged, err := mergePreservedFrontmatterKeys(existingRaw, incomingRaw, isConceptPreservedKey)
	if err != nil {
		return nil, err
	}
	if incomingFM.Root.Get("generated") == nil {
		if existingFM.Root.Get("generated") != nil {
			if withGen, merr := mergePreservedFrontmatterKeys(existingRaw, merged, func(k string) bool { return k == "generated" }); merr == nil {
				merged = withGen
			}
		}
		if refreshed, rerr := refreshGeneratedTimestamp(merged, ts); rerr == nil {
			merged = refreshed
		}
	}
	return merged, nil
}

func refreshGeneratedTimestamp(docBytes []byte, ts string) ([]byte, error) {
	doc, err := frontmatter.Parse(docBytes)
	if err != nil || !doc.HasFrontmatter || doc.Root == nil {
		return docBytes, err
	}
	if gen := doc.Root.Get("generated"); gen != nil {
		switch gen.Kind {
		case frontmatter.KindMapping:
			return frontmatter.SpliceScalar(docBytes, "generated.at", ts)
		case frontmatter.KindNull:
			// Leave explicit null untouched rather than failing SpliceScalar.
			return docBytes, nil
		default:
			// Valid empty values such as `generated: []` are absent per OKF §11.2
			// and must not fail SpliceScalar.
			if gen.IsEmpty() {
				return docBytes, nil
			}
			return docBytes, nil
		}
	}
	if isFlowRootMapping(docBytes, doc) {
		return rebuildHeaderWithField(docBytes, doc, frontmatter.HeaderField{
			Key: "generated",
			Value: []frontmatter.HeaderField{
				{Key: "by", Value: "agent:carlos"},
				{Key: "at", Value: ts},
			},
		})
	}
	line := fmt.Sprintf("generated: { by: %s, at: %s }\n", frontmatter.QuoteString("agent:carlos"), frontmatter.QuoteString(ts))
	return insertBeforeClosingFence(docBytes, doc.EndLine, []byte(line))
}

func isConceptPreservedKey(key string) bool {
	if strings.HasPrefix(key, "x-") {
		return true
	}
	switch key {
	case "verified", "sources", "stale_after", "superseded_by", "aliases":
		return true
	}
	return false
}

func isRootIndexPreservedKey(key string) bool {
	return key == "license" || strings.HasPrefix(key, "x-")
}

func allSafeSpliceScalars(root *frontmatter.Node) bool {
	if root == nil || root.Kind != frontmatter.KindMapping {
		return false
	}
	for _, e := range root.Entries {
		if strings.Contains(e.Key, ".") {
			return false
		}
		if e.Value == nil {
			return false
		}
		if _, ok := e.Value.AsString(); !ok {
			return false
		}
	}
	return true
}

func hasRemovedNonPreservedKey(existing, incoming *frontmatter.Node, keep func(string) bool) bool {
	if existing == nil || incoming == nil {
		return false
	}
	for _, e := range existing.Entries {
		if e.Key == "generated" || keep(e.Key) {
			continue
		}
		if incoming.Get(e.Key) == nil {
			return true
		}
	}
	return false
}

func hasAnyOmittedPreservedKey(existing, incoming *frontmatter.Node, keep func(string) bool) bool {
	if existing == nil || incoming == nil {
		return false
	}
	for _, e := range existing.Entries {
		if keep(e.Key) && incoming.Get(e.Key) == nil {
			return true
		}
	}
	return false
}

// isFlowRootMapping reports whether fm's YAML block begins with a flow mapping
// `{ ... }` rather than standard block key: value lines.
func isFlowRootMapping(raw []byte, fm frontmatter.Document) bool {
	if !fm.HasFrontmatter || fm.BodyStart <= 0 || fm.BodyStart > len(raw) {
		return false
	}
	header := raw[:fm.BodyStart]
	nl := bytes.IndexByte(header, '\n')
	if nl < 0 {
		return false
	}
	rest := header[nl+1:]
	for _, line := range bytes.Split(rest, []byte("\n")) {
		trimmed := bytes.TrimSpace(line)
		if len(trimmed) == 0 || bytes.HasPrefix(trimmed, []byte("#")) {
			continue
		}
		return bytes.HasPrefix(trimmed, []byte("{"))
	}
	return false
}

// mergePreservedFrontmatterKeys copies omitted keys matching keep(key) from
// existingRaw into incomingRaw. When either root uses a flow mapping, omitted
// keys are serialized via frontmatter.FormatHeader so single-line `{ ... }`
// frontmatter never drops or corrupts preserved entries.
func mergePreservedFrontmatterKeys(existingRaw, incomingRaw []byte, keep func(string) bool) ([]byte, error) {
	existingFM, err := frontmatter.Parse(existingRaw)
	if err != nil || !existingFM.HasFrontmatter || existingFM.Root == nil {
		return incomingRaw, nil
	}
	incomingFM, err := frontmatter.Parse(incomingRaw)
	if err != nil || !incomingFM.HasFrontmatter || incomingFM.Root == nil {
		return incomingRaw, err
	}

	var omitted []frontmatter.MapEntry
	for _, entry := range existingFM.Root.Entries {
		if keep(entry.Key) && incomingFM.Root.Get(entry.Key) == nil {
			omitted = append(omitted, entry)
		}
	}
	if len(omitted) == 0 {
		return incomingRaw, nil
	}

	// If incoming itself is a flow mapping, rebuild the whole header cleanly via
	// frontmatter.FormatHeader so we never append block lines after `{ ... }`.
	if isFlowRootMapping(incomingRaw, incomingFM) {
		fields := entriesToHeaderFields(incomingFM.Root.Entries)
		fields = append(fields, entriesToHeaderFields(omitted)...)
		header, ferr := frontmatter.FormatHeader(fields)
		if ferr != nil {
			return nil, fmt.Errorf("notes_write: format merged frontmatter: %w", ferr)
		}
		body := incomingRaw[incomingFM.BodyStart:]
		var out bytes.Buffer
		out.Write(header)
		if len(body) > 0 && !bytes.HasPrefix(body, []byte("\n")) {
			out.WriteByte('\n')
		}
		out.Write(body)
		return out.Bytes(), nil
	}

	// If existing is a flow mapping, serialize omitted keys via FormatHeader
	// instead of line-range slicing (all keys share one line in a flow mapping).
	if isFlowRootMapping(existingRaw, existingFM) {
		block, ferr := formatHeaderBodyOnly(entriesToHeaderFields(omitted))
		if ferr != nil {
			return nil, fmt.Errorf("notes_write: format preserved keys: %w", ferr)
		}
		return insertBeforeClosingFence(incomingRaw, incomingFM.EndLine, block)
	}

	var toInsert bytes.Buffer
	for i, entry := range existingFM.Root.Entries {
		if !keep(entry.Key) || incomingFM.Root.Get(entry.Key) != nil {
			continue
		}
		endLine := existingFM.EndLine
		if i+1 < len(existingFM.Root.Entries) {
			endLine = existingFM.Root.Entries[i+1].KeyLine
		}
		block := extractLineRange(existingRaw, entry.KeyLine, endLine)
		if len(block) == 0 {
			formatted, ferr := formatHeaderBodyOnly(entriesToHeaderFields([]frontmatter.MapEntry{entry}))
			if ferr != nil {
				return nil, fmt.Errorf("notes_write: format preserved key %s: %w", entry.Key, ferr)
			}
			block = formatted
		}
		toInsert.Write(block)
		if !bytes.HasSuffix(block, []byte("\n")) {
			toInsert.WriteByte('\n')
		}
	}
	if toInsert.Len() == 0 {
		return incomingRaw, nil
	}
	return insertBeforeClosingFence(incomingRaw, incomingFM.EndLine, toInsert.Bytes())
}

func rebuildHeaderWithField(raw []byte, fm frontmatter.Document, extra frontmatter.HeaderField) ([]byte, error) {
	fields := entriesToHeaderFields(fm.Root.Entries)
	fields = append(fields, extra)
	header, err := frontmatter.FormatHeader(fields)
	if err != nil {
		return nil, err
	}
	body := raw[fm.BodyStart:]
	var out bytes.Buffer
	out.Write(header)
	if len(body) > 0 && !bytes.HasPrefix(body, []byte("\n")) {
		out.WriteByte('\n')
	}
	out.Write(body)
	return out.Bytes(), nil
}

func formatHeaderBodyOnly(fields []frontmatter.HeaderField) ([]byte, error) {
	full, err := frontmatter.FormatHeader(fields)
	if err != nil {
		return nil, err
	}
	trimmed := bytes.TrimPrefix(full, []byte("---\n"))
	if idx := bytes.LastIndex(trimmed, []byte("\n---\n")); idx >= 0 {
		trimmed = trimmed[:idx+1]
	} else {
		trimmed = bytes.TrimSuffix(trimmed, []byte("---\n"))
	}
	return trimmed, nil
}

func entriesToHeaderFields(entries []frontmatter.MapEntry) []frontmatter.HeaderField {
	fields := make([]frontmatter.HeaderField, 0, len(entries))
	for _, e := range entries {
		fields = append(fields, frontmatter.HeaderField{
			Key:   e.Key,
			Value: nodeToHeaderValue(e.Value),
		})
	}
	return fields
}

func nodeToHeaderValue(n *frontmatter.Node) any {
	if n == nil {
		return nil
	}
	switch n.Kind {
	case frontmatter.KindNull:
		return nil
	case frontmatter.KindScalar:
		switch n.ScalarKind {
		case frontmatter.ScalarBool:
			return n.BoolVal
		case frontmatter.ScalarInt:
			return n.IntVal
		case frontmatter.ScalarFloat:
			return n.FloatVal
		default:
			return n.Value
		}
	case frontmatter.KindSequence:
		items := make([]any, 0, len(n.Items))
		for _, item := range n.Items {
			items = append(items, nodeToHeaderValue(item))
		}
		return items
	case frontmatter.KindMapping:
		return entriesToHeaderFields(n.Entries)
	default:
		return nil
	}
}

// extractLineRange returns bytes covering 1-based lines [startLine, endLine).
func extractLineRange(src []byte, startLine, endLine int) []byte {
	if startLine <= 0 || endLine <= startLine {
		return nil
	}
	line := 1
	startOff := -1
	endOff := len(src)
	for i := 0; i < len(src); i++ {
		if line == startLine && startOff < 0 {
			startOff = i
		}
		if line == endLine {
			endOff = i
			break
		}
		if src[i] == '\n' {
			line++
		}
	}
	if startOff < 0 {
		return nil
	}
	return src[startOff:endOff]
}

// insertBeforeClosingFence inserts payload immediately before 1-based line
// closeLine (the closing `---` fence of a frontmatter block).
func insertBeforeClosingFence(src []byte, closeLine int, payload []byte) ([]byte, error) {
	if closeLine <= 1 {
		return nil, errors.New("frontmatter closing fence line out of range")
	}
	line := 1
	insertOff := -1
	for i := 0; i < len(src); i++ {
		if line == closeLine {
			insertOff = i
			break
		}
		if src[i] == '\n' {
			line++
		}
	}
	if insertOff < 0 {
		return nil, errors.New("could not locate frontmatter closing fence")
	}
	out := make([]byte, 0, len(src)+len(payload))
	out = append(out, src[:insertOff]...)
	if insertOff > 0 && src[insertOff-1] != '\n' {
		out = append(out, '\n')
	}
	out = append(out, payload...)
	out = append(out, src[insertOff:]...)
	return out, nil
}

func validateOKFDocumentBytes(rel string, raw []byte, now time.Time, requireConcept bool) (string, error) {
	doc, diags := okf.ParseDocumentBytes(rel, raw, okf.ParseOptions{
		VersionMode: okf.Version03,
		AsOf:        now,
	})
	var errs []string
	for _, d := range diags {
		if d.Severity == okf.SeverityError {
			if d.Line > 0 {
				errs = append(errs, fmt.Sprintf("%s:%d [%s] %s", d.Path, d.Line, d.Code, d.Message))
			} else {
				errs = append(errs, fmt.Sprintf("%s [%s] %s", d.Path, d.Code, d.Message))
			}
		}
	}
	if len(errs) > 0 {
		return "", fmt.Errorf("notes_write: OKF v0.3 validation failed: %s", strings.Join(errs, "; "))
	}
	if requireConcept && (doc == nil || doc.Kind != okf.DocConcept) {
		return "", fmt.Errorf("notes_write: %s: OKF v0.3 concept requires a non-empty string \"type\" field in YAML 1.2 frontmatter", rel)
	}
	return string(raw), nil
}

func formatFrontmatterErr(rel string, err error) error {
	var pe *frontmatter.ParseError
	if errors.As(err, &pe) {
		if pe.Line > 0 {
			return fmt.Errorf("notes_write: %s:%d [%s] %s", rel, pe.Line, pe.Code, pe.Message)
		}
		return fmt.Errorf("notes_write: %s [%s] %s", rel, pe.Code, pe.Message)
	}
	return fmt.Errorf("notes_write: %s: %v", rel, err)
}

func hasLeadingFrontmatterFence(src []byte) bool {
	s := src
	if bytes.HasPrefix(s, []byte{0xEF, 0xBB, 0xBF}) {
		s = s[3:]
	}
	if !bytes.HasPrefix(s, []byte("---")) {
		return false
	}
	rest := s[3:]
	for len(rest) > 0 && (rest[0] == ' ' || rest[0] == '\t') {
		rest = rest[1:]
	}
	return len(rest) == 0 || rest[0] == '\n' || rest[0] == '\r'
}

func inferConceptTitle(rel, body string) string {
	for _, line := range strings.Split(body, "\n") {
		trimmed := strings.TrimSpace(line)
		if strings.HasPrefix(trimmed, "# ") {
			if t := strings.TrimSpace(strings.TrimPrefix(trimmed, "# ")); t != "" {
				return t
			}
		}
	}
	stem := strings.TrimSuffix(path.Base(rel), path.Ext(rel))
	stem = strings.ReplaceAll(stem, "-", " ")
	stem = strings.ReplaceAll(stem, "_", " ")
	stem = strings.TrimSpace(stem)
	if stem == "" {
		return "Note"
	}
	return stem
}

// checkOKFWikilinks rejects unescaped [[wikilinks]] outside fenced code blocks,
// indented code blocks, and inline code spans.
func checkOKFWikilinks(rel string, src []byte, bodyStart, bodyStartLine int) error {
	if bodyStart < 0 || bodyStart >= len(src) {
		return nil
	}
	if bodyStartLine <= 0 {
		bodyStartLine = 1
	}
	scan := mdscan.Scan(src, bodyStart, bodyStartLine)
	if wl, line, found := findUnescapedWikilink(src, bodyStart, bodyStartLine, scan.CodeBlocks); found {
		return fmt.Errorf(
			"notes_write: %s:%d: wikilink %s is not valid in OKF v0.3; use standard relative CommonMark links such as [Label](./target.md)",
			rel, line, wl,
		)
	}
	return nil
}

// findUnescapedWikilink scans src[bodyStart:] for any unescaped [[...]] outside
// fenced code blocks, indented code lines, and inline backtick code spans.
func findUnescapedWikilink(src []byte, bodyStart, bodyStartLine int, blocks []mdscan.CodeBlock) (string, int, bool) {
	inFencedBlock := func(off int) bool {
		for _, b := range blocks {
			if off >= b.StartByte && off < b.EndByte {
				return true
			}
		}
		return false
	}

	line := bodyStartLine
	i := bodyStart
	for i < len(src) {
		lineStart := i
		lineEnd := i
		for lineEnd < len(src) && src[lineEnd] != '\n' {
			lineEnd++
		}
		if !inFencedBlock(lineStart) {
			rawLine := src[lineStart:lineEnd]
			// Skip 4-space or tab indented code lines.
			if !bytes.HasPrefix(rawLine, []byte("    ")) && !bytes.HasPrefix(rawLine, []byte("\t")) {
				if wl, ok := findWikilinkInLine(rawLine); ok {
					return wl, line, true
				}
			}
		}
		if lineEnd < len(src) {
			i = lineEnd + 1
			line++
		} else {
			break
		}
	}
	return "", 0, false
}

// findWikilinkInLine scans a single non-code Markdown line for unescaped [[...]],
// skipping inline backtick code spans.
func findWikilinkInLine(line []byte) (string, bool) {
	inCode := 0
	for i := 0; i < len(line); i++ {
		if line[i] == '\\' && inCode == 0 && i+1 < len(line) {
			i++
			continue
		}
		if line[i] == '`' {
			ticks := 0
			for i+ticks < len(line) && line[i+ticks] == '`' {
				ticks++
			}
			if inCode == 0 {
				inCode = ticks
			} else if inCode == ticks {
				inCode = 0
			}
			i += ticks - 1
			continue
		}
		if inCode > 0 {
			continue
		}
		if i+1 < len(line) && line[i] == '[' && line[i+1] == '[' {
			if end := bytes.Index(line[i+2:], []byte("]]")); end > 0 {
				return string(line[i : i+2+end+2]), true
			}
		}
	}
	return "", false
}
