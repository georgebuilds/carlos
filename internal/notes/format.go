package notes

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"

	"github.com/georgebuilds/knopher/frontmatter"
)

// Supported vault formats.
const (
	FormatOKF      = "okf"
	FormatObsidian = "obsidian"
)

// VaultInspection summarizes the non-destructive on-disk probe of a candidate
// notes directory. Used by onboarding and CLI diagnostics.
type VaultInspection struct {
	Path           string
	Exists         bool
	Empty          bool
	Format         string
	HasOKFIndex    bool
	HasObsidianDir bool
	HasMarkdown    bool
}

// ResolveVaultFormat resolves the effective vault format ("okf" or "obsidian")
// using a deterministic four-step rule:
//
//  1. Explicit config value ("okf" or "obsidian") wins; any other non-empty
//     value returns an error.
//  2. If root index.md declares a non-empty okf_version in YAML 1.2 frontmatter,
//     resolve to "okf".
//  3. Otherwise, if absRoot contains .obsidian/ or at least one non-dot .md
//     file, resolve to "obsidian" to protect existing vaults non-destructively.
//  4. Otherwise (empty or brand-new directory), resolve to "okf".
func ResolveVaultFormat(cfgFormat, absRoot string) (string, error) {
	f := strings.TrimSpace(cfgFormat)
	switch f {
	case FormatOKF, FormatObsidian:
		return f, nil
	case "":
		insp, err := InspectVaultDir(absRoot)
		if err != nil {
			return "", err
		}
		return insp.Format, nil
	default:
		return "", fmt.Errorf("notes: unsupported vault format %q (want %q or %q)", cfgFormat, FormatOKF, FormatObsidian)
	}
}

// ResolveExternalVaultFormat resolves the format for arbitrary external vaults
// queried via obsidian_* tools. External paths stay in Obsidian mode unless
// their root index.md explicitly declares okf_version.
func ResolveExternalVaultFormat(absRoot string) string {
	if hasOKFVersionIndex(absRoot) {
		return FormatOKF
	}
	return FormatObsidian
}

// InspectVaultDir probes absRoot without creating or modifying any files.
func InspectVaultDir(absRoot string) (VaultInspection, error) {
	insp := VaultInspection{
		Path:   absRoot,
		Format: FormatOKF,
	}
	if strings.TrimSpace(absRoot) == "" {
		insp.Empty = true
		return insp, nil
	}
	info, err := os.Stat(absRoot)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			insp.Empty = true
			return insp, nil
		}
		return insp, fmt.Errorf("notes: stat %s: %w", absRoot, err)
	}
	if !info.IsDir() {
		return insp, fmt.Errorf("notes: %s is not a directory", absRoot)
	}
	insp.Exists = true

	entries, err := os.ReadDir(absRoot)
	if err != nil {
		return insp, fmt.Errorf("notes: read dir %s: %w", absRoot, err)
	}
	if len(entries) == 0 {
		insp.Empty = true
		insp.Format = FormatOKF
		return insp, nil
	}

	if hasOKFVersionIndex(absRoot) {
		insp.HasOKFIndex = true
		insp.Format = FormatOKF
		return insp, nil
	}

	if obsInfo, err := os.Stat(filepath.Join(absRoot, ".obsidian")); err == nil && obsInfo.IsDir() {
		insp.HasObsidianDir = true
		insp.Format = FormatObsidian
		return insp, nil
	}

	foundMD := false
	_ = filepath.WalkDir(absRoot, func(p string, d fs.DirEntry, werr error) error {
		if werr != nil {
			return nil
		}
		if p == absRoot {
			return nil
		}
		name := d.Name()
		if strings.HasPrefix(name, ".") {
			if d.IsDir() {
				return filepath.SkipDir
			}
			return nil
		}
		if !d.IsDir() && strings.HasSuffix(strings.ToLower(name), ".md") {
			foundMD = true
			return fs.SkipAll
		}
		return nil
	})
	if foundMD {
		insp.HasMarkdown = true
		insp.Format = FormatObsidian
		return insp, nil
	}

	// Non-empty directory with no .obsidian/ and no .md files defaults to OKF.
	insp.Format = FormatOKF
	return insp, nil
}

