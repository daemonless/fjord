package catalog

import (
	"encoding/json"
	"os"
	"path/filepath"
)

// BaseEntry is one base OCI image repo advertised by a catalog's catalog.json
// for creating persistent jails or containers. Tags are pre-resolved into
// catalog.json at catalog build time so wizards render in 0ms without live
// registry round-trips on user networks.
type BaseEntry struct {
	ID          string   `json:"id"`
	Name        string   `json:"name"`
	Group       string   `json:"group,omitempty"`
	Repo        string   `json:"repo"`
	Description string   `json:"description,omitempty"`
	Recommended bool     `json:"recommended,omitempty"`
	DefaultTag  string   `json:"default_tag,omitempty"`
	Tags        []string `json:"tags,omitempty"`
	OS          []string `json:"os,omitempty"`
	KeepAlive   bool     `json:"keep_alive,omitempty"`
	Catalog     string   `json:"catalog,omitempty"`
}

// BaseCount returns the number of base image entries in one source's cached
// catalog.json (or the local seed when id == LocalID).
func (c *Cache) BaseCount(id string) int {
	c.mu.RLock()
	defer c.mu.RUnlock()

	dir := filepath.Join(c.dir, safeID(id))
	if id == LocalID {
		dir = c.dir
	}
	raw, err := os.ReadFile(filepath.Join(dir, "catalog.json"))
	if err != nil {
		return 0
	}
	var doc struct {
		Bases []BaseEntry `json:"bases"`
	}
	if json.Unmarshal(raw, &doc) != nil {
		return 0
	}
	return len(doc.Bases)
}

// SourceKind returns the explicit top-level kind ("apps" or "bases") declared
// in one source's cached catalog.json, or "" when unset or unfetched.
func (c *Cache) SourceKind(id string) string {
	c.mu.RLock()
	defer c.mu.RUnlock()

	dir := filepath.Join(c.dir, safeID(id))
	if id == LocalID {
		dir = c.dir
	}
	raw, err := os.ReadFile(filepath.Join(dir, "catalog.json"))
	if err != nil {
		return ""
	}
	var doc struct {
		Kind string `json:"kind"`
	}
	if json.Unmarshal(raw, &doc) != nil {
		return ""
	}
	return doc.Kind
}

// SourceOS returns the catalog-level os list declared in one source's cached
// catalog.json (or nil when unset/unfetched).
func (c *Cache) SourceOS(id string) []string {
	c.mu.RLock()
	defer c.mu.RUnlock()

	dir := filepath.Join(c.dir, safeID(id))
	if id == LocalID {
		dir = c.dir
	}
	raw, err := os.ReadFile(filepath.Join(dir, "catalog.json"))
	if err != nil {
		return nil
	}
	var doc struct {
		OS []string `json:"os"`
	}
	if json.Unmarshal(raw, &doc) != nil {
		return nil
	}
	return doc.OS
}

// Bases returns all base OCI image repos from enabled cached catalogs (plus
// any local seed catalog), filtered by runsOn (when non-nil) and deduplicated
// by repo.
func (c *Cache) Bases(runsOn func(osList []string) bool) []BaseEntry {
	c.mu.RLock()
	defer c.mu.RUnlock()

	var out []BaseEntry
	seen := map[string]bool{}
	readDir := func(srcID, dir string) {
		raw, err := os.ReadFile(filepath.Join(dir, "catalog.json"))
		if err != nil {
			return
		}
		var doc struct {
			OS    []string    `json:"os"`
			Bases []BaseEntry `json:"bases"`
		}
		if json.Unmarshal(raw, &doc) != nil {
			return
		}
		for _, b := range doc.Bases {
			if b.Repo == "" || seen[b.Repo] {
				continue
			}
			osList := b.OS
			if len(osList) == 0 {
				osList = doc.OS
			}
			if runsOn != nil && len(osList) > 0 && !runsOn(osList) {
				continue
			}
			b.OS = osList
			b.Catalog = srcID
			seen[b.Repo] = true
			out = append(out, b)
		}
	}

	if c.LocalSeed() {
		readDir(LocalID, c.dir)
	}
	for _, s := range c.Sources() {
		if s.Disabled {
			continue
		}
		readDir(s.ID, filepath.Join(c.dir, safeID(s.ID)))
	}
	return out
}
