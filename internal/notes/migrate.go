package notes

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"time"

	"github.com/georgebuilds/knopher/frontmatter"
	"github.com/georgebuilds/knopher/mdscan"
	"github.com/georgebuilds/knopher/okf"
)

// MigrationManifestSchemaVersion tracks the JSON manifest format.
const MigrationManifestSchemaVersion = 1

// MigrationConfigSnap records the pre-migration config values so --rollback
// can restore config.yaml atomically.
type MigrationConfigSnap struct {
	VaultPath   string `json:"vault_path"`
	VaultFormat string `json:"vault_format"`
	TodosPath   string `json:"todos_path"`
}

// MigrationSummary aggregates counts across all four migration stages.
type MigrationSummary struct {
	SourceFiles        int `json:"source_files"`
	MarkdownFiles      int `json:"markdown_files"`
	ConceptsExported   int `json:"concepts_exported"`
	AssetsCopied       int `json:"assets_copied"`
	TodoFilesSkipped   int `json:"todo_files_skipped"`
	TasksDetected      int `json:"tasks_detected"`
	WikilinksRewritten int `json:"wikilinks_rewritten"`
	AmbiguousWikilinks int `json:"ambiguous_wikilinks"`
	UnresolvedLinks    int `json:"unresolved_links"`
	Blockers           int `json:"blockers"`
	Warnings           int `json:"warnings"`
}

// MigrationIssue describes one blocker or warning encountered during migration.
type MigrationIssue struct {
	Code    string `json:"code"`
	Path    string `json:"path"`
	Line    int    `json:"line,omitempty"`
	Message string `json:"message"`
}

// MigrationFileMapping audits one source->target file mapping with SHA-256 hashes.
type MigrationFileMapping struct {
	SourcePath         string   `json:"source_path,omitempty"`
	TargetPath         string   `json:"target_path"`
	Kind               string   `json:"kind"`
	SourceSHA256       string   `json:"source_sha256,omitempty"`
	TargetSHA256       string   `json:"target_sha256,omitempty"`
	WikilinksRewritten int      `json:"wikilinks_rewritten,omitempty"`
	Warnings           []string `json:"warnings,omitempty"`
}

// MigrationManifest is the versioned JSON audit record written outside the OKF
// bundle under ~/.carlos/migrations/<id>.json.
type MigrationManifest struct {
	SchemaVersion  int                    `json:"schema_version"`
	ID             string                 `json:"id"`
	CreatedAt      string                 `json:"created_at"`
	DryRun         bool                   `json:"dry_run"`
	SourceVault    string                 `json:"source_vault"`
	TargetBundle   string                 `json:"target_bundle"`
	BaseSnapshot   string                 `json:"base_snapshot_sha256"`
	Switched       bool                   `json:"switched"`
	SwitchedAt     string                 `json:"switched_at,omitempty"`
	TodosExported  int                    `json:"todos_exported,omitempty"`
	TodosDir       string                 `json:"todos_dir,omitempty"`
	PreviousConfig *MigrationConfigSnap   `json:"previous_config,omitempty"`
	Summary        MigrationSummary       `json:"summary"`
	Blockers       []MigrationIssue       `json:"blockers,omitempty"`
	Warnings       []MigrationIssue       `json:"warnings,omitempty"`
	Files          []MigrationFileMapping `json:"files"`
}

// MigrateOptions configures RunMigration.
type MigrateOptions struct {
	SourceDir      string
	TargetDir      string
	ManifestDir    string
	TodosDir       string
	ExportTodos    bool
	DryRun         bool
	AllowAmbiguous bool
	Excludes       []string
	DefaultFrame   string
	PreviousConfig *MigrationConfigSnap
	Now            time.Time
}

// RollbackCheck reports the 3-way hash comparison between a migration manifest
// and the current on-disk OKF bundle before rolling config.yaml back.
type RollbackCheck struct {
	Clean    bool     `json:"clean"`
	Modified []string `json:"modified,omitempty"`
	Deleted  []string `json:"deleted,omitempty"`
	Added    []string `json:"added,omitempty"`
}

var (
	migrateTaskLineRe = regexp.MustCompile(`^\s*[-*+]\s+\[[ xX]\]\s+`)
	migrateTodoIDRe   = regexp.MustCompile(`\^(todo-[A-Za-z0-9_-]+)\b`)
	migrateEmbedRe    = regexp.MustCompile(`(!?)\[\[([^\]|#]+)(?:#([^\]|]+))?(?:\|([^\]]+))?\]\]`)
	validFrameNameRe  = regexp.MustCompile(`^[a-z][a-z0-9_-]{0,30}$`)
)

