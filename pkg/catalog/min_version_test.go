package catalog

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
)

func TestCatalogVersionSupported(t *testing.T) {
	cases := []struct {
		in   string
		want bool
	}{
		{"", true},
		{"0.1", true},
		{"0.2", true},
		{"0.3", false},
		{"1.0", false},
		{"0.2.0", false},
		{"invalid", false},
	}
	for _, tc := range cases {
		if got := CatalogVersionSupported(tc.in); got != tc.want {
			t.Errorf("CatalogVersionSupported(%q) = %v, want %v", tc.in, got, tc.want)
		}
	}
}

func TestMergedFiltersMinCatalogVersion(t *testing.T) {
	dir := t.TempDir()
	srcDir := filepath.Join(dir, "main")
	if err := os.MkdirAll(srcDir, 0o755); err != nil {
		t.Fatal(err)
	}
	doc := `{
  "catalog_name": "Test",
  "fjord_version": "0.1",
  "maintainer": "test",
  "generated": "2026-01-01T00:00:00Z",
  "apps": [
    {"id": "legacy", "name": "Legacy", "category": "Apps", "class": "service", "manifest_url": "manifests/legacy.yaml", "variants": []},
    {"id": "current", "name": "Current", "category": "Apps", "class": "service", "manifest_url": "manifests/current.yaml", "variants": [], "min_catalog_version": "0.2"},
    {"id": "future", "name": "Future", "category": "Apps", "class": "service", "manifest_url": "manifests/future.yaml", "variants": [], "min_catalog_version": "0.3"},
    {"id": "bogus", "name": "Bogus", "category": "Apps", "class": "service", "manifest_url": "manifests/bogus.yaml", "variants": [], "min_catalog_version": "nope"}
  ]
}`
	if err := os.WriteFile(filepath.Join(srcDir, "catalog.json"), []byte(doc), 0o644); err != nil {
		t.Fatal(err)
	}
	c := New(dir, []Source{{ID: "main", Name: "Main", URL: "https://example.invalid/main"}})
	raw, err := c.Merged()
	if err != nil {
		t.Fatalf("Merged: %v", err)
	}
	var out struct {
		Apps []struct {
			ID string `json:"id"`
		} `json:"apps"`
	}
	if err := json.Unmarshal(raw, &out); err != nil {
		t.Fatalf("unmarshal merged: %v", err)
	}
	var ids []string
	for _, a := range out.Apps {
		ids = append(ids, a.ID)
	}
	if len(ids) != 2 || ids[0] != "current" || ids[1] != "legacy" {
		t.Fatalf("Merged apps = %v, want [current legacy]", ids)
	}
}
