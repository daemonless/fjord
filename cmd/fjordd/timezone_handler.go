package main

import (
	"encoding/json"
	"net/http"
	"strings"
	"time"

	"github.com/daemonless/fjord/pkg/timezone"
)

type timezoneResponse struct {
	Timezone  string `json:"timezone"`
	Host      string `json:"host"`
	Effective string `json:"effective"`
}

func (s *server) configuredTimezone() string {
	return strings.TrimSpace(loadSettings(s.fjordRoot).Timezone)
}

func (s *server) effectiveTimezone() string {
	return timezone.Effective(s.configuredTimezone(), timezone.DetectHost())
}

func (s *server) timezoneLocation() *time.Location {
	return timezone.Location(s.effectiveTimezone())
}

func (s *server) now() time.Time {
	return time.Now().In(s.timezoneLocation())
}

func (s *server) timezonePayload() timezoneResponse {
	cfg := s.configuredTimezone()
	host := timezone.DetectHost()
	return timezoneResponse{
		Timezone:  cfg,
		Host:      host,
		Effective: timezone.Effective(cfg, host),
	}
}

func (s *server) handleTimezoneSettings(w http.ResponseWriter, r *http.Request) {
	switch r.Method {
	case http.MethodGet:
		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(s.timezonePayload())
	case http.MethodPut:
		var body struct {
			Timezone string `json:"timezone"`
		}
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			http.Error(w, "invalid json", http.StatusBadRequest)
			return
		}
		tz := strings.TrimSpace(body.Timezone)
		if tz != "" && !timezone.Valid(tz) {
			http.Error(w, "invalid timezone: "+tz, http.StatusBadRequest)
			return
		}
		if err := updateSettings(s.fjordRoot, func(st *savedSettings) {
			st.Timezone = tz
		}); err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(s.timezonePayload())
	default:
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
	}
}