// RunMigration executes Stages 1-3 of the non-destructive Obsidian -> OKF v0.3
// migration:
//   - Stage 1: read-only snapshot, SHA-256 inventory, wikilink & task analysis,
//     blocker detection (dry-run stops here without modifying disk).
//   - Stage 2: convert in a private sibling staging directory, rewrite wikilinks
//     to relative percent-encoded CommonMark links with mdscan.GitHubSlug
//     anchors, copy assets with SHA-256 checks, and validate via okf.LoadContext.
//   - Stage 3: atomically publish destination via os.Rename, optionally export
//     extracted tasks outside the bundle, and write the JSON manifest (0600).
//
// The source Obsidian vault is NEVER mutated. Stage 4 (config cutover via
// --switch and 3-way rollback via --rollback) is orchestrated by the CLI.
func RunMigration(ctx context.Context, opts MigrateOptions) (*MigrationManifest, string, error) {
	now := opts.Now
	if now.IsZero() {
		now = time.Now().UTC()
	}
	now = now.UTC()

	absSrc, err := canonicalisePath(opts.SourceDir)
	if err != nil {
		return nil, "", fmt.Errorf("migrate: source path: %w", err)
	}
	srcInfo, err := os.Stat(absSrc)
	if err != nil {
		return nil, "", fmt.Errorf("migrate: stat source %s: %w", absSrc, err)
	}
	if !srcInfo.IsDir() {
		return nil, "", fmt.Errorf("migrate: source %s is not a directory", absSrc)
	}
	if hasOKFVersionIndex(absSrc) {
		return nil, "", fmt.Errorf("migrate: source %s is already an OKF v0.3 bundle (root index.md declares okf_version)", absSrc)
	}

	absTarget := ""
	if strings.TrimSpace(opts.TargetDir) != "" {
		absTarget, err = canonicalisePath(opts.TargetDir)
		if err != nil {
			return nil, "", fmt.Errorf("migrate: target path: %w", err)
		}
		if pathsOverlap(absSrc, absTarget) {
			return nil, "", fmt.Errorf("migrate: target %s overlaps source %s (choose a separate destination directory)", absTarget, absSrc)
		}
		if err := checkTargetAvailable(absTarget); err != nil {
			return nil, "", err
		}
	} else if !opts.DryRun {
		return nil, "", errors.New("migrate: --to target directory is required when not using --dry-run")
	}

	id := fmt.Sprintf("%s-%s", now.Format("20060102T150405Z"), shortRandHex(4))
	manifest := &MigrationManifest{
		SchemaVersion:  MigrationManifestSchemaVersion,
		ID:             id,
		CreatedAt:      now.Format(time.RFC3339),
		DryRun:         opts.DryRun,
		SourceVault:    absSrc,
		TargetBundle:   absTarget,
		PreviousConfig: opts.PreviousConfig,
		Files:          []MigrationFileMapping{},
	}

	// Stage 1: Snapshot inventory & Obsidian index.
	obsIdx, err := newVaultIndex(absSrc, opts.Excludes)
	if err != nil {
		return nil, "", fmt.Errorf("migrate: index source vault: %w", err)
	}

	type srcFile struct {
		rel    string
		abs    string
		raw    []byte
		sha256 string
		isMD   bool
	}
	var allFiles []srcFile
	lowerPaths := map[string][]string{}
	assetsByBase := map[string][]string{}
	assetPaths := map[string]bool{}

	walkErr := filepath.WalkDir(absSrc, func(p string, d fs.DirEntry, werr error) error {
		if werr != nil {
			return werr
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		if p == absSrc {
			return nil
		}
		name := d.Name()
		if strings.HasPrefix(name, ".") {
			if d.IsDir() {
				return filepath.SkipDir
			}
			return nil
		}
		rel := relPath(absSrc, p)
		if d.IsDir() {
			if isExcluded(rel+"/", opts.Excludes) || isExcluded(rel, opts.Excludes) {
				return filepath.SkipDir
			}
			return nil
		}
		if isExcluded(rel, opts.Excludes) {
			return nil
		}
		// Skip symlinks that escape or point to dirs.
		if d.Type()&os.ModeSymlink != 0 {
			manifest.Warnings = append(manifest.Warnings, MigrationIssue{
				Code:    "migrate/symlink-skipped",
				Path:    rel,
				Message: "symlink skipped during migration",
			})
			return nil
		}
		raw, rerr := os.ReadFile(p)
		if rerr != nil {
			return fmt.Errorf("read %s: %w", rel, rerr)
		}
		sum := sha256Hex(raw)
		isMD := strings.HasSuffix(strings.ToLower(name), ".md")
		allFiles = append(allFiles, srcFile{
			rel:    rel,
			abs:    p,
			raw:    raw,
			sha256: sum,
			isMD:   isMD,
		})
		low := strings.ToLower(rel)
		lowerPaths[low] = append(lowerPaths[low], rel)
		if !isMD {
			assetPaths[rel] = true
			baseKey := strings.ToLower(path.Base(rel))
			assetsByBase[baseKey] = append(assetsByBase[baseKey], rel)
		}
		return nil
	})
	if walkErr != nil {
		return nil, "", fmt.Errorf("migrate: walk source: %w", walkErr)
	}

	sort.Slice(allFiles, func(i, j int) bool { return allFiles[i].rel < allFiles[j].rel })
	for k := range assetsByBase {
		sort.Strings(assetsByBase[k])
	}

	// Deterministic base snapshot hash.
	snapH := sha256.New()
	for _, f := range allFiles {
		fmt.Fprintf(snapH, "%s\x00%s\n", f.rel, f.sha256)
	}
	manifest.BaseSnapshot = hex.EncodeToString(snapH.Sum(nil))

	// Check case collisions.
	for _, group := range lowerPaths {
		if len(group) > 1 {
			sort.Strings(group)
			manifest.Blockers = append(manifest.Blockers, MigrationIssue{
				Code:    "migrate/case-collision",
				Path:    group[0],
				Message: fmt.Sprintf("case-insensitive path collision: %s", strings.Join(group, ", ")),
			})
		}
	}

	// Prepare converted outputs in memory during planning so dry-run and
	// staged export share the exact same conversion logic.
	type plannedOutput struct {
		targetRel  string
		sourceRel  string
		sourceHash string
		kind       string
		data       []byte
		rewrites   int
		warnings   []string
	}
	var outputs []plannedOutput
	extractedTodos := map[string][]string{} // frame -> raw task lines
	defaultFrame := normalizeFrameKey(opts.DefaultFrame, "personal")

	// Pre-collect standalone todos.md paths skipped from OKF export so
	// rewriteWikilinks never emits dangling CommonMark links to them.
	skippedTodos := map[string]bool{}
	for _, f := range allFiles {
		if f.isMD && strings.EqualFold(path.Base(f.rel), "todos.md") {
			skippedTodos[f.rel] = true
		}
	}

	hasRootIndex := false
	hasRootLog := false
	topLevelLinks := []string{}

	for _, f := range allFiles {
		manifest.Summary.SourceFiles++
		if !f.isMD {
			manifest.Summary.AssetsCopied++
			outputs = append(outputs, plannedOutput{
				targetRel:  f.rel,
				sourceRel:  f.rel,
				sourceHash: f.sha256,
				kind:       "asset",
				data:       f.raw,
			})
			continue
		}

		manifest.Summary.MarkdownFiles++
		base := path.Base(f.rel)

		// Standalone todos.md files are excluded from the OKF bundle; tasks are
		// counted and optionally exported to ~/.carlos/todos/<frame>/todos.md.
		if strings.EqualFold(base, "todos.md") {
			manifest.Summary.TodoFilesSkipped++
			tasks := collectTaskLines(string(f.raw))
			manifest.Summary.TasksDetected += len(tasks)
			frameKey := inferFrameForTodoPath(f.rel, defaultFrame)
			extractedTodos[frameKey] = append(extractedTodos[frameKey], tasks...)
			manifest.Files = append(manifest.Files, MigrationFileMapping{
				SourcePath:   f.rel,
				TargetPath:   "",
				Kind:         "todo_skipped",
				SourceSHA256: f.sha256,
				Warnings:     []string{fmt.Sprintf("skipped legacy todos.md (%d task line(s)); store tasks under ~/.carlos/todos/%s/todos.md", len(tasks), frameKey)},
			})
			continue
		}

		// Detect embedded Carlos task lines in mixed prose+task notes.
		embeddedTasks := collectCarlosTaskLines(string(f.raw))
		if len(embeddedTasks) > 0 {
			manifest.Summary.TasksDetected += len(embeddedTasks)
			frameKey := inferFrameForTodoPath(f.rel, defaultFrame)
			extractedTodos[frameKey] = append(extractedTodos[frameKey], embeddedTasks...)
			manifest.Warnings = append(manifest.Warnings, MigrationIssue{
				Code:    "migrate/mixed-tasks-in-note",
				Path:    f.rel,
				Message: fmt.Sprintf("note contains %d embedded carlos task line(s) (^todo-*)", len(embeddedTasks)),
			})
		}

		// Validate existing frontmatter syntax/duplicate keys via knopher/frontmatter.
		var fmDoc frontmatter.Document
		if hasLeadingFMFence(f.raw) {
			var perr error
			fmDoc, perr = frontmatter.Parse(f.raw)
			if perr != nil {
				code := "migrate/invalid-frontmatter"
				line := 0
				msg := perr.Error()
				var pe *frontmatter.ParseError
				if errors.As(perr, &pe) {
					if pe.Code == frontmatter.CodeDuplicateKey {
						code = "migrate/duplicate-yaml-key"
					}
					line = pe.Line
					msg = pe.Message
				}
				manifest.Blockers = append(manifest.Blockers, MigrationIssue{
					Code:    code,
					Path:    f.rel,
					Line:    line,
					Message: msg,
				})
				continue
			}
		}

		// Rewrite [[wikilinks]] and ![[embeds]] in body outside code blocks/spans.
		bodyRaw := f.raw
		bodyStartLine := 1
		if fmDoc.HasFrontmatter {
			bodyRaw = f.raw[fmDoc.BodyStart:]
			bodyStartLine = fmDoc.BodyStartLine
		}
		rwResult := rewriteWikilinks(
			f.rel,
			bodyRaw,
			bodyStartLine,
			obsIdx,
			assetPaths,
			assetsByBase,
			skippedTodos,
			opts.AllowAmbiguous,
		)
		manifest.Summary.WikilinksRewritten += rwResult.rewritten
		manifest.Summary.AmbiguousWikilinks += rwResult.ambiguous
		manifest.Summary.UnresolvedLinks += rwResult.unresolved
		manifest.Blockers = append(manifest.Blockers, rwResult.blockers...)
		manifest.Warnings = append(manifest.Warnings, rwResult.warnings...)

		fileWarns := make([]string, 0, len(rwResult.warnings))
		for _, w := range rwResult.warnings {
			fileWarns = append(fileWarns, fmt.Sprintf("line %d: %s", w.Line, w.Message))
		}

		// Determine output document kind & frontmatter normalization.
		switch {
		case f.rel == "index.md":
			hasRootIndex = true
			converted, err := buildMigratedRootIndex(fmDoc, rwResult.body)
			if err != nil {
				manifest.Blockers = append(manifest.Blockers, MigrationIssue{
					Code:    "migrate/index-format-error",
					Path:    f.rel,
					Message: err.Error(),
				})
				continue
			}
			outputs = append(outputs, plannedOutput{
				targetRel:  "index.md",
				sourceRel:  f.rel,
				sourceHash: f.sha256,
				kind:       "index",
				data:       converted,
				rewrites:   rwResult.rewritten,
				warnings:   fileWarns,
			})
		case base == "log.md":
			if f.rel == "log.md" {
				hasRootLog = true
			}
			if fmDoc.HasFrontmatter {
				msg := "stripped frontmatter from reserved log.md per OKF v0.3 §9"
				fileWarns = append(fileWarns, msg)
				manifest.Warnings = append(manifest.Warnings, MigrationIssue{
					Code:    "migrate/stripped-reserved-frontmatter",
					Path:    f.rel,
					Message: msg,
				})
			}
			outputs = append(outputs, plannedOutput{
				targetRel:  f.rel,
				sourceRel:  f.rel,
				sourceHash: f.sha256,
				kind:       "log",
				data:       []byte(strings.TrimLeft(rwResult.body, "\r\n")),
				rewrites:   rwResult.rewritten,
				warnings:   fileWarns,
			})
		case base == "index.md":
			if fmDoc.HasFrontmatter {
				msg := "stripped frontmatter from subdirectory index.md per OKF v0.3 §8"
				fileWarns = append(fileWarns, msg)
				manifest.Warnings = append(manifest.Warnings, MigrationIssue{
					Code:    "migrate/stripped-reserved-frontmatter",
					Path:    f.rel,
					Message: msg,
				})
			}
			outputs = append(outputs, plannedOutput{
				targetRel:  f.rel,
				sourceRel:  f.rel,
				sourceHash: f.sha256,
				kind:       "index",
				data:       []byte(strings.TrimLeft(rwResult.body, "\r\n")),
				rewrites:   rwResult.rewritten,
				warnings:   fileWarns,
			})
		default:
			var obsNote *Note
			if n, gerr := obsIdx.Get(f.rel); gerr == nil {
				obsNote = n
			}
			converted, err := buildMigratedConcept(f.rel, fmDoc, obsNote, rwResult.body, now)
			if err != nil {
				manifest.Blockers = append(manifest.Blockers, MigrationIssue{
					Code:    "migrate/concept-format-error",
					Path:    f.rel,
					Message: err.Error(),
				})
				continue
			}
			manifest.Summary.ConceptsExported++
			topLevelLinks = append(topLevelLinks, f.rel)
			outputs = append(outputs, plannedOutput{
				targetRel:  f.rel,
				sourceRel:  f.rel,
				sourceHash: f.sha256,
				kind:       "concept",
				data:       converted,
				rewrites:   rwResult.rewritten,
				warnings:   fileWarns,
			})
		}
	}

	// Synthesize root index.md and log.md if absent.
	if !hasRootIndex {
		rootIdx, err := synthesizeMigratedRootIndex(topLevelLinks)
		if err != nil {
			return nil, "", fmt.Errorf("migrate: synthesize root index: %w", err)
		}
		outputs = append(outputs, plannedOutput{
			targetRel: "index.md",
			kind:      "index",
			data:      rootIdx,
		})
	}
	if !hasRootLog {
		logBody := fmt.Sprintf("# Log\n\n## %s\n\nMigrated legacy Obsidian vault to OKF v0.3.\n", now.Format("2006-01-02"))
		outputs = append(outputs, plannedOutput{
			targetRel: "log.md",
			kind:      "log",
			data:      []byte(logBody),
		})
	}

	sort.Slice(outputs, func(i, j int) bool { return outputs[i].targetRel < outputs[j].targetRel })
	manifest.Summary.Blockers = len(manifest.Blockers)
	manifest.Summary.Warnings = len(manifest.Warnings)

	// Populate planned file mappings for dry-run output.
	for _, out := range outputs {
		manifest.Files = append(manifest.Files, MigrationFileMapping{
			SourcePath:         out.sourceRel,
			TargetPath:         out.targetRel,
			Kind:               out.kind,
			SourceSHA256:       out.sourceHash,
			TargetSHA256:       sha256Hex(out.data),
			WikilinksRewritten: out.rewrites,
			Warnings:           out.warnings,
		})
	}
	sort.Slice(manifest.Files, func(i, j int) bool {
		if manifest.Files[i].TargetPath != manifest.Files[j].TargetPath {
			return manifest.Files[i].TargetPath < manifest.Files[j].TargetPath
		}
		return manifest.Files[i].SourcePath < manifest.Files[j].SourcePath
	})

	if opts.DryRun {
		manifestPath := ""
		if strings.TrimSpace(opts.ManifestDir) != "" {
			mp, merr := SaveMigrationManifest(opts.ManifestDir, manifest)
			if merr != nil {
				return manifest, "", merr
			}
			manifestPath = mp
		}
		return manifest, manifestPath, nil
	}

	if len(manifest.Blockers) > 0 {
		return manifest, "", fmt.Errorf("migrate: %d blocker(s) found; resolve them or run with --dry-run to inspect", len(manifest.Blockers))
	}

	// Stage 2: Write into a private sibling staging directory and validate via
	// okf.LoadContext before touching TargetDir.
	parentDir := filepath.Dir(absTarget)
	if err := os.MkdirAll(parentDir, 0o700); err != nil {
		return manifest, "", fmt.Errorf("migrate: mkdir parent %s: %w", parentDir, err)
	}
	stageDir := filepath.Join(parentDir, ".carlos-migrate-stage-"+id)
	if err := os.MkdirAll(stageDir, 0o700); err != nil {
		return manifest, "", fmt.Errorf("migrate: mkdir stage %s: %w", stageDir, err)
	}
	published := false
	defer func() {
		if !published {
			_ = os.RemoveAll(stageDir)
		}
	}()

	for _, out := range outputs {
		if err := ctx.Err(); err != nil {
			return manifest, "", err
		}
		dst := filepath.Join(stageDir, filepath.FromSlash(out.targetRel))
		if err := writeFileAtomic(dst, out.data, 0o644); err != nil {
			return manifest, "", fmt.Errorf("migrate: write staged %s: %w", out.targetRel, err)
		}
	}

	// In-process OKF v0.3 validation gate.
	bundle, err := okf.LoadContext(ctx, stageDir, okf.LoadOptions{Workers: 4})
	if err != nil {
		return manifest, "", fmt.Errorf("migrate: validate staged bundle: %w", err)
	}
	if bundle.HasErrors() {
		for _, d := range bundle.Diagnostics {
			if d.Severity == okf.SeverityError {
				manifest.Blockers = append(manifest.Blockers, MigrationIssue{
					Code:    d.Code,
					Path:    d.Path,
					Line:    d.Line,
					Message: d.Message,
				})
			}
		}
		manifest.Summary.Blockers = len(manifest.Blockers)
		return manifest, "", fmt.Errorf("migrate: staged OKF bundle failed validation with %d error(s)", len(manifest.Blockers))
	}

	// Prepare optional todo export BEFORE atomic publish so unreadable or
	// invalid todo destinations fail before modifying absTarget.
	type plannedTodoWrite struct {
		dst   string
		data  []byte
		added int
	}
	var todoWrites []plannedTodoWrite
	absTodosDir := ""
	if opts.ExportTodos && strings.TrimSpace(opts.TodosDir) != "" && len(extractedTodos) > 0 {
		var terr error
		absTodosDir, terr = canonicalisePath(opts.TodosDir)
		if terr != nil {
			return manifest, "", fmt.Errorf("migrate: todos dir: %w", terr)
		}
		frameKeys := make([]string, 0, len(extractedTodos))
		for k := range extractedTodos {
			frameKeys = append(frameKeys, k)
		}
		sort.Strings(frameKeys)
		for _, fk := range frameKeys {
			lines := extractedTodos[fk]
			if len(lines) == 0 {
				continue
			}
			dst := filepath.Join(absTodosDir, fk, "todos.md")
			if !isPathDescendant(dst, absTodosDir) {
				return manifest, "", fmt.Errorf("migrate: todo destination %s escapes todos root %s", dst, absTodosDir)
			}
			existing, rerr := os.ReadFile(dst)
			if rerr != nil && !errors.Is(rerr, os.ErrNotExist) {
				return manifest, "", fmt.Errorf("migrate: read existing todos %s: %w", dst, rerr)
			}
			merged, added := mergeDeduplicatedTodos(existing, lines)
			if added > 0 {
				todoWrites = append(todoWrites, plannedTodoWrite{
					dst:   dst,
					data:  merged,
					added: added,
				})
			}
		}
	}

	// Stage 3: Atomic publish to absTarget.
	if err := checkTargetAvailable(absTarget); err != nil {
		return manifest, "", err
	}
	// If target exists as an empty directory, remove it immediately before
	// atomic rename so os.Rename succeeds on Linux and macOS.
	if info, serr := os.Stat(absTarget); serr == nil && info.IsDir() {
		if err := os.Remove(absTarget); err != nil {
			return manifest, "", fmt.Errorf("migrate: replace empty target %s: %w", absTarget, err)
		}
	}
	if err := os.Rename(stageDir, absTarget); err != nil {
		return manifest, "", fmt.Errorf("migrate: atomic publish %s -> %s: %w", stageDir, absTarget, err)
	}
	published = true

	// Persist manifest immediately after publish so rollback always has an
	// authoritative record even if optional post-publish todo writes fail.
	manifestPath := ""
	if strings.TrimSpace(opts.ManifestDir) != "" {
		mp, err := SaveMigrationManifest(opts.ManifestDir, manifest)
		if err != nil {
			return manifest, "", err
		}
		manifestPath = mp
	}

	// Optional todo export outside the OKF bundle (deduplicated by ^todo-* ID).
	if len(todoWrites) > 0 {
		if err := os.MkdirAll(absTodosDir, 0o700); err != nil {
			return manifest, manifestPath, fmt.Errorf("migrate: mkdir todos dir: %w", err)
		}
		exportedCount := 0
		for _, tw := range todoWrites {
			if err := writeFileAtomic(tw.dst, tw.data, 0o644); err != nil {
				return manifest, manifestPath, fmt.Errorf("migrate: write exported todos %s: %w", tw.dst, err)
			}
			exportedCount += tw.added
		}
		manifest.TodosExported = exportedCount
		manifest.TodosDir = absTodosDir
		if strings.TrimSpace(opts.ManifestDir) != "" {
			if mp, merr := SaveMigrationManifest(opts.ManifestDir, manifest); merr == nil {
				manifestPath = mp
			}
		}
	}
	return manifest, manifestPath, nil
}

// SaveMigrationManifest writes m atomically to <manifestDir>/<m.ID>.json (0600).
func SaveMigrationManifest(manifestDir string, m *MigrationManifest) (string, error) {
	if err := os.MkdirAll(manifestDir, 0o700); err != nil {
		return "", fmt.Errorf("migrate: mkdir manifest dir %s: %w", manifestDir, err)
	}
	_ = os.Chmod(manifestDir, 0o700)
	data, err := json.MarshalIndent(m, "", "  ")
	if err != nil {
		return "", fmt.Errorf("migrate: marshal manifest: %w", err)
	}
	data = append(data, '\n')
	dst := filepath.Join(manifestDir, m.ID+".json")
	if err := writeFileAtomic(dst, data, 0o600); err != nil {
		return "", err
	}
	return dst, nil
}

// LoadMigrationManifest loads a manifest JSON file by explicit path or ID.
func LoadMigrationManifest(manifestDir, idOrPath string) (*MigrationManifest, string, error) {
	var p string
	if strings.TrimSpace(idOrPath) == "" {
		latest, err := FindLatestMigrationManifest(manifestDir)
		if err != nil {
			return nil, "", err
		}
		p = latest
	} else if _, err := os.Stat(idOrPath); err == nil {
		p = idOrPath
	} else {
		candidate := filepath.Join(manifestDir, idOrPath)
		if !strings.HasSuffix(candidate, ".json") {
			candidate += ".json"
		}
		p = candidate
	}
	raw, err := os.ReadFile(p)
	if err != nil {
		return nil, "", fmt.Errorf("migrate: read manifest %s: %w", p, err)
	}
	var m MigrationManifest
	if err := json.Unmarshal(raw, &m); err != nil {
		return nil, "", fmt.Errorf("migrate: parse manifest %s: %w", p, err)
	}
	return &m, p, nil
}

// FindLatestMigrationManifest locates the most recent non-dry-run manifest in
// manifestDir (preferring switched manifests when multiple exist).
func FindLatestMigrationManifest(manifestDir string) (string, error) {
	entries, err := os.ReadDir(manifestDir)
	if err != nil {
		return "", fmt.Errorf("migrate: read manifests dir %s: %w", manifestDir, err)
	}
	var names []string
	for _, e := range entries {
		if !e.IsDir() && strings.HasSuffix(e.Name(), ".json") {
			names = append(names, e.Name())
		}
	}
	if len(names) == 0 {
		return "", fmt.Errorf("migrate: no migration manifests found in %s", manifestDir)
	}
	sort.Sort(sort.Reverse(sort.StringSlice(names)))

	latestExport := ""
	for _, name := range names {
		full := filepath.Join(manifestDir, name)
		raw, rerr := os.ReadFile(full)
		if rerr != nil {
			continue
		}
		var m MigrationManifest
		if json.Unmarshal(raw, &m) != nil || m.DryRun {
			continue
		}
		if m.Switched {
			return full, nil
		}
		if latestExport == "" {
			latestExport = full
		}
	}
	if latestExport != "" {
		return latestExport, nil
	}
	return "", fmt.Errorf("migrate: no non-dry-run migration manifests found in %s", manifestDir)
}

// FindPendingMigrationManifest returns the newest non-dry-run, non-switched
// manifest in manifestDir whose target (and source, when provided) matches
// absTarget and absSource. Returns (nil, "", nil) if none exists.
func FindPendingMigrationManifest(manifestDir, absSource, absTarget string) (*MigrationManifest, string, error) {
	entries, err := os.ReadDir(manifestDir)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, "", nil
		}
		return nil, "", fmt.Errorf("migrate: read manifests dir %s: %w", manifestDir, err)
	}
	var names []string
	for _, e := range entries {
		if !e.IsDir() && strings.HasSuffix(e.Name(), ".json") {
			names = append(names, e.Name())
		}
	}
	sort.Sort(sort.Reverse(sort.StringSlice(names)))

	wantTarget := filepath.Clean(absTarget)
	wantSource := ""
	if strings.TrimSpace(absSource) != "" {
		wantSource = filepath.Clean(absSource)
	}
	for _, name := range names {
		full := filepath.Join(manifestDir, name)
		raw, rerr := os.ReadFile(full)
		if rerr != nil {
			continue
		}
		var m MigrationManifest
		if json.Unmarshal(raw, &m) != nil || m.DryRun || m.Switched {
			continue
		}
		if filepath.Clean(m.TargetBundle) != wantTarget {
			continue
		}
		if wantSource != "" && filepath.Clean(m.SourceVault) != wantSource {
			continue
		}
		return &m, full, nil
	}
	return nil, "", nil
}

