package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"encoding/pem"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/daemonless/fjord/pkg/catalog"
	"github.com/daemonless/fjord/pkg/engine"
	"github.com/daemonless/fjord/pkg/stack"
)

func newIconTestServer(t *testing.T) (*server, *stack.Manager, *catalog.Cache) {
	t.Helper()
	root := t.TempDir()
	stacksDir := filepath.Join(root, "stacks")
	catDir := filepath.Join(root, "catalog")
	mgr := stack.NewManager(stacksDir)
	cat := catalog.New(catDir, nil)
	s := &server{
		fjordRoot: root,
		stacksDir: stacksDir,
		manager:   mgr,
		cat:       cat,
		live:      newLiveStatus(),
	}
	return s, mgr, cat
}

func saveTestStack(t *testing.T, mgr *stack.Manager, name, appID, catID string) *stack.Stack {
	t.Helper()
	st := &stack.Stack{
		Name:    name,
		Compose: "services:\n  app:\n    image: example/app:latest\n    ports:\n      - \"8080:8080\"\n",
	}
	if err := mgr.Save(st); err != nil {
		t.Fatal(err)
	}
	if appID != "" {
		err := mgr.UpdateState(name, func(cur *stack.State) *stack.State {
			if cur == nil {
				cur = &stack.State{SchemaVersion: 1}
			}
			cur.Origin = stack.OriginInfo{Type: "catalog", AppID: appID, Catalog: catID}
			return cur
		})
		if err != nil {
			t.Fatal(err)
		}
	}
	got, err := mgr.Get(name)
	if err != nil {
		t.Fatal(err)
	}
	return got
}

func TestHandleDashboardIcons(t *testing.T) {
	s, _, _ := newIconTestServer(t)
	mux := http.NewServeMux()
	s.routes(mux)

	req := httptest.NewRequest(http.MethodGet, "/api/dashboard-icons", nil)
	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("GET /api/dashboard-icons status = %d, want 200", rec.Code)
	}
	if cc := rec.Header().Get("Cache-Control"); cc != "public, max-age=3600" {
		t.Errorf("Cache-Control = %q, want public, max-age=3600", cc)
	}
	var entries []dashboardIconEntry
	if err := json.Unmarshal(rec.Body.Bytes(), &entries); err != nil {
		t.Fatalf("unmarshal /api/dashboard-icons: %v", err)
	}
	if len(entries) < 4000 {
		t.Fatalf("expected >4000 embedded dashboard icons, got %d", len(entries))
	}
	if dashboardIconAllowlist["radarr"] != "svg" {
		t.Errorf("radarr allowlist ext = %q, want svg", dashboardIconAllowlist["radarr"])
	}

	postReq := httptest.NewRequest(http.MethodPost, "/api/dashboard-icons", nil)
	postRec := httptest.NewRecorder()
	mux.ServeHTTP(postRec, postReq)
	if postRec.Code != http.StatusMethodNotAllowed {
		t.Errorf("POST /api/dashboard-icons = %d, want 405", postRec.Code)
	}
}

