package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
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
	Kind        string   `json:"kind,omitempty"`
	Description string   `json:"description,omitempty"`
	Maintainer  string   `json:"maintainer,omitempty"`
	URL         string   `json:"url"`
	Icon        string   `json:"icon,omitempty"`
	OS          []string `json:"os,omitempty"`
	LinuxCompat bool     `json:"linuxCompat,omitempty"`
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

func newCatalogDirHTTPClient() *http.Client {
	return &http.Client{
		Timeout: 10 * time.Second,
		CheckRedirect: func(req *http.Request, via []*http.Request) error {
			if len(via) >= 10 {
				return errors.New("stopped after 10 redirects")
			}
			if len(via) > 0 && via[len(via)-1].URL.Scheme == "https" && req.URL.Scheme != "https" {
				return errors.New("refusing redirect from https to non-https URL")
			}
			return nil
		},
	}
}

func (c *catalogDirCache) httpClient() *http.Client {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.client == nil {
		c.client = newCatalogDirHTTPClient()
	}
	return c.client
}

func (c *catalogDirCache) list(ctx context.Context, goos string) []directoryCatalog {
	return c.listForOSes(ctx, []string{goos})
}

func (c *catalogDirCache) listForOSes(ctx context.Context, oses []string) []directoryCatalog {
	u := c.sourceURL()
	if strings.EqualFold(u, "none") || strings.EqualFold(u, "off") {
		return []directoryCatalog{}
	}

	now := c.now()
	c.mu.Lock()
	if !c.fetchedAt.IsZero() && now.Sub(c.fetchedAt) < catalogDirTTL {
		cached := slices.Clone(c.entries)
		c.mu.Unlock()
		return filterDirectoryForOSes(cached, oses)
	}
	if !c.failedAt.IsZero() && now.Sub(c.failedAt) < catalogDirRetryWait {
		stale := slices.Clone(c.entries)
		hasStale := !c.fetchedAt.IsZero()
		c.mu.Unlock()
		if hasStale {
			return filterDirectoryForOSes(stale, oses)
		}
		return fallbackDirectoryForOSes(oses)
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
			return filterDirectoryForOSes(stale, oses)
		}
		return fallbackDirectoryForOSes(oses)
	}
	c.entries = entries
	c.fetchedAt = c.now()
	c.failedAt = time.Time{}
	c.mu.Unlock()

	return filterDirectoryForOSes(entries, oses)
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

func filterDirectoryForOSes(entries []directoryCatalog, oses []string) []directoryCatalog {
	out := []directoryCatalog{}
	for _, e := range entries {
		if len(e.OS) == 0 {
			out = append(out, e)
			continue
		}
		for _, osName := range oses {
			if slices.Contains(e.OS, osName) {
				out = append(out, e)
				break
			}
		}
	}
	return out
}

func fallbackDirectoryForOSes(oses []string) []directoryCatalog {
	seen := map[string]bool{}
	out := []directoryCatalog{}
	for _, goos := range oses {
		for _, d := range defaultCatalogs(goos) {
			if seen[d.ID] {
				continue
			}
			seen[d.ID] = true
			kind := ""
			if strings.HasPrefix(d.ID, "bases-") {
				kind = "bases"
			}
			out = append(out, directoryCatalog{
				ID:   d.ID,
				Name: d.Name,
				Kind: kind,
				URL:  d.URL,
			})
		}
	}
	return out
}

func (c *catalogDirCache) isDefaultSource() bool {
	return c.url == "" && strings.TrimSpace(os.Getenv("FJORD_CATALOG_DIRECTORY")) == ""
}

func (s *server) handleCatalogDirectory(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	// Keep generic Linux app catalogs (such as LinuxServer.io, whose s6-overlay
	// images abort without PID 1 namespaces under FreeBSD jails) out of the
	// FreeBSD directory, while offering LinuxCompat catalogs (such as Linux Bases)
	// whenever Allow Linux containers is turned on.
	entries := s.catalogDir.list(r.Context(), s.effectiveOS())
	if s.linuxContainersEnabled() {
		linuxEntries := s.catalogDir.list(r.Context(), "linux")
		for _, e := range linuxEntries {
			if !e.LinuxCompat {
				continue
			}
			if !slices.ContainsFunc(entries, func(x directoryCatalog) bool { return x.ID == e.ID || x.URL == e.URL }) {
				entries = append(entries, e)
			}
		}
	}
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(entries)
}
