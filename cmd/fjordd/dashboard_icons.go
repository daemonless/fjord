package main

import (
	_ "embed"
	"encoding/json"
	"errors"
	"net/http"
	"time"
)

//go:embed dashboard_icons_data.json
var dashboardIconsJSON []byte

type dashboardIconEntry struct {
	Slug    string   `json:"slug"`
	Ext     string   `json:"ext"`
	Aliases []string `json:"aliases,omitempty"`
}

// dashboardIconAllowlist maps each known dashboard-icons slug to its preferred
// extension ("svg" or "png"). Overridable base URL and HTTP client support tests.
var (
	dashboardIconAllowlist   map[string]string
	dashboardIconsBaseURL    = "https://cdn.jsdelivr.net/gh/homarr-labs/dashboard-icons@main"
	dashboardIconsHTTPClient = &http.Client{
		Timeout: 10 * time.Second,
		CheckRedirect: func(req *http.Request, via []*http.Request) error {
			if len(via) >= 5 {
				return errors.New("stopped after 5 redirects")
			}
			if len(via) > 0 && via[len(via)-1].URL.Scheme == "https" && req.URL.Scheme != "https" {
				return errors.New("refusing redirect from https to non-https URL")
			}
			return nil
		},
	}
)

func init() {
	var entries []dashboardIconEntry
	if err := json.Unmarshal(dashboardIconsJSON, &entries); err != nil {
		panic("invalid embedded dashboard_icons_data.json: " + err.Error())
	}
	dashboardIconAllowlist = make(map[string]string, len(entries))
	for _, e := range entries {
		if e.Slug != "" && (e.Ext == "svg" || e.Ext == "png") {
			dashboardIconAllowlist[e.Slug] = e.Ext
		}
	}
}

// handleDashboardIcons serves GET /api/dashboard-icons from the embedded index.
func (s *server) handleDashboardIcons(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "public, max-age=3600")
	_, _ = w.Write(dashboardIconsJSON)
}