func TestStackIconCatalogAndTraversal(t *testing.T) {
	s, mgr, cat := newIconTestServer(t)
	mux := http.NewServeMux()
	s.routes(mux)

	catIconDir := filepath.Join(s.fjordRoot, "catalog", "daemonless", "icons")
	if err := os.MkdirAll(catIconDir, 0o755); err != nil {
		t.Fatal(err)
	}
	svgA := `<svg xmlns="http://www.w3.org/2000/svg"><circle cx="5" cy="5" r="4"/></svg>`
	if err := os.WriteFile(filepath.Join(catIconDir, "radarr.svg"), []byte(svgA), 0o644); err != nil {
		t.Fatal(err)
	}
	cat.SetSources([]catalog.Source{{ID: "daemonless", Name: "Daemonless", URL: "https://example.test/cat"}})

	st := saveTestStack(t, mgr, "mystack", "", "")

	// Path traversal via icon URL must fail.
	secretFile := filepath.Join(s.fjordRoot, "secret.svg")
	_ = os.WriteFile(secretFile, []byte(svgA), 0o644)
	travBody := `{"source":"catalog","icon":"/catalog/../secret.svg"}`
	travRec := httptest.NewRecorder()
	mux.ServeHTTP(travRec, httptest.NewRequest(http.MethodPut, "/api/stacks/mystack/icon", strings.NewReader(travBody)))
	if travRec.Code != http.StatusNotFound {
		t.Fatalf("traversal PUT status = %d, want 404", travRec.Code)
	}

	// Valid catalog copy via appId + catalog.
	putBody := `{"source":"catalog","appId":"radarr","catalog":"daemonless"}`
	putRec := httptest.NewRecorder()
	mux.ServeHTTP(putRec, httptest.NewRequest(http.MethodPut, "/api/stacks/mystack/icon", strings.NewReader(putBody)))
	if putRec.Code != http.StatusOK {
		t.Fatalf("catalog PUT status = %d (%s), want 200", putRec.Code, putRec.Body.String())
	}
	var resp map[string]string
	if err := json.Unmarshal(putRec.Body.Bytes(), &resp); err != nil {
		t.Fatal(err)
	}
	if resp["icon"] != "icon.svg" || resp["iconRev"] == "" {
		t.Fatalf("unexpected PUT response: %+v", resp)
	}

	gotBytes, err := os.ReadFile(filepath.Join(st.Dir, "icon.svg"))
	if err != nil || string(gotBytes) != svgA {
		t.Fatalf("copied icon = %q (%v), want %q", string(gotBytes), err, svgA)
	}

	// Verify GET headers and body.
	getRec := httptest.NewRecorder()
	mux.ServeHTTP(getRec, httptest.NewRequest(http.MethodGet, "/api/stacks/mystack/icon", nil))
	if getRec.Code != http.StatusOK {
		t.Fatalf("GET icon status = %d", getRec.Code)
	}
	if getRec.Header().Get("Content-Type") != "image/svg+xml" {
		t.Errorf("Content-Type = %q, want image/svg+xml", getRec.Header().Get("Content-Type"))
	}
	if getRec.Header().Get("Content-Security-Policy") != "sandbox" {
		t.Errorf("CSP = %q, want sandbox", getRec.Header().Get("Content-Security-Policy"))
	}
	if getRec.Header().Get("X-Content-Type-Options") != "nosniff" {
		t.Errorf("X-Content-Type-Options = %q, want nosniff", getRec.Header().Get("X-Content-Type-Options"))
	}
	if getRec.Header().Get("Cache-Control") != "no-cache" {
		t.Errorf("Cache-Control = %q, want no-cache", getRec.Header().Get("Cache-Control"))
	}
}

func TestStackIconDashboardIconsFetchAndValidation(t *testing.T) {
	s, mgr, _ := newIconTestServer(t)
	mux := http.NewServeMux()
	s.routes(mux)
	saveTestStack(t, mgr, "radarr", "", "")

	validSVG := `<svg xmlns="http://www.w3.org/2000/svg"><rect width="10" height="10"/></svg>`
	var mode string
	fakeCDN := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch mode {
		case "oversize":
			w.Write(bytes.Repeat([]byte("a"), maxStackIconBytes+64))
		case "xxe":
			w.Write([]byte(`<!DOCTYPE svg [<!ENTITY xxe SYSTEM "file:///etc/passwd">]><svg>&xxe;</svg>`))
		case "badmagic":
			w.Write([]byte("not-an-svg"))
		case "valid-svg":
			if r.URL.Path != "/svg/radarr.svg" {
				http.NotFound(w, r)
				return
			}
			w.Write([]byte(validSVG))
		default:
			http.NotFound(w, r)
		}
	}))
	defer fakeCDN.Close()

	origBase := dashboardIconsBaseURL
	dashboardIconsBaseURL = fakeCDN.URL
	defer func() { dashboardIconsBaseURL = origBase }()

	putDashboard := func(slug string) *httptest.ResponseRecorder {
		body, _ := json.Marshal(map[string]string{"source": "dashboard-icons", "slug": slug})
		rec := httptest.NewRecorder()
		mux.ServeHTTP(rec, httptest.NewRequest(http.MethodPut, "/api/stacks/radarr/icon", bytes.NewReader(body)))
		return rec
	}

	// Unknown slug rejected by allowlist without hitting CDN.
	if rec := putDashboard("../etc/passwd"); rec.Code != http.StatusBadRequest {
		t.Errorf("unknown slug status = %d, want 400", rec.Code)
	}

	mode = "oversize"
	if rec := putDashboard("radarr"); rec.Code != http.StatusRequestEntityTooLarge {
		t.Errorf("oversize status = %d, want 413", rec.Code)
	}

	mode = "xxe"
	if rec := putDashboard("radarr"); rec.Code != http.StatusBadRequest {
		t.Errorf("xxe status = %d, want 400", rec.Code)
	}

	mode = "badmagic"
	if rec := putDashboard("radarr"); rec.Code != http.StatusBadRequest {
		t.Errorf("badmagic status = %d, want 400", rec.Code)
	}

	mode = "valid-svg"
	rec := putDashboard("radarr")
	if rec.Code != http.StatusOK {
		t.Fatalf("valid dashboard icon status = %d (%s), want 200", rec.Code, rec.Body.String())
	}
}