// CheckRollback performs a three-way comparison between manifest's recorded
// target SHA-256 hashes and the current files in manifest.TargetBundle.
func CheckRollback(m *MigrationManifest) (RollbackCheck, error) {
	if m == nil || strings.TrimSpace(m.TargetBundle) == "" {
		return RollbackCheck{}, errors.New("migrate: manifest has no target bundle path")
	}
	expected := map[string]string{}
	for _, f := range m.Files {
		if f.TargetPath == "" || f.Kind == "todo_skipped" {
			continue
		}
		expected[f.TargetPath] = f.TargetSHA256
	}

	seen := map[string]bool{}
	var res RollbackCheck

	info, err := os.Stat(m.TargetBundle)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			for p := range expected {
				res.Deleted = append(res.Deleted, p)
			}
			sort.Strings(res.Deleted)
			res.Clean = len(res.Deleted) == 0
			return res, nil
		}
		return RollbackCheck{}, fmt.Errorf("migrate: stat target bundle %s: %w", m.TargetBundle, err)
	}
	if !info.IsDir() {
		return RollbackCheck{}, fmt.Errorf("migrate: target bundle %s is not a directory", m.TargetBundle)
	}

	walkErr := filepath.WalkDir(m.TargetBundle, func(p string, d fs.DirEntry, werr error) error {
		if werr != nil {
			return werr
		}
		if p == m.TargetBundle {
			return nil
		}
		name := d.Name()
		if strings.HasPrefix(name, ".") {
			if d.IsDir() {
				return filepath.SkipDir
			}
			return nil
		}
		if d.IsDir() {
			return nil
		}
		rel := relPath(m.TargetBundle, p)
		seen[rel] = true
		wantHash, ok := expected[rel]
		if !ok {
			res.Added = append(res.Added, rel)
			return nil
		}
		raw, rerr := os.ReadFile(p)
		if rerr != nil {
			return rerr
		}
		if sha256Hex(raw) != wantHash {
			res.Modified = append(res.Modified, rel)
		}
		return nil
	})
	if walkErr != nil {
		return RollbackCheck{}, fmt.Errorf("migrate: walk target bundle %s: %w", m.TargetBundle, walkErr)
	}

	for p := range expected {
		if !seen[p] {
			res.Deleted = append(res.Deleted, p)
		}
	}
	sort.Strings(res.Modified)
	sort.Strings(res.Deleted)
	sort.Strings(res.Added)
	res.Clean = len(res.Modified) == 0 && len(res.Deleted) == 0 && len(res.Added) == 0
	return res, nil
}

