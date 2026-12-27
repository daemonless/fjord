package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"log"
	"net/http"
	"os"
	"strings"
	"time"

	"github.com/daemonless/fjord/pkg/doctor"
	"github.com/daemonless/fjord/pkg/engine/podman"
)

// handleSetup reports host readiness: platform, deployment mode, and every
// doctor check with its remediation. Read-only -- the UI renders fixes as
// commands for the operator; /api/setup/install fixes the installable ones.
func (s *server) handleSetup(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	s.registerNewEngines()
	ctx, cancel := context.WithTimeout(r.Context(), 30*time.Second)
	defer cancel()
	engines := s.doctorEngines()
	// ?engine=podman,appjail asks about those engines, installed or not: the
	// setup page shows what the engines you pick would need before they are
	// on the host.
	customEngines := false
	if q := r.URL.Query().Get("engine"); q != "" {
		customEngines = true
		engines = nil
		for _, name := range strings.Split(q, ",") {
			if _, ok := descriptor(name); !ok {
				http.Error(w, "unknown engine: "+name, 400)
				return
			}
			engines = append(engines, name)
		}
	}
	appData := ""
	if !customEngines {
		appData = s.configuredDoctorAppData()
	}
	// ?tz= is the browser's zone, for the timezone check to offer.
	report := doctor.Run(ctx, doctor.Config{Engines: engines, FjordRoot: s.fjordRoot, AppData: appData, TimeZone: r.URL.Query().Get("tz")})
	if !customEngines && !s.linuxContainersEnabled() && !s.anyStackLinuxCompat() {
		for i := range report.Checks {
			if report.Checks[i].ID == "linuxulator" && report.Checks[i].Status != doctor.OK {
				report.Checks[i].Status = doctor.OK
				report.Checks[i].Detail = "off in Settings -> Extensions; no stack uses Linux containers"
				report.Checks[i].Installable = false
				report.Checks[i].Fix = ""
			}
		}
	}
	complete := ctx.Err() == nil
	if complete {
		for _, c := range report.Checks {
			if c.Status == doctor.Unknown {
				complete = false
				break
			}
		}
	}
	if !customEngines && complete {
		s.applyConditionsReport(engines, report)
	}
	w.Header().Set("Content-Type", "application/json")
	// muted: the checks whose banner the operator turned off, so the System
	// page can offer it back.
	json.NewEncoder(w).Encode(struct {
		doctor.Report
		Muted []string `json:"muted"`
	}{report, append([]string{}, loadSettings(s.fjordRoot).MutedChecks...)})
}

// handleSetupInstall fixes one doctor check itself: POST {"id": "epair"}
// runs that check's installer (a pinned, checksummed download, or "pkg
// install" of its package). The page runs the checks again afterwards.
//
// With ?stream=1 the answer is the installer's terminal session as it
// happens, ending in a line "[done]" or "[error] <why>": the status is sent
// before the outcome is known.
func (s *server) handleSetupInstall(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	if !s.requireStepUp(w, r) {
		return
	}
	var req struct {
		ID       string `json:"id"`
		TimeZone string `json:"timezone"` // the browser's, for the timezone check
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil || req.ID == "" {
		http.Error(w, "id required", 400)
		return
	}
	if !validCheckID(req.ID) {
		http.Error(w, "invalid check id", http.StatusBadRequest)
		return
	}
	// Outlives the request: a closed tab must not SIGKILL pkg mid-transaction.
	ctx, cancel := context.WithTimeout(context.WithoutCancel(r.Context()), 5*time.Minute)
	defer cancel()
	appData := ""
	if locs := s.appDataLocations(); len(locs) > 0 {
		appData = locs[0]
	}
	cfg := doctor.Config{Engines: s.doctorEngines(), FjordRoot: s.fjordRoot, AppData: appData, TimeZone: req.TimeZone}
	if r.URL.Query().Get("stream") == "1" {
		w.Header().Set("Content-Type", "text/plain; charset=utf-8")
		w.Header().Set("X-Content-Type-Options", "nosniff")
		w.WriteHeader(http.StatusOK)
		out := flushWriter{w}
		if err := doctor.Install(ctx, cfg, req.ID, out); err != nil {
			fmt.Fprintf(out, "[error] %v\n", err)
			return
		}
		podman.ForgetNetworkBackend()
		log.Printf("setup: installed what the %q check needs", req.ID)
		s.registerNewEngines()
		s.triggerConditions()
		fmt.Fprintln(out, "[done]")
		return
	}
	var out bytes.Buffer
	if err := doctor.Install(ctx, cfg, req.ID, &out); err != nil {
		http.Error(w, err.Error()+"\n"+out.String(), 500)
		return
	}
	podman.ForgetNetworkBackend()
	log.Printf("setup: installed what the %q check needs", req.ID)
	s.registerNewEngines()
	s.triggerConditions()
	w.WriteHeader(http.StatusNoContent)
}

// logDoctor runs the doctor once at startup and logs every non-ok check, so a
// mis-provisioned host is named in the daemon log before the first stack-up
// fails cryptically.
//
// EVERY registered engine, not just the default one. A host whose default is
// appjail still runs podman stacks, and checking only the default hid every
// podman problem on it -- including a missing dnsname plugin, which makes a
// multi-service stack fail in a way that looks like the app's fault.
func logDoctor(fjordRoot string, engineNames []string) {
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	report := doctor.Run(ctx, doctor.Config{Engines: engineNames, FjordRoot: fjordRoot})
	log.Printf("doctor: %s, %s mode, engines %s", report.OS, report.Mode, strings.Join(engineNames, ", "))
	for _, c := range report.Checks {
		if c.Status == doctor.OK {
			continue
		}
		msg := c.Detail
		if c.Fix != "" {
			msg += " | fix: " + c.Fix
		}
		log.Printf("doctor: [%s] %s: %s", c.Status, c.Name, msg)
	}
}

// flushWriter sends every write to the client at once, so a long pkg install
// shows up line by line instead of all at the end.
type flushWriter struct{ w http.ResponseWriter }

// Drops a gone client's write error: returned, exec stops draining and pkg
// blocks on a full pipe.
func (f flushWriter) Write(p []byte) (int, error) {
	if _, err := f.w.Write(p); err == nil {
		if fl, ok := f.w.(http.Flusher); ok {
			fl.Flush()
		}
	}
	return len(p), nil
}

// configuredDoctorAppData returns the primary App data folder for app-data-zfs
// doctor checks only once Setup has completed, App data was explicitly set, or
// data already lives in the default folder. Before first-run Setup reaches the
// Storage step, probing the unconfigured fallback folder raises premature
// warnings about a folder Setup is about to replace with /containers.
func (s *server) configuredDoctorAppData() string {
	st := loadSettings(s.fjordRoot)
	if !st.SetupDone && len(st.AppData) == 0 && os.Getenv("FJORD_STORAGE_BASE") == "" && s.defaultAppDataUnused() {
		return ""
	}
	if locs := s.appDataLocations(); len(locs) > 0 {
		return locs[0]
	}
	return ""
}

// validCheckID restricts doctor check IDs to safe ASCII tokens so untrusted
// markup cannot be echoed into plain-text error streams.
func validCheckID(id string) bool {
	if len(id) == 0 || len(id) > 64 {
		return false
	}
	for i := 0; i < len(id); i++ {
		c := id[i]
		ok := (c >= 'a' && c <= 'z') || (c >= '0' && c <= '9') || (i > 0 && (c == '-' || c == '_' || c == '.'))
		if !ok {
			return false
		}
	}
	return true
}