func TestStackIconUploadValidationExtensionSwitchAndReset(t *testing.T) {
	s, mgr, cat := newIconTestServer(t)
	mux := http.NewServeMux()
	s.routes(mux)

	catIconDir := filepath.Join(s.fjordRoot, "catalog", "daemonless", "icons")
	_ = os.MkdirAll(catIconDir, 0o755)
	catalogSVG := `<svg xmlns="http://www.w3.org/2000/svg"><path d="M0 0h10v10z"/></svg>`
	_ = os.WriteFile(filepath.Join(catIconDir, "sonarr.svg"), []byte(catalogSVG), 0o644)
	cat.SetSources([]catalog.Source{{ID: "daemonless", Name: "Daemonless", URL: "https://example.test/cat"}})

	catStack := saveTestStack(t, mgr, "sonarr", "sonarr", "daemonless")
	byoStack := saveTestStack(t, mgr, "custom", "", "")

	putUpload := func(name, ext string, raw []byte) *httptest.ResponseRecorder {
		body, _ := json.Marshal(map[string]string{
			"source": "upload",
			"ext":    ext,
			"data":   base64.StdEncoding.EncodeToString(raw),
		})
		rec := httptest.NewRecorder()
		mux.ServeHTTP(rec, httptest.NewRequest(http.MethodPut, "/api/stacks/"+name+"/icon", bytes.NewReader(body)))
		return rec
	}

	// Reject bad PNG magic bytes.
	if rec := putUpload("sonarr", "png", []byte("GIF89a...")); rec.Code != http.StatusBadRequest {
		t.Errorf("bad PNG magic status = %d, want 400", rec.Code)
	}
	// Reject SVG XXE.
	if rec := putUpload("sonarr", "svg", []byte(`<!ENTITY foo "bar"><svg></svg>`)); rec.Code != http.StatusBadRequest {
		t.Errorf("SVG XXE status = %d, want 400", rec.Code)
	}
	// Reject >512 KB upload.
	if rec := putUpload("sonarr", "png", append(append([]byte{}, pngMagicBytes...), bytes.Repeat([]byte{0}, maxStackIconBytes)...)); rec.Code != http.StatusRequestEntityTooLarge {
		t.Errorf(">512KB upload status = %d, want 413", rec.Code)
	}

	// Valid SVG upload, then switch to PNG upload and ensure icon.svg is cleaned up.
	svgCustom := []byte(`<svg xmlns="http://www.w3.org/2000/svg"><circle cx="8" cy="8" r="6"/></svg>`)
	if rec := putUpload("sonarr", "svg", svgCustom); rec.Code != http.StatusOK {
		t.Fatalf("SVG upload status = %d (%s)", rec.Code, rec.Body.String())
	}
	var res1 map[string]string
	_ = json.Unmarshal(putUpload("sonarr", "svg", append(svgCustom, '\n')).Body.Bytes(), &res1)

	validPNG := append(append([]byte{}, pngMagicBytes...), []byte("IHDR-fake-payload")...)
	if rec := putUpload("sonarr", "png", validPNG); rec.Code != http.StatusOK {
		t.Fatalf("PNG upload status = %d (%s)", rec.Code, rec.Body.String())
	}
	getPNG := httptest.NewRecorder()
	mux.ServeHTTP(getPNG, httptest.NewRequest(http.MethodGet, "/api/stacks/sonarr/icon", nil))
	if getPNG.Header().Get("Content-Type") != "image/png" {
		t.Errorf("PNG Content-Type = %q, want image/png", getPNG.Header().Get("Content-Type"))
	}
	var res2 map[string]string
	_ = json.Unmarshal(putUpload("sonarr", "png", append(validPNG, 0)).Body.Bytes(), &res2)
	if res2["icon"] != "icon.png" || res2["iconRev"] == "" || res2["iconRev"] == res1["iconRev"] {
		t.Errorf("expected icon.png with new rev, got %+v (prev %+v)", res2, res1)
	}
	if _, err := os.Stat(filepath.Join(catStack.Dir, "icon.svg")); !os.IsNotExist(err) {
		t.Errorf("stale icon.svg remained after switching to icon.png")
	}

	// DELETE on catalog stack restores catalog icon.svg and cleans up icon.png.
	delCat := httptest.NewRecorder()
	mux.ServeHTTP(delCat, httptest.NewRequest(http.MethodDelete, "/api/stacks/sonarr/icon", nil))
	if delCat.Code != http.StatusOK {
		t.Fatalf("DELETE catalog stack icon = %d (%s)", delCat.Code, delCat.Body.String())
	}
	var resetResp map[string]string
	_ = json.Unmarshal(delCat.Body.Bytes(), &resetResp)
	if resetResp["icon"] != "icon.svg" {
		t.Errorf("catalog reset icon = %q, want icon.svg", resetResp["icon"])
	}
	if _, err := os.Stat(filepath.Join(catStack.Dir, "icon.png")); !os.IsNotExist(err) {
		t.Errorf("icon.png remained after catalog reset")
	}
	restored, _ := os.ReadFile(filepath.Join(catStack.Dir, "icon.svg"))
	if string(restored) != catalogSVG {
		t.Errorf("restored catalog icon = %q, want %q", string(restored), catalogSVG)
	}

	// Upload then DELETE on BYO stack removes icon completely.
	if rec := putUpload("custom", "png", validPNG); rec.Code != http.StatusOK {
		t.Fatalf("BYO upload status = %d", rec.Code)
	}
	delBYO := httptest.NewRecorder()
	mux.ServeHTTP(delBYO, httptest.NewRequest(http.MethodDelete, "/api/stacks/custom/icon", nil))
	if delBYO.Code != http.StatusOK {
		t.Fatalf("DELETE BYO icon = %d", delBYO.Code)
	}
	var byoReset map[string]string
	_ = json.Unmarshal(delBYO.Body.Bytes(), &byoReset)
	if byoReset["icon"] != "" || byoReset["iconRev"] != "" {
		t.Errorf("BYO reset = %+v, want empty icon & iconRev", byoReset)
	}
	if matches, _ := filepath.Glob(filepath.Join(byoStack.Dir, "icon.*")); len(matches) != 0 {
		t.Errorf("expected no icon.* after BYO reset, got %v", matches)
	}
}