// --- Conversion helpers ------------------------------------------------------

type wikilinkRewriteResult struct {
	body       string
	rewritten  int
	ambiguous  int
	unresolved int
	blockers   []MigrationIssue
	warnings   []MigrationIssue
}

func rewriteWikilinks(
	srcRel string,
	body []byte,
	bodyStartLine int,
	obsIdx *VaultIndex,
	assetPaths map[string]bool,
	assetsByBase map[string][]string,
	skippedTodos map[string]bool,
	allowAmbiguous bool,
) wikilinkRewriteResult {
	res := wikilinkRewriteResult{}
	if len(body) == 0 {
		return res
	}
	scan := mdscan.Scan(body, 0, bodyStartLine)
	inFencedBlock := func(off int) bool {
		for _, b := range scan.CodeBlocks {
			if off >= b.StartByte && off < b.EndByte {
				return true
			}
		}
		return false
	}

	var out bytes.Buffer
	line := bodyStartLine
	i := 0
	for i < len(body) {
		lineStart := i
		lineEnd := i
		for lineEnd < len(body) && body[lineEnd] != '\n' {
			lineEnd++
		}
		hasNL := lineEnd < len(body)
		rawLine := body[lineStart:lineEnd]

		if inFencedBlock(lineStart) || bytes.HasPrefix(rawLine, []byte("    ")) || bytes.HasPrefix(rawLine, []byte("\t")) {
			out.Write(rawLine)
		} else {
			rewrittenLine := rewriteLineOutsideInlineCode(rawLine, func(seg string) string {
				return migrateEmbedRe.ReplaceAllStringFunc(seg, func(match string) string {
					parts := migrateEmbedRe.FindStringSubmatch(match)
					if len(parts) < 5 {
						return match
					}
					isEmbed := parts[1] == "!"
					rawTarget := strings.TrimSpace(parts[2])
					section := strings.TrimSpace(parts[3])
					display := strings.TrimSpace(parts[4])

					targetRel, cands, found, skippedPath := resolveMigrationTarget(rawTarget, obsIdx, assetPaths, assetsByBase, skippedTodos)
					if skippedPath != "" {
						res.unresolved++
						res.warnings = append(res.warnings, MigrationIssue{
							Code:    "migrate/skipped-todo-wikilink",
							Path:    srcRel,
							Line:    line,
							Message: fmt.Sprintf("wikilink %s targets skipped legacy task file %s; converted to plain text", match, skippedPath),
						})
						if display != "" {
							return display
						}
						return rawTarget
					}
					if !found {
						res.unresolved++
						res.warnings = append(res.warnings, MigrationIssue{
							Code:    "migrate/unresolved-wikilink",
							Path:    srcRel,
							Line:    line,
							Message: fmt.Sprintf("unresolved wikilink %s converted to plain text", match),
						})
						if display != "" {
							return display
						}
						return rawTarget
					}
					if len(cands) > 1 && !exactPathMatch(rawTarget, targetRel) {
						res.ambiguous++
						if !allowAmbiguous {
							res.blockers = append(res.blockers, MigrationIssue{
								Code:    "migrate/ambiguous-wikilink",
								Path:    srcRel,
								Line:    line,
								Message: fmt.Sprintf("ambiguous wikilink %s matches multiple targets: %s", match, strings.Join(cands, ", ")),
							})
						} else {
							res.warnings = append(res.warnings, MigrationIssue{
								Code:    "migrate/ambiguous-wikilink",
								Path:    srcRel,
								Line:    line,
								Message: fmt.Sprintf("ambiguous wikilink %s resolved to shortest path %s (candidates: %s)", match, targetRel, strings.Join(cands, ", ")),
							})
						}
					}

					relURI := relativeEncodedURI(srcRel, targetRel)
					if section != "" {
						slug := mdscan.GitHubSlug(section)
						if slug != "" {
							relURI += "#" + slug
						}
					}
					label := display
					if label == "" {
						label = strings.TrimSuffix(path.Base(targetRel), ".md")
					}
					res.rewritten++
					if isEmbed && !strings.HasSuffix(strings.ToLower(targetRel), ".md") {
						return fmt.Sprintf("![%s](%s)", escapeLinkLabel(label), relURI)
					}
					return fmt.Sprintf("[%s](%s)", escapeLinkLabel(label), relURI)
				})
			})
			out.WriteString(rewrittenLine)
		}
		if hasNL {
			out.WriteByte('\n')
			i = lineEnd + 1
			line++
		} else {
			break
		}
	}
	res.body = out.String()
	return res
}

