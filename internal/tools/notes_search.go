package tools

import (
	"context"
	"encoding/json"
	"sort"

	"github.com/georgebuilds/carlos/internal/notes"
)

// NotesSearchTool registers as `notes_search`. Replaces `grep`-on-
// vault: returns paragraph-sized snippets ranked by a cheap heuristic.
//
// Phase F-11 makes the tool frame aware. With frames wired, an omitted
// `frame:` fans out across every configured frame's vault_subtree and
// labels each hit with its source frame; an explicit `frame:` arg
// restricts to that one frame's subtree. Legacy single shelf mode
// (no frames configured) behaves identically to the pre-F-11 surface:
// no prefix, no restriction.
type NotesSearchTool struct {
	env *notesEnv
}

func NewNotesSearchTool(env *notesEnv) *NotesSearchTool { return &NotesSearchTool{env: env} }

func (*NotesSearchTool) Name() string { return "notes_search" }

func (*NotesSearchTool) Description() string {
	return "Search your configured notes vault (OKF v0.3 or Obsidian) by free-text query, returning ranked snippets with each matching note's title and line number. Supports tag and frontmatter filters. Always operates on your default vault, use obsidian_search to query a different vault. Prefer this over `grep` for vault-scoped lookups. When frames are configured an omitted `frame:` fans out across every frame's vault_subtree and labels each hit with its source frame name; pass `frame:` to restrict to that one frame's subtree."
}

func (*NotesSearchTool) Schema() []byte {
	return []byte(`{
		"type": "object",
		"properties": {
			"query": {"type": "string", "description": "Free-text query. Case-insensitive substring match across body + frontmatter values."},
			"tag":   {"type": "string", "description": "Optional: only match notes carrying this tag (with or without #)."},
			"where": {"type": "object", "description": "Optional frontmatter filter, e.g. {\"status\": \"alpha\"}."},
			"limit": {"type": "integer", "description": "Max matches. Default 10, hard cap 50."},
			"frame": {"type": "string", "description": "Optional frame name. Restricts results to that frame's vault_subtree. When omitted, defaults to the active frame's subtree; with multiple frames configured, cross-frame results are labelled with their source frame in the frame field on each match."}
		},
		"required": ["query"]
	}`)
}

type notesSearchInput struct {
	Query string         `json:"query"`
	Tag   string         `json:"tag"`
	Where map[string]any `json:"where"`
	Limit int            `json:"limit"`
	Frame string         `json:"frame"`
}

type notesSearchResponse struct {
	Query     string             `json:"query"`
	Vault     string             `json:"vault"`
	Matches   []notesSearchMatch `json:"matches"`
	Total     int                `json:"total"`
	Truncated bool               `json:"truncated"`
}

type notesSearchMatch struct {
	// Frame is the source frame name when the env has frames wired and
	// the hit is being surfaced across multiple frames. Empty in
	// legacy single shelf mode (no frames configured) so older callers
	// see byte for byte the same JSON they did pre-F-11.
	Frame   string  `json:"frame,omitempty"`
	Path    string  `json:"path"`
	Title   string  `json:"title"`
	Snippet string  `json:"snippet"`
	Line    int     `json:"line"`
	Score   float64 `json:"score"`
}

func (t *NotesSearchTool) Execute(_ context.Context, input []byte) ([]byte, error) {
	var in notesSearchInput
	if err := json.Unmarshal(input, &in); err != nil {
		return jsonErr("parse input: %v", err)
	}
	if in.Query == "" {
		return jsonErr("missing required field: %q", "query")
	}
	abs, v, envelope, err := t.env.resolveOrError("")
	if envelope != nil {
		return envelope, err
	}
	if err != nil {
		return jsonErr("notes_search: %v", err)
	}

	targets, err := t.env.frameFanout(in.Frame)
	if err != nil {
		return jsonErr("notes_search: %v", err)
	}

	opts := notes.SearchOptions{
		Tag:   in.Tag,
		Where: in.Where,
		Limit: in.Limit,
	}

	limit := opts.Limit
	if limit <= 0 {
		limit = 10
	}
	if limit > 50 {
		limit = 50
	}

	// Single-frame query (or legacy single-shelf mode): push the subtree prefix
	// straight into the index so BM25F corpus IDF covers the whole bundle while
	// results and totals are filtered before limit truncation.
	if len(targets) == 1 {
		opts.Prefix = targets[0].Subtree
		opts.Limit = limit
		hits, total, err := v.SearchWithTotal(in.Query, opts)
		if err != nil {
			return jsonErr("notes_search: %v", err)
		}
		combined := make([]notesSearchMatch, 0, len(hits))
		for _, h := range hits {
			combined = append(combined, notesSearchMatch{
				Frame:   targets[0].Name,
				Path:    h.Path,
				Title:   h.Title,
				Snippet: h.Snippet,
				Line:    h.Line,
				Score:   h.Score,
			})
		}
		return jsonOK(notesSearchResponse{
			Query:     in.Query,
			Vault:     abs,
			Matches:   combined,
			Total:     total,
			Truncated: total > len(combined),
		})
	}

	// Cross-frame fan-out: query the bundle and attribute each hit to its
	// most-specific matching frame VaultSubtree (so a specific "work" frame
	// is not shadowed by an empty "" whole-vault frame).
	wideOpts := opts
	wideOpts.Limit = 50

	hits, _, err := v.SearchWithTotal(in.Query, wideOpts)
	if err != nil {
		return jsonErr("notes_search: %v", err)
	}

	seen := map[string]bool{}
	combined := make([]notesSearchMatch, 0, len(hits))
	for _, h := range hits {
		if seen[h.Path] {
			continue
		}
		frameName, matched := bestFrameForPath(targets, h.Path)
		if !matched {
			continue
		}
		seen[h.Path] = true
		combined = append(combined, notesSearchMatch{
			Frame:   frameName,
			Path:    h.Path,
			Title:   h.Title,
			Snippet: h.Snippet,
			Line:    h.Line,
			Score:   h.Score,
		})
	}

	sort.SliceStable(combined, func(i, j int) bool {
		return combined[i].Score > combined[j].Score
	})

	total := len(combined)
	if len(combined) > limit {
		combined = combined[:limit]
	}

	resp := notesSearchResponse{
		Query:     in.Query,
		Vault:     abs,
		Matches:   combined,
		Total:     total,
		Truncated: total > len(combined),
	}
	return jsonOK(resp)
}

var _ Tool = (*NotesSearchTool)(nil)