func TestStackIconChangeUpdatesProxyIcon(t *testing.T) {
	f := newFakeProxy(t, "k")
	f.complete = true
	oldIcon := []byte(`<svg xmlns="http://www.w3.org/2000/svg"><circle cx="1" cy="1" r="1"/></svg>`)
	oldSum := sha256.Sum256(oldIcon)
	var h providerHost
	h.ID, h.Name, h.Ref = "h1", "radarr", nameRef("radarr")
	h.Target.Address, h.Target.Port = "192.0.2.10", 7878
	h.Icon = hex.EncodeToString(oldSum[:8]) + ".svg"
	f.list = []providerHost{h}

	p := &provider{
		Stack:   "proxy",
		base:    f.srv.URL,
		key:     "k",
		pinPath: filepath.Join(t.TempDir(), "pin.json"),
	}
	dir := t.TempDir()
	newIcon := []byte(`<svg xmlns="http://www.w3.org/2000/svg"><rect width="8" height="8"/></svg>`)
	if _, err := writeStackIcon(dir, "svg", newIcon); err != nil {
		t.Fatal(err)
	}
	st := &stack.Stack{
		Name:    "radarr",
		Dir:     dir,
		Icon:    "icon.svg",
		Compose: "services:\n  radarr:\n    ports:\n      - \"7878:7878\"\n",
	}

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := p.syncStack(ctx, st, engine.StackStatus{}); err != nil {
		t.Fatalf("syncStack: %v", err)
	}
	if string(f.icons["h1"]) != string(newIcon) {
		t.Fatalf("proxy received %q, want %q", string(f.icons["h1"]), string(newIcon))
	}
}