func rewriteLineOutsideInlineCode(line []byte, fn func(string) string) string {
	var out strings.Builder
	segStart := 0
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
				if i > segStart {
					out.WriteString(fn(string(line[segStart:i])))
				}
				segStart = i
				inCode = ticks
			} else if inCode == ticks {
				out.Write(line[segStart : i+ticks])
				segStart = i + ticks
				inCode = 0
			}
			i += ticks - 1
		}
	}
	if segStart < len(line) {
		if inCode == 0 {
			out.WriteString(fn(string(line[segStart:])))
		} else {
			out.Write(line[segStart:])
		}
	}
	return out.String()
}

func resolveMigrationTarget(rawTarget string, obsIdx *VaultIndex, assetPaths map[string]bool, assetsByBase map[string][]string, skippedTodos map[string]bool) (string, []string, bool, string) {
	clean := strings.TrimPrefix(strings.TrimPrefix(strings.TrimSpace(rawTarget), "./"), "/")
	if clean == "" {
		return "", nil, false, ""
	}
	// Try Markdown note resolution via Obsidian index first, excluding skipped
	// standalone todos.md files so no dangling links are emitted.
	if resolved, cands, err := obsIdx.Resolve(clean); err == nil && resolved != "" {
		var kept []string
		firstSkipped := ""
		for _, c := range cands {
			if skippedTodos[c.Path] {
				if firstSkipped == "" {
					firstSkipped = c.Path
				}
				continue
			}
			kept = append(kept, c.Path)
		}
		if len(kept) == 0 {
			if firstSkipped == "" && skippedTodos[resolved] {
				firstSkipped = resolved
			}
			return "", nil, false, firstSkipped
		}
		chosen := resolved
		if skippedTodos[chosen] {
			chosen = kept[0]
		}
		return chosen, kept, true, ""
	}
	// Try exact asset path, then basename lookup.
	if assetPaths[clean] {
		return clean, []string{clean}, true, ""
	}
	if hits := assetsByBase[strings.ToLower(path.Base(clean))]; len(hits) > 0 {
		return hits[0], hits, true, ""
	}
	return "", nil, false, ""
}

