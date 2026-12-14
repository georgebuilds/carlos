package notes

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
)

// Cache is the process-wide registry of opened vaults, keyed by
// (absolute path, resolved format). The 7 notes_* tools share one Cache so a
// vault opened by notes_get is reused by notes_search, notes_backlinks, etc.
//
// Opens are lazy + idempotent: calling Open(path) twice returns the
// SAME *VaultIndex without re-walking the tree. Concurrent first-opens
// for the same key are coalesced via sync.Once per entry.
type Cache struct {
	excludes []string

	mu     sync.Mutex
	vaults map[cacheKey]*cacheEntry
}

type cacheKey struct {
	abs    string
	format string
}

// cacheEntry wraps a VaultIndex with a sync.Once so the lazy build
// happens at most once per (path, format). err is captured under the same Once
// so a failed first-open propagates to every concurrent caller without
// re-trying.
type cacheEntry struct {
	once  sync.Once
	index *VaultIndex
	err   error
}

// NewCache returns an empty Cache. excludes is the shared glob list
// from cfg.Vault.Exclude - every VaultIndex opened through this Cache
// uses the same patterns. Callers that need per-vault excludes (out of
// scope for v0) can construct a separate Cache.
func NewCache(excludes []string) *Cache {
	out := &Cache{
		excludes: append([]string(nil), excludes...),
		vaults:   map[cacheKey]*cacheEntry{},
	}
	return out
}

// Open returns the VaultIndex for vault rooted at path using automatic format
// resolution (OKF v0.3 for declared OKF or empty directories; legacy Obsidian
// for existing vaults with .obsidian/ or untyped .md notes).
func (c *Cache) Open(path string) (*VaultIndex, error) {
	return c.OpenWithFormat(path, "")
}

// OpenWithFormat returns the VaultIndex for vault rooted at path under the
// requested format ("okf", "obsidian", or "" for auto-detection).
func (c *Cache) OpenWithFormat(path, format string) (*VaultIndex, error) {
	if path == "" {
		return nil, ErrNoVaultConfigured
	}
	abs, err := canonicalisePath(path)
	if err != nil {
		return nil, err
	}
	resolvedFormat, err := ResolveVaultFormat(format, abs)
	if err != nil {
		return nil, err
	}
	return c.openKey(cacheKey{abs: abs, format: resolvedFormat})
}

// OpenExternal opens an arbitrary external vault (used by obsidian_* tools):
// defaults to Obsidian mode unless root index.md explicitly declares okf_version.
func (c *Cache) OpenExternal(path string) (*VaultIndex, error) {
	if path == "" {
		return nil, ErrNoVaultConfigured
	}
	abs, err := canonicalisePath(path)
	if err != nil {
		return nil, err
	}
	resolvedFormat := ResolveExternalVaultFormat(abs)
	return c.openKey(cacheKey{abs: abs, format: resolvedFormat})
}

func (c *Cache) openKey(key cacheKey) (*VaultIndex, error) {
	c.mu.Lock()
	entry, ok := c.vaults[key]
	if !ok {
		entry = &cacheEntry{}
		c.vaults[key] = entry
	}
	c.mu.Unlock()

	entry.once.Do(func() {
		vi, oerr := newVaultIndexWithFormat(key.abs, key.format, c.excludes)
		entry.index = vi
		entry.err = oerr
	})
	return entry.index, entry.err
}

// ResetPath drops all cached entries for path (across all formats), letting a
// subsequent Open(path) re-walk from scratch.
func (c *Cache) ResetPath(path string) {
	abs, err := canonicalisePath(path)
	if err != nil {
		return
	}
	c.mu.Lock()
	for k := range c.vaults {
		if k.abs == abs {
			delete(c.vaults, k)
		}
	}
	c.mu.Unlock()
}

// Keys returns every unique cached vault path, sorted. Test-only; not used
// from the tool layer.
func (c *Cache) Keys() []string {
	c.mu.Lock()
	defer c.mu.Unlock()
	seen := make(map[string]bool, len(c.vaults))
	out := make([]string, 0, len(c.vaults))
	for k := range c.vaults {
		if seen[k.abs] {
			continue
		}
		seen[k.abs] = true
		out = append(out, k.abs)
	}
	sort.Strings(out)
	return out
}

// canonicalisePath expands ~, resolves to an absolute path, and
// applies filepath.Clean. Returns the cleaned path or an error if the
// home directory cannot be resolved for a ~-prefixed path.
func canonicalisePath(path string) (string, error) {
	if path == "" {
		return "", ErrNoVaultConfigured
	}
	expanded, err := expandHome(path)
	if err != nil {
		return "", err
	}
	abs, err := filepath.Abs(expanded)
	if err != nil {
		return "", fmt.Errorf("notes: abs %s: %w", path, err)
	}
	return filepath.Clean(abs), nil
}

// expandHome resolves a leading `~` (alone or with `/`) against the
// current user's home directory. Other tilde forms (`~user/`) are not
// supported in v0 - callers using those should pass an absolute path.
func expandHome(path string) (string, error) {
	if !strings.HasPrefix(path, "~") {
		return path, nil
	}
	if path != "~" && !strings.HasPrefix(path, "~/") {
		return "", errors.New("notes: only `~` and `~/` tilde forms are supported")
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return "", fmt.Errorf("notes: user home: %w", err)
	}
	if path == "~" {
		return home, nil
	}
	return filepath.Join(home, path[2:]), nil
}

// VaultConfig is the minimal interface the tool layer's resolve helper
// expects: just the configured vault Path. The actual config struct
// lives in internal/config but the notes package can't import that
// (config imports schedule which imports tools - circular). Duck-typing
// via an interface keeps the dependency arrow one-way.
type VaultConfig interface {
	VaultPath() string
}

// ResolveVaultPath returns the effective vault path for a tool call:
// per-call wins over cfg.Vault.Path; both empty returns
// ErrNoVaultConfigured. ~ expansion is applied to the chosen path.
//
// This is the load-bearing function for the "ONE vault by default,
// optional per-call override" contract from the proposal.
func ResolveVaultPath(cfgPath, perCallVault string) (string, error) {
	chosen := strings.TrimSpace(perCallVault)
	if chosen == "" {
		chosen = strings.TrimSpace(cfgPath)
	}
	if chosen == "" {
		return "", ErrNoVaultConfigured
	}
	return canonicalisePath(chosen)
}
