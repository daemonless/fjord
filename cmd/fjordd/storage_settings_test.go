package main

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/daemonless/fjord/pkg/dataset"
	"github.com/daemonless/fjord/pkg/stack"
)

func stubZFSStorageHooks(t *testing.T, jailed bool, planFn func(string) dataset.LocationPlan, createFn func(string) (string, error)) {
	t.Helper()
	oldHas := hasZFSStorageFn
	oldPlan := planLocationDatasetFn
	oldCreate := createLocationDatasetFn
	oldJailed := storageJailedFn

	hasZFSStorageFn = func(context.Context) bool { return true }
	storageJailedFn = func() bool { return jailed }
	planLocationDatasetFn = func(_ context.Context, dir string) dataset.LocationPlan {
		return planFn(dir)
	}
	createLocationDatasetFn = func(_ context.Context, dir string) (string, error) {
		return createFn(dir)
	}
	t.Cleanup(func() {
		hasZFSStorageFn = oldHas
		planLocationDatasetFn = oldPlan
		createLocationDatasetFn = oldCreate
		storageJailedFn = oldJailed
	})
}

func TestStorageSettingsFreshZFSHostSuggestsContainers(t *testing.T) {
	t.Setenv("FJORD_STORAGE_BASE", "")
	root := t.TempDir()
	s := &server{
		fjordRoot: root,
		manager:   stack.NewManager(filepath.Join(root, "stacks")),
	}
	stubZFSStorageHooks(t, false,
		func(dir string) dataset.LocationPlan {
			if dir == "/containers" {
				return dataset.LocationPlan{Path: "/containers", Dataset: "zroot/containers", Creatable: true}
			}
			return dataset.LocationPlan{Path: dir, Reason: "plain folder"}
		},
		func(dir string) (string, error) {
			return "zroot/containers", nil
		},
	)

	rec := httptest.NewRecorder()
	s.handleStorageSettings(rec, httptest.NewRequest(http.MethodGet, "/api/settings/storage", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("GET = %d: %s", rec.Code, rec.Body.String())
	}
	var got struct {
		Configured        bool     `json:"configured"`
		DefaultHasData    bool     `json:"defaultHasData"`
		HasZFS            bool     `json:"hasZfs"`
		CanCreateDataset  bool     `json:"canCreateDataset"`
		SuggestedLocation string   `json:"suggestedLocation"`
		SuggestedDataset  string   `json:"suggestedDataset"`
		Locations         []string `json:"locations"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil {
		t.Fatal(err)
	}
	if got.Configured || got.DefaultHasData {
		t.Fatalf("expected unconfigured empty default, got %+v", got)
	}
	if !got.HasZFS || !got.CanCreateDataset || got.SuggestedLocation != "/containers" || got.SuggestedDataset != "zroot/containers" {
		t.Fatalf("unexpected ZFS suggestion: %+v", got)
	}
}

func TestStorageSettingsPostCreateDatasetAndFailureLeavesSettingsUntouched(t *testing.T) {
	t.Setenv("FJORD_STORAGE_BASE", "")
	root := t.TempDir()
	s := &server{fjordRoot: root}

	var created []string
	failCreate := false
	stubZFSStorageHooks(t, false,
		func(dir string) dataset.LocationPlan {
			return dataset.LocationPlan{Path: dir, Dataset: "zroot/containers", Creatable: true}
		},
		func(dir string) (string, error) {
			if failCreate {
				return "", errors.New("/containers already has files in it")
			}
			created = append(created, dir)
			return "zroot/containers", nil
		},
	)

	// Failure must return 400 and not persist AppData.
	failCreate = true
	badRec := httptest.NewRecorder()
	s.handleStorageSettings(badRec, httptest.NewRequest(http.MethodPost, "/api/settings/storage",
		strings.NewReader(`{"locations":["/containers"],"createDataset":true}`)))
	if badRec.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 on create failure, got %d: %s", badRec.Code, badRec.Body.String())
	}
	if len(loadSettings(root).AppData) != 0 {
		t.Fatalf("AppData persisted despite dataset failure: %v", loadSettings(root).AppData)
	}

	// Success creates the dataset and persists ["/containers"].
	failCreate = false
	okRec := httptest.NewRecorder()
	s.handleStorageSettings(okRec, httptest.NewRequest(http.MethodPost, "/api/settings/storage",
		strings.NewReader(`{"locations":["/containers"],"createDataset":true}`)))
	if okRec.Code != http.StatusOK {
		t.Fatalf("POST = %d: %s", okRec.Code, okRec.Body.String())
	}
	if len(created) != 1 || created[0] != "/containers" {
		t.Fatalf("created = %v, want [/containers]", created)
	}
	saved := loadSettings(root).AppData
	if len(saved) != 1 || saved[0] != "/containers" {
		t.Fatalf("saved AppData = %v, want [/containers]", saved)
	}
}

func TestStorageDatasetsOneClickCreateReplacesUnusedDefaultOrPreservesPopulatedDefault(t *testing.T) {
	t.Setenv("FJORD_STORAGE_BASE", "")
	root := t.TempDir()
	defDir := filepath.Join(root, "containers")
	if err := saveSettings(root, savedSettings{AppData: []string{defDir}}); err != nil {
		t.Fatal(err)
	}
	s := &server{
		fjordRoot: root,
		manager:   stack.NewManager(filepath.Join(root, "stacks")),
	}
	stubZFSStorageHooks(t, false,
		func(dir string) dataset.LocationPlan {
			if dir == "/apps" {
				return dataset.LocationPlan{Path: "/apps", Dataset: "zroot/apps", Creatable: true}
			}
			return dataset.LocationPlan{Path: "/containers", Dataset: "zroot/containers", Creatable: true}
		},
		func(dir string) (string, error) {
			return "zroot/" + strings.TrimPrefix(dir, "/"), nil
		},
	)

	// Preview query works and rejects system dirs.
	prevRec := httptest.NewRecorder()
	s.handleStorageDatasets(prevRec, httptest.NewRequest(http.MethodGet, "/api/settings/storage/datasets?preview=/apps", nil))
	if prevRec.Code != http.StatusOK {
		t.Fatalf("GET datasets = %d: %s", prevRec.Code, prevRec.Body.String())
	}
	var dsResp storageDatasetsResponse
	if err := json.Unmarshal(prevRec.Body.Bytes(), &dsResp); err != nil {
		t.Fatal(err)
	}
	if dsResp.Preview == nil || !dsResp.Preview.Creatable || dsResp.Preview.TargetDataset != "zroot/apps" {
		t.Fatalf("unexpected preview: %+v", dsResp.Preview)
	}

	// Case 1: unused /var/db/fjord/containers placeholder is replaced cleanly.
	rec1 := httptest.NewRecorder()
	s.handleStorageDatasets(rec1, httptest.NewRequest(http.MethodPost, "/api/settings/storage/datasets",
		strings.NewReader(`{"path":"/containers","makeDefault":true}`)))
	if rec1.Code != http.StatusOK {
		t.Fatalf("POST datasets = %d: %s", rec1.Code, rec1.Body.String())
	}
	if got := loadSettings(root).AppData; len(got) != 1 || got[0] != "/containers" {
		t.Fatalf("expected unused default replaced with [/containers], got %v", got)
	}

	// Case 2: when /var/db/fjord/containers already holds an app folder, keep it second for migration.
	root2 := t.TempDir()
	defDir2 := filepath.Join(root2, "containers")
	if err := os.MkdirAll(filepath.Join(defDir2, "radarr"), 0o755); err != nil {
		t.Fatal(err)
	}
	s2 := &server{
		fjordRoot: root2,
		manager:   stack.NewManager(filepath.Join(root2, "stacks")),
	}
	rec2 := httptest.NewRecorder()
	s2.handleStorageDatasets(rec2, httptest.NewRequest(http.MethodPost, "/api/settings/storage/datasets",
		strings.NewReader(`{"path":"/containers","makeDefault":true}`)))
	if rec2.Code != http.StatusOK {
		t.Fatalf("POST datasets (populated) = %d: %s", rec2.Code, rec2.Body.String())
	}
	got2 := loadSettings(root2).AppData
	if len(got2) != 2 || got2[0] != "/containers" || got2[1] != defDir2 {
		t.Fatalf("expected [/containers, %s], got %v", defDir2, got2)
	}
}