func exactPathMatch(rawTarget, resolved string) bool {
	c := strings.TrimPrefix(strings.TrimPrefix(strings.TrimSpace(rawTarget), "./"), "/")
	return c == resolved || c+".md" == resolved
}

func relativeEncodedURI(fromRel, toRel string) string {
	fromDir := path.Dir(fromRel)
	if fromDir == "." {
		fromDir = ""
	}
	rel, err := filepath.Rel(filepath.FromSlash(fromDir), filepath.FromSlash(toRel))
	if err != nil {
		rel = toRel
	}
	slash := filepath.ToSlash(rel)
	if !strings.HasPrefix(slash, ".") {
		slash = "./" + slash
	}
	segs := strings.Split(slash, "/")
	for i, s := range segs {
		if s == "." || s == ".." || s == "" {
			continue
		}
		segs[i] = url.PathEscape(s)
	}
	return strings.Join(segs, "/")
}

func escapeLinkLabel(label string) string {
	label = strings.ReplaceAll(label, "[", "\\[")
	label = strings.ReplaceAll(label, "]", "\\]")
	return label
}

func buildMigratedConcept(rel string, fmDoc frontmatter.Document, obsNote *Note, body string, now time.Time) ([]byte, error) {
	fields := []frontmatter.HeaderField{}
	seen := map[string]bool{}
	existingMap := map[string]any{}
	if fmDoc.HasFrontmatter && fmDoc.Root != nil {
		if m := fmDoc.Root.ToMap(); m != nil {
			existingMap = m
		}
	}

	// Required OKF v0.3 string type.
	typeVal := "Note"
	if s, ok := existingMap["type"].(string); ok && strings.TrimSpace(s) != "" {
		typeVal = strings.TrimSpace(s)
	}
	fields = append(fields, frontmatter.HeaderField{Key: "type", Value: typeVal})
	seen["type"] = true

	// Title.
	titleVal := inferTitleFromBodyOrPath(rel, body)
	if s, ok := existingMap["title"].(string); ok && strings.TrimSpace(s) != "" {
		titleVal = strings.TrimSpace(s)
	} else if obsNote != nil && strings.TrimSpace(obsNote.Title) != "" {
		titleVal = obsNote.Title
	}
	fields = append(fields, frontmatter.HeaderField{Key: "title", Value: titleVal})
	seen["title"] = true

	// Description (if present).
	if s, ok := existingMap["description"].(string); ok && strings.TrimSpace(s) != "" {
		fields = append(fields, frontmatter.HeaderField{Key: "description", Value: strings.TrimSpace(s)})
		seen["description"] = true
	}

	// Status (default stable).
	statusVal := "stable"
	if s, ok := existingMap["status"].(string); ok {
		ls := strings.ToLower(strings.TrimSpace(s))
		if ls == "draft" || ls == "stable" || ls == "deprecated" {
			statusVal = ls
		}
	}
	fields = append(fields, frontmatter.HeaderField{Key: "status", Value: statusVal})
	seen["status"] = true

	// Tags: merge frontmatter tags + legacy inline #tags so nothing is lost.
	var tags []string
	tagSeen := map[string]bool{}
	addTag := func(t string) {
		t = strings.TrimPrefix(strings.TrimSpace(t), "#")
		if t == "" {
			return
		}
		low := strings.ToLower(t)
		if !tagSeen[low] {
			tagSeen[low] = true
			tags = append(tags, t)
		}
	}
	for _, t := range stringSliceField(existingMap, "tags") {
		addTag(t)
	}
	if obsNote != nil {
		for _, t := range obsNote.Tags {
			addTag(t)
		}
	}
	if len(tags) > 0 {
		fields = append(fields, frontmatter.HeaderField{Key: "tags", Value: tags})
	}
	seen["tags"] = true

	// Aliases (if present).
	if aliases := stringSliceField(existingMap, "aliases"); len(aliases) > 0 {
		fields = append(fields, frontmatter.HeaderField{Key: "aliases", Value: aliases})
	}
	seen["aliases"] = true

	// Preserve remaining safe custom fields (converting unknown keys to safe
	// YAML 1.2 values; preserve x-* keys and valid OKF metadata).
	if fmDoc.HasFrontmatter && fmDoc.Root != nil {
		for _, entry := range fmDoc.Root.Entries {
			if seen[entry.Key] {
				continue
			}
			// Skip legacy fields that would violate OKF v0.3 strict actor/timestamp
			// schemas if malformed (e.g. non-RFC3339 dates); keep valid ones or
			// clean x-* extensions.
			if entry.Key == "generated" || entry.Key == "verified" || entry.Key == "stale_after" || entry.Key == "superseded_by" || entry.Key == "sources" {
				continue
			}
			if val, ok := convertHeaderValue(entry.Value); ok {
				fields = append(fields, frontmatter.HeaderField{Key: entry.Key, Value: val})
				seen[entry.Key] = true
			}
		}
	}

	// Generated provenance stamp.
	fields = append(fields, frontmatter.HeaderField{
		Key: "generated",
		Value: []frontmatter.HeaderField{
			{Key: "by", Value: "agent:carlos"},
			{Key: "at", Value: now.UTC().Format(time.RFC3339)},
		},
	})

	header, err := frontmatter.FormatHeader(fields)
	if err != nil {
		return nil, err
	}
	var buf bytes.Buffer
	buf.Write(header)
	buf.WriteByte('\n')
	buf.WriteString(strings.TrimLeft(body, "\r\n"))
	if !bytes.HasSuffix(buf.Bytes(), []byte("\n")) {
		buf.WriteByte('\n')
	}
	return buf.Bytes(), nil
}

