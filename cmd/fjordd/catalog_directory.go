package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"runtime"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/daemonless/fjord/pkg/catalog"
)

const (
	defaultCatalogDirectoryURL = "https://catalog.daemonless.io/v1/catalogs.json"
	catalogDirTTL              = time.Hour
	catalogDirRetryWait        = 30 * time.Second
)

type directoryCatalog struct {
	ID          string   `json:"id"`
	Name        string   `json:"name"`
	Description string   `json:"description,omitempty"`
	Maintainer  string   `json:"maintainer,omitempty"`
	URL         string   `json:"url"`
	Icon        string   `json:"icon,omitempty"`
	OS          []string `json:"os,omitempty"`
	Engines     []string `json:"engines,omitempty"`
}

// catalogDirCache holds the remote directory of known catalogs with a bounded
// age so page loads do not hit the network on every visit.
type catalogDirCache struct {
	mu        sync.Mutex
	url       string
	client    *http.Client
	nowFn     func() time.Time
	entries   []directoryCatalog
	fetchedAt time.Time
	failedAt  time.Time
}

func (c *catalogDirCache) sourceURL() string {
	if c.url != "" {
		return strings.TrimSpace(c.url)
	}
	if env := strings.TrimSpace(os.Getenv("FJORD_CATALOG_DIRECTORY")); env != "" {
		return env
	}
	return defaultCatalogDirectoryURL
}

func (c *catalogDirCache) now() time.Time {
	if c.nowFn != nil {
		return c.nowFn()
	}
	return time.Now()
}

func (c *catalogDirCache) httpClient() *http.Client {
	if c.client != nil {
		return c.client
	}
	return &http.Client{Timeout: 10 * time.Second}
}

func (c *catalogDirCache) list(ctx context.Context, goos string) []directoryCatalog {
	u := c.sourceURL()
	if strings.EqualFold(u, "none") || strings.EqualFold(u, "off") {
		return []directoryCatalog{}
	}

	now := c.now()
	c.mu.Lock()
	if !c.fetchedAt.IsZero() && now.Sub(c.fetchedAt) < catalogDirTTL {
		cached := slices.Clone(c.entries)
		c.mu.Unlock()
		return filterDirectoryForOS(cached, goos)
	}
	if !c.failedAt.IsZero() && now.Sub(c.failedAt) < catalogDirRetryWait {
		stale := slices.Clone(c.entries)
		hasStale := !c.fetchedAt.IsZero()
		c.mu.Unlock()
		if hasStale {
			return filterDirectoryForOS(stale, goos)
		}
		return fallbackDirectory(goos)
	}
	c.mu.Unlock()

	entries, err := fetchCatalogDirectory(ctx, c.httpClient(), u)
	c.mu.Lock()
	if err != nil {
		c.failedAt = c.now()
		stale := slices.Clone(c.entries)
		hasStale := !c.fetchedAt.IsZero()
		c.mu.Unlock()
		if hasStale {
			return filterDirectoryForOS(stale, goos)
		}
		return fallbackDirectory(goos)
	}
	c.entries = entries
	c.fetchedAt = c.now()
	c.failedAt = time.Time{}
	c.mu.Unlock()

	return filterDirectoryForOS(entries, goos)
}

func fetchCatalogDirectory(ctx context.Context, client *http.Client, u string) ([]directoryCatalog, error) {
	reqCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(reqCtx, http.MethodGet, u, nil)
	if err != nil {
		return nil, err
	}
	resp, err := client.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("HTTP %d", resp.StatusCode)
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return nil, err
	}
	return parseCatalogDirectory(body)
}

func parseCatalogDirectory(data []byte) ([]directoryCatalog, error) {
	trimmed := bytes.TrimSpace(data)
	var raw []directoryCatalog
	if len(trimmed) > 0 && trimmed[0] == '[' {
		if err := json.Unmarshal(trimmed, &raw); err != nil {
			return nil, err
		}
	} else {
		var doc struct {
			Catalogs []directoryCatalog `json:"catalogs"`
		}
		if err := json.Unmarshal(trimmed, &doc); err != nil {
			return nil, err
		}
		raw = doc.Catalogs
	}

	out := make([]directoryCatalog, 0, len(raw))
	for _, e := range raw {
		e.Name = strings.TrimSpace(e.Name)
		e.URL = catalog.NormalizeSourceURL(e.URL)
		if e.Name == "" || catalog.ValidSourceURL(e.URL) != nil {
			continue
		}
		if strings.TrimSpace(e.ID) == "" {
			e.ID = slugify(e.Name)
		}
		out = append(out, e)
	}
	return out, nil
}

func filterDirectoryForOS(entries []directoryCatalog, goos string) []directoryCatalog {
	out := []directoryCatalog{}
	for _, e := range entries {
		if len(e.OS) == 0 || slices.Contains(e.OS, goos) {
			out = append(out, e)
		}
	}
	return out
}

func fallbackDirectory(goos string) []directoryCatalog {
	defaults := defaultCatalogs(goos)
	out := make([]directoryCatalog, 0, len(defaults))
	for _, d := range defaults {
		out = append(out, directoryCatalog{
			ID:   d.ID,
			Name: d.Name,
			URL:  d.URL,
		})
	}
	return out
}

func (s *server) handleCatalogDirectory(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(s.catalogDir.list(r.Context(), runtime.GOOS))
}