// hasOKFVersionIndex reports whether absRoot/index.md exists and declares a
// non-empty okf_version key in its YAML 1.2 frontmatter.
func hasOKFVersionIndex(absRoot string) bool {
	raw, err := os.ReadFile(filepath.Join(absRoot, "index.md"))
	if err != nil {
		return false
	}
	doc, err := frontmatter.Parse(raw)
	if err != nil || !doc.HasFrontmatter || doc.Root == nil {
		return false
	}
	v := doc.Root.Get("okf_version")
	return v != nil && !v.IsEmpty()
}

// ScaffoldOKFBundle initializes an empty or brand-new directory with a valid
// OKF v0.3 bundle layout:
//
//   - index.md          (YAML 1.2 frontmatter with quoted okf_version: "0.3")
//   - log.md            (frontmatter-free chronological change log)
//   - personal/index.md (frontmatter-free index for the default personal frame)
//
// If absRoot already contains any entries, ScaffoldOKFBundle is a non-destructive
// no-op and returns (false, nil).
func ScaffoldOKFBundle(absRoot string) (bool, error) {
	if strings.TrimSpace(absRoot) == "" {
		return false, ErrNoVaultConfigured
	}
	if err := os.MkdirAll(absRoot, 0o700); err != nil {
		return false, fmt.Errorf("notes: mkdir %s: %w", absRoot, err)
	}
	entries, err := os.ReadDir(absRoot)
	if err != nil {
		return false, fmt.Errorf("notes: read dir %s: %w", absRoot, err)
	}
	if len(entries) > 0 {
		return false, nil
	}

	header, err := frontmatter.FormatHeader([]frontmatter.HeaderField{
		{Key: "okf_version", Value: "0.3"},
		{Key: "title", Value: "Notes"},
		{Key: "description", Value: "Personal knowledge bundle managed by carlos."},
	})
	if err != nil {
		return false, fmt.Errorf("notes: format root index header: %w", err)
	}

	rootIndex := string(header) + "\n# Notes\n\n- [Personal](./personal/index.md)\n- [Log](./log.md)\n"
	rootLog := "# Log\n\nChronological log of significant knowledge changes.\n"
	personalIndex := "# Personal\n\nNotes for the personal frame.\n"

	files := []struct {
		rel     string
		content string
	}{
		{"index.md", rootIndex},
		{"log.md", rootLog},
		{filepath.Join("personal", "index.md"), personalIndex},
	}
	for _, f := range files {
		target := filepath.Join(absRoot, f.rel)
		if err := writeFileAtomic(target, []byte(f.content), 0o644); err != nil {
			return false, err
		}
	}
	return true, nil
}

// writeFileAtomic writes data to target using a unique temp file + chmod +
// fsync + atomic rename so concurrent writers never collide on a shared tmp path.
func writeFileAtomic(target string, data []byte, perm os.FileMode) error {
	dir := filepath.Dir(target)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return fmt.Errorf("notes: mkdir %s: %w", dir, err)
	}
	f, err := os.CreateTemp(dir, "."+filepath.Base(target)+".tmp-*")
	if err != nil {
		return fmt.Errorf("notes: create tmp in %s: %w", dir, err)
	}
	tmp := f.Name()
	cleanup := func() {
		_ = f.Close()
		_ = os.Remove(tmp)
	}
	if err := f.Chmod(perm); err != nil {
		cleanup()
		return fmt.Errorf("notes: chmod tmp %s: %w", tmp, err)
	}
	if _, err := f.Write(data); err != nil {
		cleanup()
		return fmt.Errorf("notes: write tmp %s: %w", tmp, err)
	}
	if err := f.Sync(); err != nil {
		cleanup()
		return fmt.Errorf("notes: sync tmp %s: %w", tmp, err)
	}
	if err := f.Close(); err != nil {
		_ = os.Remove(tmp)
		return fmt.Errorf("notes: close tmp %s: %w", tmp, err)
	}
	if err := os.Rename(tmp, target); err != nil {
		_ = os.Remove(tmp)
		return fmt.Errorf("notes: rename %s -> %s: %w", tmp, target, err)
	}
	return nil
}
