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

func TestStorageLocationTailoredZFSHints(t *testing.T) {
	t.Setenv("FJORD_STORAGE_BASE", "")
	root := t.TempDir()
	nested := filepath.Join(root, "containers")
	if err := os.MkdirAll(filepath.Join(nested, "radarr"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := saveSettings(root, savedSettings{AppData: []string{"/containers", nested, "/apps"}}); err != nil {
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
			return dataset.LocationPlan{Path: dir, Reason: dir + " already has files in it"}
		},
		func(dir string) (string, error) { return "zroot/apps", nil },
	)

	rec := httptest.NewRecorder()
	s.handleStorageDatasets(rec, httptest.NewRequest(http.MethodGet, "/api/settings/storage/datasets", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("GET datasets = %d: %s", rec.Code, rec.Body.String())
	}
	var resp storageDatasetsResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
		t.Fatal(err)
	}
	if len(resp.Locations) != 3 {
		t.Fatalf("locations = %+v, want 3", resp.Locations)
	}

	// Top-level non-empty /containers gets a copy-and-swap snippet for zroot/containers.
	topLoc := resp.Locations[0]
	for _, want := range []string{
		"zfs create -o mountpoint=/containers.zfs-new zroot/containers",
		"cp -a /containers/. /containers.zfs-new/",
		"mv /containers /containers.pre-zfs",
		"zfs set mountpoint=/containers zroot/containers",
	} {
		if !strings.Contains(topLoc.ZFSCreateHint, want) {
			t.Errorf("top-level non-empty ZFSCreateHint missing %q:\n%s", want, topLoc.ZFSCreateHint)
		}
	}

	// Nested non-empty /var/db/fjord/containers never suggests zroot/var/db/...; falls back to /containers.
	nestedLoc := resp.Locations[1]
	if strings.Contains(nestedLoc.ZFSCreateHint, "var/") || !strings.Contains(nestedLoc.ZFSCreateHint, "mountpoint=/containers") {
		t.Fatalf("nested location should suggest /containers, got:\n%s", nestedLoc.ZFSCreateHint)
	}

	// Creatable location gets a 1-line zfs create hint tailored to /apps and zroot/apps.
	appsLoc := resp.Locations[2]
	if !appsLoc.Creatable || appsLoc.ZFSCreateHint != "zfs create -o mountpoint=/apps zroot/apps" {
		t.Fatalf("unexpected creatable location hint: %+v", appsLoc)
	}
}

func TestStorageSettingsMultiPoolPreviewAndCreate(t *testing.T) {
	t.Setenv("FJORD_STORAGE_BASE", "")
	root := t.TempDir()
	s := &server{
		fjordRoot: root,
		manager:   stack.NewManager(filepath.Join(root, "stacks")),
	}
	stubZFSStorageHooks(t, false,
		func(dir string) dataset.LocationPlan {
			return dataset.LocationPlan{Path: dir, Dataset: "zroot/containers", Pool: "zroot", Creatable: true}
		},
		func(dir string) (string, error) {
			return "zroot/containers", nil
		},
	)
	oldPools := listStoragePoolsFn
	oldPlanPool := planLocationInPoolFn
	oldCreatePool := createLocationInPoolFn
	listStoragePoolsFn = func(context.Context) []dataset.PoolInfo {
		return []dataset.PoolInfo{
			{Name: "zroot", AvailableBytes: 15_000_000_000},
			{Name: "tank", Mountpoint: "/mnt/tank", AvailableBytes: 8_000_000_000_000},
		}
	}
	planLocationInPoolFn = func(_ context.Context, dir, pool string) dataset.LocationPlan {
		return dataset.LocationPlan{Path: dir, Dataset: pool + "/" + strings.TrimPrefix(dir, "/"), Pool: pool, Creatable: true}
	}
	var createdPool string
	createLocationInPoolFn = func(_ context.Context, dir, pool string) (string, error) {
		createdPool = pool
		return pool + "/" + strings.TrimPrefix(dir, "/"), nil
	}
	t.Cleanup(func() {
		listStoragePoolsFn = oldPools
		planLocationInPoolFn = oldPlanPool
		createLocationInPoolFn = oldCreatePool
	})

	// 1. GET /api/settings/storage lists both pools with free space.
	getRec := httptest.NewRecorder()
	s.handleStorageSettings(getRec, httptest.NewRequest(http.MethodGet, "/api/settings/storage", nil))
	if getRec.Code != http.StatusOK {
		t.Fatalf("GET storage = %d: %s", getRec.Code, getRec.Body.String())
	}
	var stResp struct {
		Pools []dataset.PoolInfo `json:"pools"`
	}
	if err := json.Unmarshal(getRec.Body.Bytes(), &stResp); err != nil {
		t.Fatal(err)
	}
	if len(stResp.Pools) != 2 || stResp.Pools[1].Name != "tank" {
		t.Fatalf("expected 2 pools [zroot, tank], got %+v", stResp.Pools)
	}

	// 2. Preview with ?preview=/containers&pool=tank previews tank/containers.
	prevRec := httptest.NewRecorder()
	s.handleStorageDatasets(prevRec, httptest.NewRequest(http.MethodGet, "/api/settings/storage/datasets?preview=/containers&pool=tank", nil))
	if prevRec.Code != http.StatusOK {
		t.Fatalf("GET preview = %d: %s", prevRec.Code, prevRec.Body.String())
	}
	var dsResp storageDatasetsResponse
	if err := json.Unmarshal(prevRec.Body.Bytes(), &dsResp); err != nil {
		t.Fatal(err)
	}
	if dsResp.Preview == nil || dsResp.Preview.TargetDataset != "tank/containers" || dsResp.Preview.Pool != "tank" {
		t.Fatalf("unexpected preview: %+v", dsResp.Preview)
	}

	// 3. POST /api/settings/storage creates tank/containers when pool="tank".
	postRec := httptest.NewRecorder()
	s.handleStorageSettings(postRec, httptest.NewRequest(http.MethodPost, "/api/settings/storage",
		strings.NewReader(`{"locations":["/containers"],"createDataset":true,"pool":"tank"}`)))
	if postRec.Code != http.StatusOK {
		t.Fatalf("POST storage = %d: %s", postRec.Code, postRec.Body.String())
	}
	if createdPool != "tank" {
		t.Fatalf("createdPool = %q, want tank", createdPool)
	}
}