func TestStackIconDeleteClearsProxyIcon(t *testing.T) {
	var deletedPath string
	var gotContentType string
	mux := http.NewServeMux()
	mux.HandleFunc("/api/v1/hosts", func(w http.ResponseWriter, r *http.Request) {
		json.NewEncoder(w).Encode(map[string]any{
			"hosts": []map[string]any{{
				"id":     "h1",
				"name":   "custom",
				"ref":    nameRef("custom"),
				"icon":   "deadbeefdeadbeef.svg",
				"target": map[string]any{"address": "192.0.2.10", "port": 8080},
			}},
		})
	})
	mux.HandleFunc("/api/v1/hosts/", func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodDelete {
			deletedPath = r.URL.Path
			gotContentType = r.Header.Get("Content-Type")
			w.WriteHeader(http.StatusNoContent)
			return
		}
		w.WriteHeader(http.StatusMethodNotAllowed)
	})
	srv := httptest.NewUnstartedServer(mux)
	cert := selfSigned(t, "proxy.example.test")
	srv.TLS = &tls.Config{Certificates: []tls.Certificate{cert}}
	srv.StartTLS()
	defer srv.Close()

	leaf, err := x509.ParseCertificate(cert.Certificate[0])
	if err != nil {
		t.Fatal(err)
	}
	rootPEM := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: leaf.Raw})
	p := &provider{
		Stack:   "proxy",
		base:    srv.URL,
		key:     "k",
		pinPath: filepath.Join(t.TempDir(), "pin.json"),
		pin:     &providerPin{TrustName: "proxy.example.test", Root: string(rootPEM)},
	}

	st := &stack.Stack{
		Name:    "custom",
		Dir:     t.TempDir(),
		Compose: "services:\n  custom:\n    ports:\n      - \"8080:8080\"\n",
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := p.syncStack(ctx, st, engine.StackStatus{}); err != nil {
		t.Fatalf("syncStack clear: %v", err)
	}
	if deletedPath != "/api/v1/hosts/h1/icon" {
		t.Fatalf("DELETE path = %q, want /api/v1/hosts/h1/icon", deletedPath)
	}
	if gotContentType != "" {
		t.Fatalf("DELETE Content-Type = %q, want empty", gotContentType)
	}
}

