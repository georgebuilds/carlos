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
		patched, err := refreshGeneratedTimestamp(headerOnly, existingFM.Root, ts)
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

	// If every key in the incoming frontmatter is a top-level string scalar
	// (no complex sequences/maps), splice each updated scalar directly onto
	// existingRaw[:existingFM.BodyStart] so comments, key order, and omitted
	// extension/provenance keys stay intact byte-for-byte.
	if allTopLevelStringScalars(incomingFM.Root) && hasAnyOmittedPreservedKey(existingFM.Root, incomingFM.Root, isConceptPreservedKey) {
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
			patched, err = refreshGeneratedTimestamp(patched, existingFM.Root, ts)
			if err != nil {
				return nil, fmt.Errorf("notes_write: refresh generated.at: %w", err)
			}
		}
		body := incomingRaw[incomingFM.BodyStart:]
		var out bytes.Buffer
		out.Write(patched)
		out.Write(body)
		return out.Bytes(), nil
	}

	// General case: splice any omitted preserved blocks (x-*, verified,
	// sources, stale_after, superseded_by, aliases) verbatim from existingRaw
	// into incomingRaw, and refresh generated.at when not explicitly updated.
	merged, err := mergePreservedFrontmatterKeys(existingRaw, incomingRaw, isConceptPreservedKey)
	if err != nil {
		return nil, err
	}
	if incomingFM.Root.Get("generated") == nil {
		mergedDoc, perr := frontmatter.Parse(merged)
		if perr == nil && mergedDoc.HasFrontmatter && mergedDoc.Root != nil {
			if existingFM.Root.Get("generated") != nil {
				// Preserve existing generated block if present before updating at.
				if withGen, merr := mergePreservedFrontmatterKeys(existingRaw, merged, func(k string) bool { return k == "generated" }); merr == nil {
					merged = withGen
				}
			}
			if refreshed, rerr := refreshGeneratedTimestamp(merged, existingFM.Root, ts); rerr == nil {
				merged = refreshed
			}
		}
	}
	return merged, nil
}

func refreshGeneratedTimestamp(docBytes []byte, root *frontmatter.Node, ts string) ([]byte, error) {
	if root != nil && root.Get("generated") != nil {
		return frontmatter.SpliceScalar(docBytes, "generated.at", ts)
	}
	// If generated does not exist yet, insert a flow mapping entry before the
	// closing --- fence so SpliceScalar can target it cleanly.
	doc, err := frontmatter.Parse(docBytes)
	if err != nil || !doc.HasFrontmatter {
		return docBytes, err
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

func allTopLevelStringScalars(root *frontmatter.Node) bool {
	if root == nil || root.Kind != frontmatter.KindMapping {
		return false
	}
	for _, e := range root.Entries {
		if e.Value == nil {
			return false
		}
		if _, ok := e.Value.AsString(); !ok {
			return false
		}
	}
	return true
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

// mergePreservedFrontmatterKeys copies raw YAML key blocks for keys matching
// keep(key) that exist in existingRaw but were omitted in incomingRaw.
func mergePreservedFrontmatterKeys(existingRaw, incomingRaw []byte, keep func(string) bool) ([]byte, error) {
	existingFM, err := frontmatter.Parse(existingRaw)
	if err != nil || !existingFM.HasFrontmatter || existingFM.Root == nil {
		return incomingRaw, nil
	}
	incomingFM, err := frontmatter.Parse(incomingRaw)
	if err != nil || !incomingFM.HasFrontmatter || incomingFM.Root == nil {
		return incomingRaw, err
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
		if len(block) > 0 {
			toInsert.Write(block)
			if !bytes.HasSuffix(block, []byte("\n")) {
				toInsert.WriteByte('\n')
			}
		}
	}
	if toInsert.Len() == 0 {
		return incomingRaw, nil
	}
	return insertBeforeClosingFence(incomingRaw, incomingFM.EndLine, toInsert.Bytes())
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