func convertHeaderValue(n *frontmatter.Node) (any, bool) {
	if n == nil {
		return nil, false
	}
	switch n.Kind {
	case frontmatter.KindNull:
		return nil, false
	case frontmatter.KindScalar:
		switch n.ScalarKind {
		case frontmatter.ScalarBool:
			return n.BoolVal, true
		case frontmatter.ScalarInt:
			return n.IntVal, true
		case frontmatter.ScalarFloat:
			return n.FloatVal, true
		default:
			return n.Value, true
		}
	case frontmatter.KindSequence:
		var out []any
		for _, item := range n.Items {
			if v, ok := convertHeaderValue(item); ok {
				out = append(out, v)
			}
		}
		return out, true
	case frontmatter.KindMapping:
		var out []frontmatter.HeaderField
		for _, e := range n.Entries {
			if v, ok := convertHeaderValue(e.Value); ok {
				out = append(out, frontmatter.HeaderField{Key: e.Key, Value: v})
			}
		}
		return out, true
	}
	return nil, false
}

func buildMigratedRootIndex(fmDoc frontmatter.Document, body string) ([]byte, error) {
	fields := []frontmatter.HeaderField{
		{Key: "okf_version", Value: "0.3"},
	}
	title := "Notes"
	desc := ""
	if fmDoc.HasFrontmatter && fmDoc.Root != nil {
		if m := fmDoc.Root.ToMap(); m != nil {
			if s, ok := m["title"].(string); ok && strings.TrimSpace(s) != "" {
				title = strings.TrimSpace(s)
			}
			if s, ok := m["description"].(string); ok && strings.TrimSpace(s) != "" {
				desc = strings.TrimSpace(s)
			}
		}
	}
	fields = append(fields, frontmatter.HeaderField{Key: "title", Value: title})
	if desc != "" {
		fields = append(fields, frontmatter.HeaderField{Key: "description", Value: desc})
	}
	header, err := frontmatter.FormatHeader(fields)
	if err != nil {
		return nil, err
	}
	var buf bytes.Buffer
	buf.Write(header)
	buf.WriteByte('\n')
	buf.WriteString(strings.TrimLeft(body, "\r\n"))
	if !bytes.HasSuffix(buf.Bytes(), []byte("\n")) {
		buf.WriteByte('\n')
	}
	return buf.Bytes(), nil
}