func TestStackIconMultiCatalogOriginAndSymlink(t *testing.T) {
	s, mgr, cat := newIconTestServer(t)
	mux := http.NewServeMux()
	s.routes(mux)

	catADir := filepath.Join(s.fjordRoot, "catalog", "alpha", "icons")
	catBDir := filepath.Join(s.fjordRoot, "catalog", "beta", "icons")
	if err := os.MkdirAll(catADir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(catBDir, 0o755); err != nil {
		t.Fatal(err)
	}
	svgAlpha := `<svg xmlns="http://www.w3.org/2000/svg"><circle cx="1" cy="1" r="1"/></svg>`
	svgBeta := `<svg xmlns="http://www.w3.org/2000/svg"><rect width="2" height="2"/></svg>`
	_ = os.WriteFile(filepath.Join(catADir, "shared.svg"), []byte(svgAlpha), 0o644)
	_ = os.WriteFile(filepath.Join(catBDir, "shared.svg"), []byte(svgBeta), 0o644)
	_ = os.WriteFile(filepath.Join(catADir, "only-alpha.svg"), []byte(svgAlpha), 0o644)
	_ = os.WriteFile(filepath.Join(s.fjordRoot, "catalog", "beta", "catalog.json"), []byte(`{"apps":[]}`), 0o644)
	cat.SetSources([]catalog.Source{
		{ID: "alpha", Name: "Alpha", URL: "https://example.test/alpha"},
		{ID: "beta", Name: "Beta", URL: "https://example.test/beta"},
	})

	// Symlink inside catalog cache pointing outside must be rejected.
	outside := filepath.Join(s.fjordRoot, "outside.svg")
	_ = os.WriteFile(outside, []byte(svgAlpha), 0o644)
	_ = os.Symlink(outside, filepath.Join(catADir, "escape.svg"))
	if p := cat.ResolveLocalIconPath("/catalog/alpha/icons/escape.svg"); p != "" {
		t.Fatalf("symlink escape resolved to %q, want empty", p)
	}
	if p := cat.ResolveLocalIconPath("/catalog/alpha/icons/shared.svg?v=1"); p != "" {
		t.Fatalf("query URL resolved to %q, want empty", p)
	}

	// backfillStackIcons must respect Origin.Catalog ("beta"), not first source ("alpha").
	betaStack := saveTestStack(t, mgr, "beta-shared", "shared", "beta")
	backfillStackIcons(mgr, cat)
	gotBeta, _ := os.ReadFile(filepath.Join(betaStack.Dir, "icon.svg"))
	if string(gotBeta) != svgBeta {
		t.Fatalf("backfill picked %q, want beta icon %q", string(gotBeta), svgBeta)
	}

	// PUT with coalesced icon URL pointing to alpha must copy alpha even when catalog is beta.
	coalesced := saveTestStack(t, mgr, "coalesced", "only-alpha", "beta")
	putBody := `{"source":"catalog","appId":"only-alpha","catalog":"beta","icon":"/catalog/alpha/icons/only-alpha.svg"}`
	putRec := httptest.NewRecorder()
	mux.ServeHTTP(putRec, httptest.NewRequest(http.MethodPut, "/api/stacks/coalesced/icon", strings.NewReader(putBody)))
	if putRec.Code != http.StatusOK {
		t.Fatalf("coalesced PUT status = %d (%s)", putRec.Code, putRec.Body.String())
	}
	gotCoal, _ := os.ReadFile(filepath.Join(coalesced.Dir, "icon.svg"))
	if string(gotCoal) != svgAlpha {
		t.Fatalf("coalesced PUT copied %q, want alpha icon %q", string(gotCoal), svgAlpha)
	}

	// DELETE on stack whose origin catalog exists without an icon must NOT borrow alpha's icon.
	delRec := httptest.NewRecorder()
	mux.ServeHTTP(delRec, httptest.NewRequest(http.MethodDelete, "/api/stacks/coalesced/icon", nil))
	if delRec.Code != http.StatusOK {
		t.Fatalf("DELETE status = %d", delRec.Code)
	}
	var resetResp map[string]string
	_ = json.Unmarshal(delRec.Body.Bytes(), &resetResp)
	if resetResp["icon"] != "" {
		t.Fatalf("reset cross-contaminated from alpha: %+v", resetResp)
	}

	// When origin catalog is gone, fallback across remaining catalogs is allowed.
	goneStack := saveTestStack(t, mgr, "gone", "only-alpha", "removed")
	if _, err := writeStackIcon(goneStack.Dir, "svg", []byte(svgBeta)); err != nil {
		t.Fatal(err)
	}
	delGone := httptest.NewRecorder()
	mux.ServeHTTP(delGone, httptest.NewRequest(http.MethodDelete, "/api/stacks/gone/icon", nil))
	if delGone.Code != http.StatusOK {
		t.Fatalf("DELETE gone origin status = %d", delGone.Code)
	}
	var goneResp map[string]string
	_ = json.Unmarshal(delGone.Body.Bytes(), &goneResp)
	if goneResp["icon"] != "icon.svg" {
		t.Fatalf("expected fallback icon.svg when origin catalog is gone, got %+v", goneResp)
	}
}

func TestStackIconMaxBodyAndSVGValidation(t *testing.T) {
	s, mgr, _ := newIconTestServer(t)
	mux := http.NewServeMux()
	s.routes(mux)
	dir := saveTestStack(t, mgr, "sec", "", "").Dir

	// Body over 1 MiB returns 413, not 400.
	huge := `{"source":"upload","ext":"svg","data":"` + strings.Repeat("A", (1<<20)+16) + `"}`
	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, httptest.NewRequest(http.MethodPut, "/api/stacks/sec/icon", strings.NewReader(huge)))
	if rec.Code != http.StatusRequestEntityTooLarge {
		t.Fatalf("oversized JSON body status = %d, want 413", rec.Code)
	}

	// Stray non-image icon.* files are ignored by IconInfo.
	_ = os.WriteFile(filepath.Join(dir, "icon.bak"), []byte("not-an-icon"), 0o644)
	if f, rev := stack.IconInfo(dir); f != "" || rev != "" {
		t.Fatalf("IconInfo returned (%q, %q) for icon.bak, want empty", f, rev)
	}

	rejected := []struct {
		name string
		data []byte
	}{
		{"utf16le", []byte{0xff, 0xfe, '<', 0, 's', 0, 'v', 0, 'g', 0, '/', 0, '>', 0}},
		{"utf16be", []byte{0xfe, 0xff, 0, '<', 0, 's', 0, 'v', 0, 'g', 0, '/', 0, '>'}},
		{"encoding-utf16", []byte(`<?xml version="1.0" encoding="UTF-16"?><svg xmlns="http://www.w3.org/2000/svg"/>`)},
		{"doctype", []byte(`<!DOCTYPE svg SYSTEM "http://example.test/evil.dtd"><svg xmlns="http://www.w3.org/2000/svg"/>`)},
		{"entity", []byte(`<!ENTITY x "y"><svg xmlns="http://www.w3.org/2000/svg"/>`)},
		{"stylesheet-pi", []byte(`<?xml-stylesheet type="text/xsl" href="http://example.test/x.xsl"?><svg xmlns="http://www.w3.org/2000/svg"/>`)},
		{"script-tag", []byte(`<svg xmlns="http://www.w3.org/2000/svg"><script>alert(1)</script></svg>`)},
		{"foreignObject", []byte(`<svg xmlns="http://www.w3.org/2000/svg"><foreignObject><div/></foreignObject></svg>`)},
		{"event-handler", []byte(`<svg xmlns="http://www.w3.org/2000/svg" onload="alert(1)"/>`)},
		{"encoded-js-href", []byte(`<svg xmlns="http://www.w3.org/2000/svg"><a href="&#106;avascript:alert(1)"/></svg>`)},
		{"svg-data-href", []byte(`<svg xmlns="http://www.w3.org/2000/svg"><image href="data:image/svg+xml;base64,PHN2Zz4="/></svg>`)},
		{"style-expr", []byte(`<svg xmlns="http://www.w3.org/2000/svg"><rect style="width:expression(alert(1))"/></svg>`)},
		{"style-import", []byte(`<svg xmlns="http://www.w3.org/2000/svg"><style>@import url(http://example.test/a.css);</style></svg>`)},
		{"style-hex-escape-import", []byte(`<svg xmlns="http://www.w3.org/2000/svg"><style>@\69 mport "http://example.test/a.css";</style></svg>`)},
		{"style-external-url", []byte(`<svg xmlns="http://www.w3.org/2000/svg"><rect style="fill:url(https://evil.example/beacon)"/></svg>`)},
		{"animate-js", []byte(`<svg xmlns="http://www.w3.org/2000/svg"><animate attributeName="href" values="javascript:alert(1)"/></svg>`)},
		{"animate-semicolon-values", []byte(`<svg xmlns="http://www.w3.org/2000/svg"><animate attributeName="href" values="#ok;javascript:alert(1)" dur="1ms" fill="freeze"/></svg>`)},
		{"animate-transform", []byte(`<svg xmlns="http://www.w3.org/2000/svg"><animateTransform attributeName="transform" type="rotate" from="0" to="360"/></svg>`)},
		{"set-style", []byte(`<svg xmlns="http://www.w3.org/2000/svg"><set attributeName="style" to="background:url(https://evil.example/x)"/></svg>`)},
		{"external-image-href", []byte(`<svg xmlns="http://www.w3.org/2000/svg"><image href="https://evil.example/beacon.png"/></svg>`)},
		{"external-use-xlink", []byte(`<svg xmlns="http://www.w3.org/2000/svg" xmlns:xlink="http://www.w3.org/1999/xlink"><use xlink:href="https://evil.example/s.svg#i"/></svg>`)},
		{"anchor-tag", []byte(`<svg xmlns="http://www.w3.org/2000/svg"><a href="https://evil.example/"><rect width="10" height="10"/></a></svg>`)},
		{"html-wrapper", []byte(`<html><svg xmlns="http://www.w3.org/2000/svg"/></html>`)},
	}
	for _, tc := range rejected {
		if err := validateStackIcon("svg", tc.data); err == nil {
			t.Errorf("validateStackIcon(%s) accepted payload, want error", tc.name)
		}
	}

	accepted := []struct {
		name string
		data []byte
	}{
		{"plain", []byte(`<svg xmlns="http://www.w3.org/2000/svg"><circle cx="5" cy="5" r="4"/></svg>`)},
		{"xml-decl-and-bom", append([]byte{0xef, 0xbb, 0xbf}, []byte(`<?xml version="1.0" encoding="UTF-8"?><!-- ok --><svg xmlns="http://www.w3.org/2000/svg" xmlns:xlink="http://www.w3.org/1999/xlink"><defs><linearGradient id="g"><stop offset="0%"/></linearGradient></defs><style>.a{fill:url(#g)}</style><rect class="a" width="10" height="10"/></svg>`)...)},
	}
	for _, tc := range accepted {
		if err := validateStackIcon("svg", tc.data); err != nil {
			t.Errorf("validateStackIcon(%s) rejected valid SVG: %v", tc.name, err)
		}
	}
}

