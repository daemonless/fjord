package catalog

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
)

func TestNormalizeCategory(t *testing.T) {
	cases := map[string]string{
		"":                        "",
		"   ":                     "",
		"Networking":              "Network",
		"networking":              "Network",
		"  Media  &  Photos ":     "Photos & Media",
		"Photos and Media":        "Photos & Media",
		"Media Automation":        "Media Management",
		"Productivity & Docs":     "Productivity",
		"database":                "Databases",
		"Downloader":              "Downloaders",
		"Utility":                 "Utilities",
		"Backups":                 "Backup",
		"Media Server":            "Media Servers",
		"Artificial Intelligence": "AI",
		"Monitoring":              "Monitoring",
		"Home Automation":         "Home Automation",
	}
	for in, want := range cases {
		if got := NormalizeCategory(in); got != want {
			t.Errorf("NormalizeCategory(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestMergedNormalizesCategories(t *testing.T) {
	dir := t.TempDir()
	srcDir := filepath.Join(dir, "demo")
	if err := os.MkdirAll(srcDir, 0o755); err != nil {
		t.Fatal(err)
	}
	raw := `{"apps":[
		{"id":"a","name":"Alpha","category":"Networking"},
		{"id":"b","name":"Beta","category":"Media & Photos"},
		{"id":"c","name":"Gamma","category":"Security"}
	]}`
	if err := os.WriteFile(filepath.Join(srcDir, "catalog.json"), []byte(raw), 0o644); err != nil {
		t.Fatal(err)
	}
	c := New(dir, []Source{{ID: "demo", Name: "Demo", URL: "https://example.invalid"}})
	merged, err := c.Merged()
	if err != nil {
		t.Fatalf("Merged: %v", err)
	}
	var doc struct {
		Apps []struct {
			ID       string `json:"id"`
			Category string `json:"category"`
		} `json:"apps"`
	}
	if err := json.Unmarshal(merged, &doc); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	got := map[string]string{}
	for _, a := range doc.Apps {
		got[a.ID] = a.Category
	}
	if got["a"] != "Network" || got["b"] != "Photos & Media" || got["c"] != "Security" {
		t.Fatalf("unexpected merged categories: %#v", got)
	}
}

func TestMergedCanonicalizesAppIDsAcrossCatalogs(t *testing.T) {
	dir := t.TempDir()
	for id, raw := range map[string]string{
		"primary": `{"apps":[
			{"id":"uptime-kuma","name":"Uptime Kuma","category":"Monitoring"},
			{"id":"calibre-web","name":"Calibre-Web","category":"Media Servers"},
			{"id":"foo-bar","name":"Foo Bar","category":"Utilities"},
			{"id":"foobar","name":"Foobar Distinct","category":"Utilities"}
		]}`,
		"secondary": `{"apps":[
			{"id":"uptime_kuma","name":"Uptime Kuma","category":"Monitoring"},
			{"id":"calibreweb","name":"Calibre-Web","category":"Media & Photos"}
		]}`,
	} {
		srcDir := filepath.Join(dir, id)
		if err := os.MkdirAll(srcDir, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(srcDir, "catalog.json"), []byte(raw), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	c := New(dir, []Source{
		{ID: "primary", Name: "Primary", URL: "https://example.invalid/1"},
		{ID: "secondary", Name: "Secondary", URL: "https://example.invalid/2"},
	})
	merged, err := c.Merged()
	if err != nil {
		t.Fatalf("Merged: %v", err)
	}
	var doc struct {
		Apps []struct {
			ID      string `json:"id"`
			Sources []struct {
				Catalog string `json:"catalog"`
				AppID   string `json:"app_id"`
			} `json:"sources"`
		} `json:"apps"`
	}
	if err := json.Unmarshal(merged, &doc); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	// 4 entries total: uptime-kuma (2 sources), calibre-web (2 sources), foo-bar (1), foobar (1).
	if len(doc.Apps) != 4 {
		t.Fatalf("got %d merged apps, want 4: %+v", len(doc.Apps), doc.Apps)
	}
	byID := map[string][]struct {
		Catalog string `json:"catalog"`
		AppID   string `json:"app_id"`
	}{}
	for _, a := range doc.Apps {
		byID[a.ID] = a.Sources
	}
	if len(byID["uptime-kuma"]) != 2 || byID["uptime-kuma"][1].AppID != "uptime_kuma" {
		t.Fatalf("uptime-kuma sources = %+v", byID["uptime-kuma"])
	}
	if len(byID["calibre-web"]) != 2 || byID["calibre-web"][1].AppID != "calibreweb" {
		t.Fatalf("calibre-web sources = %+v", byID["calibre-web"])
	}
	if len(byID["foo-bar"]) != 1 || len(byID["foobar"]) != 1 {
		t.Fatalf("same-catalog distinct ids should not collapse: foo-bar=%+v foobar=%+v", byID["foo-bar"], byID["foobar"])
	}
}