func synthesizeMigratedRootIndex(concepts []string) ([]byte, error) {
	header, err := frontmatter.FormatHeader([]frontmatter.HeaderField{
		{Key: "okf_version", Value: "0.3"},
		{Key: "title", Value: "Notes"},
		{Key: "description", Value: "Knowledge bundle migrated from Obsidian to OKF v0.3."},
	})
	if err != nil {
		return nil, err
	}
	sort.Strings(concepts)
	var buf bytes.Buffer
	buf.Write(header)
	buf.WriteString("\n# Notes\n\n")
	buf.WriteString("- [Log](./log.md)\n")
	for _, c := range concepts {
		label := strings.TrimSuffix(path.Base(c), ".md")
		uri := relativeEncodedURI("index.md", c)
		fmt.Fprintf(&buf, "- [%s](%s)\n", escapeLinkLabel(label), uri)
	}
	return buf.Bytes(), nil
}

func inferTitleFromBodyOrPath(rel, body string) string {
	for _, line := range strings.Split(body, "\n") {
		trimmed := strings.TrimSpace(line)
		if strings.HasPrefix(trimmed, "# ") {
			if t := strings.TrimSpace(strings.TrimPrefix(trimmed, "# ")); t != "" {
				return t
			}
		}
	}
	return defaultTitle(rel)
}

func hasLeadingFMFence(raw []byte) bool {
	s := raw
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

func collectTaskLines(body string) []string {
	var out []string
	for _, line := range strings.Split(body, "\n") {
		l := strings.TrimRight(line, "\r")
		if migrateTaskLineRe.MatchString(l) {
			out = append(out, l)
		}
	}
	return out
}

func collectCarlosTaskLines(body string) []string {
	var out []string
	for _, line := range strings.Split(body, "\n") {
		l := strings.TrimRight(line, "\r")
		if migrateTaskLineRe.MatchString(l) && strings.Contains(l, "^todo-") {
			out = append(out, l)
		}
	}
	return out
}

func inferFrameForTodoPath(rel, fallback string) string {
	fb := normalizeFrameKey(fallback, "personal")
	dir := path.Dir(rel)
	if dir == "." || dir == "" {
		return fb
	}
	first := strings.Split(dir, "/")[0]
	return normalizeFrameKey(first, fb)
}

// normalizeFrameKey lowercases candidate and checks it against the carlos frame
// identifier grammar (^[a-z][a-z0-9_-]{0,30}$), falling back when invalid.
func normalizeFrameKey(candidate, fallback string) string {
	c := strings.ToLower(strings.TrimSpace(candidate))
	if validFrameNameRe.MatchString(c) {
		return c
	}
	fb := strings.ToLower(strings.TrimSpace(fallback))
	if validFrameNameRe.MatchString(fb) {
		return fb
	}
	return "personal"
}

// mergeDeduplicatedTodos appends newLines onto existing, skipping any line
// whose ^todo-* block-ref ID (or exact trimmed text when ID-less) already exists.
func mergeDeduplicatedTodos(existing []byte, newLines []string) ([]byte, int) {
	seenIDs := map[string]bool{}
	seenExact := map[string]bool{}
	if len(existing) > 0 {
		for _, raw := range strings.Split(string(existing), "\n") {
			l := strings.TrimRight(raw, "\r")
			if t := strings.TrimSpace(l); t != "" {
				seenExact[t] = true
			}
			if m := migrateTodoIDRe.FindStringSubmatch(l); len(m) > 1 {
				seenIDs[m[1]] = true
			}
		}
	}

	var buf bytes.Buffer
	if len(existing) > 0 {
		buf.Write(existing)
		if !bytes.HasSuffix(existing, []byte("\n")) {
			buf.WriteByte('\n')
		}
	}
	added := 0
	for _, raw := range newLines {
		l := strings.TrimRight(raw, "\r")
		trimmed := strings.TrimSpace(l)
		if trimmed == "" {
			continue
		}
		if m := migrateTodoIDRe.FindStringSubmatch(l); len(m) > 1 {
			if seenIDs[m[1]] {
				continue
			}
			seenIDs[m[1]] = true
		} else {
			if seenExact[trimmed] {
				continue
			}
			seenExact[trimmed] = true
		}
		buf.WriteString(l)
		buf.WriteByte('\n')
		added++
	}
	return buf.Bytes(), added
}

func pathsOverlap(a, b string) bool {
	ca := filepath.Clean(a)
	cb := filepath.Clean(b)
	if ca == cb {
		return true
	}
	return isPathDescendant(ca, cb) || isPathDescendant(cb, ca)
}

func isPathDescendant(child, parent string) bool {
	if !strings.HasPrefix(child, parent) {
		return false
	}
	rest := child[len(parent):]
	return len(rest) > 0 && rest[0] == filepath.Separator
}

func checkTargetAvailable(absTarget string) error {
	info, err := os.Stat(absTarget)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
		return fmt.Errorf("migrate: stat target %s: %w", absTarget, err)
	}
	if !info.IsDir() {
		return fmt.Errorf("migrate: target %s already exists and is not a directory", absTarget)
	}
	entries, err := os.ReadDir(absTarget)
	if err != nil {
		return fmt.Errorf("migrate: read target %s: %w", absTarget, err)
	}
	if len(entries) > 0 {
		return fmt.Errorf("migrate: target directory %s is not empty (refusing to overwrite occupied destination)", absTarget)
	}
	return nil
}

func sha256Hex(b []byte) string {
	s := sha256.Sum256(b)
	return hex.EncodeToString(s[:])
}

func shortRandHex(n int) string {
	b := make([]byte, n)
	if _, err := rand.Read(b); err != nil {
		return "0000"
	}
	return hex.EncodeToString(b)
}