func TestDashboardIconsRefusesHTTPSDowngrade(t *testing.T) {
	err := dashboardIconsHTTPClient.CheckRedirect(
		httptest.NewRequest(http.MethodGet, "http://example.test/icon.svg", nil),
		[]*http.Request{httptest.NewRequest(http.MethodGet, "https://example.test/icon.svg", nil)},
	)
	if err == nil {
		t.Fatal("expected https->http redirect to be rejected")
	}
}

func TestSendIconBytesMatchesMaxStackIconBytes(t *testing.T) {
	f := newFakeProxy(t, "k")
	f.complete = true
	p := &provider{
		Stack:   "proxy",
		base:    f.srv.URL,
		key:     "k",
		pinPath: filepath.Join(t.TempDir(), "pin.json"),
	}
	var h providerHost
	h.ID, h.Name = "h1", "bigicon"

	ctx := context.Background()
	over := append(append([]byte{}, pngMagicBytes...), bytes.Repeat([]byte{'x'}, maxStackIconBytes)...)
	p.sendIconBytes(ctx, &h, over)
	if len(f.icons["h1"]) != 0 {
		t.Fatalf("oversized icon (%d bytes) should be skipped", len(over))
	}

	at300KB := append(append([]byte{}, pngMagicBytes...), bytes.Repeat([]byte{'y'}, 300<<10)...)
	p.sendIconBytes(ctx, &h, at300KB)
	if !bytes.Equal(f.icons["h1"], at300KB) {
		t.Fatalf("300 KB icon was not sent: got %d bytes, want %d", len(f.icons["h1"]), len(at300KB))
	}
}

