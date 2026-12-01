package main

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestHandleTimezoneSettings(t *testing.T) {
	s := &server{fjordRoot: t.TempDir()}

	// Initial GET: empty override, effective is host or UTC.
	rec := httptest.NewRecorder()
	s.handleTimezoneSettings(rec, httptest.NewRequest(http.MethodGet, "/api/settings/timezone", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("GET status = %d", rec.Code)
	}
	var got timezoneResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil {
		t.Fatal(err)
	}
	if got.Timezone != "" || got.Effective == "" {
		t.Fatalf("initial payload = %+v", got)
	}

	// PUT valid timezone persists and overrides effective.
	rec = httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPut, "/api/settings/timezone", strings.NewReader(`{"timezone":"America/Chicago"}`))
	s.handleTimezoneSettings(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("PUT valid status = %d: %s", rec.Code, rec.Body.String())
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil {
		t.Fatal(err)
	}
	if got.Timezone != "America/Chicago" || got.Effective != "America/Chicago" {
		t.Fatalf("after PUT valid = %+v", got)
	}
	if gotLoc := s.timezoneLocation().String(); gotLoc != "America/Chicago" {
		t.Fatalf("timezoneLocation = %q, want America/Chicago", gotLoc)
	}

	// PUT invalid timezone returns 400 and keeps previous setting.
	rec = httptest.NewRecorder()
	req = httptest.NewRequest(http.MethodPut, "/api/settings/timezone", strings.NewReader(`{"timezone":"Mars/Olympus"}`))
	s.handleTimezoneSettings(rec, req)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("PUT invalid status = %d, want 400", rec.Code)
	}
	if s.configuredTimezone() != "America/Chicago" {
		t.Fatalf("configured timezone changed after invalid PUT: %q", s.configuredTimezone())
	}

	// PUT empty string clears override back to automatic.
	rec = httptest.NewRecorder()
	req = httptest.NewRequest(http.MethodPut, "/api/settings/timezone", strings.NewReader(`{"timezone":""}`))
	s.handleTimezoneSettings(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("PUT clear status = %d", rec.Code)
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil {
		t.Fatal(err)
	}
	if got.Timezone != "" {
		t.Fatalf("after clear = %+v", got)
	}
}