func TestHandleInstallAtomicCustomIcon(t *testing.T) {
	s, mgr, cat := newIconTestServer(t)
	ensureInstance(s.fjordRoot)
	s.defEngine = "podman"
	s.backends = map[string]engine.Backend{"podman": &spyInstallBackend{Backend: engine.Unavailable("podman")}}
	s.platformsFn = builtHere

	// Place a catalog icon for "caddy" so we prove copyStackIcon does not overwrite the user's custom icon.
	catIconDir := filepath.Join(s.fjordRoot, "catalog", "daemonless", "icons")
	if err := os.MkdirAll(catIconDir, 0o755); err != nil {
		t.Fatal(err)
	}
	catalogSVG := `<svg xmlns="http://www.w3.org/2000/svg"><rect width="10" height="10"/></svg>`
	if err := os.WriteFile(filepath.Join(catIconDir, "caddy.svg"), []byte(catalogSVG), 0o644); err != nil {
		t.Fatal(err)
	}
	cat.SetSources([]catalog.Source{{ID: "daemonless", Name: "Daemonless", URL: "https://example.test/cat"}})

	manifestYAML := `services:
  caddy:
    image: ghcr.io/daemonless/caddy:latest
    ports:
      - "${WEB_PORT}:80"
x-fjord:
  web_port: "${WEB_PORT}"
  variables:
    - name: WEB_PORT
      type: port
      default: "8080"
`
	startFalse := false

	// 1. Invalid custom icon is rejected before creating the stack.
	badSVG := base64.StdEncoding.EncodeToString([]byte(`<svg xmlns="http://www.w3.org/2000/svg"><script>alert(1)</script></svg>`))
	badBody, _ := json.Marshal(installRequest{
		Name:     "caddy-bad-icon",
		AppID:    "caddy",
		Manifest: manifestYAML,
		Engine:   "podman",
		Values:   map[string]string{"WEB_PORT": "18181"},
		Start:    &startFalse,
		Icon:     &stackIconRequest{Source: "upload", Ext: "svg", Data: badSVG},
	})
	badRec := httptest.NewRecorder()
	s.handleInstall(badRec, httptest.NewRequest(http.MethodPost, "/api/apps/install", bytes.NewReader(badBody)))
	if badRec.Code != http.StatusBadRequest {
		t.Fatalf("invalid install icon status = %d, want 400 (body=%q)", badRec.Code, badRec.Body.String())
	}
	if stacks, err := mgr.List(); err != nil || len(stacks) != 0 {
		t.Fatalf("expected 0 stacks after invalid icon rejection, got %d (err=%v)", len(stacks), err)
	}

	// 2. Valid custom icon is persisted atomically and not overwritten by catalog icon.
	customSVG := `<svg xmlns="http://www.w3.org/2000/svg"><circle cx="12" cy="12" r="9"/></svg>`
	customB64 := base64.StdEncoding.EncodeToString([]byte(customSVG))
	goodBody, _ := json.Marshal(installRequest{
		Name:     "caddy-custom-icon",
		AppID:    "caddy",
		Manifest: manifestYAML,
		Engine:   "podman",
		Values:   map[string]string{"WEB_PORT": "18182"},
		Start:    &startFalse,
		Icon:     &stackIconRequest{Source: "upload", Ext: "svg", Data: customB64},
	})
	goodRec := httptest.NewRecorder()
	s.handleInstall(goodRec, httptest.NewRequest(http.MethodPost, "/api/apps/install", bytes.NewReader(goodBody)))
	if goodRec.Code != http.StatusOK {
		t.Fatalf("valid install icon status = %d: %s", goodRec.Code, goodRec.Body.String())
	}
	id := goodRec.Header().Get("X-Fjord-Stack-Id")
	if id == "" {
		t.Fatalf("missing X-Fjord-Stack-Id header")
	}
	st, err := mgr.Get(id)
	if err != nil {
		t.Fatalf("Get(%s): %v", id, err)
	}
	gotBytes, err := os.ReadFile(filepath.Join(st.Dir, "icon.svg"))
	if err != nil || string(gotBytes) != customSVG {
		t.Fatalf("saved install icon = %q (%v), want custom SVG %q", string(gotBytes), err, customSVG)
	}
}
