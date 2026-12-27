package main

import (
	"encoding/json"
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"strings"

	"github.com/daemonless/fjord/pkg/doctor"
	"github.com/daemonless/fjord/pkg/manifest"
)

// browseEntry is one item in a directory listing.
type browseEntry struct {
	Name  string `json:"name"`
	IsDir bool   `json:"isDir"`
}

// blockedBrowseRoots are OS system trees where the directory picker never
// creates new folders unless the operator explicitly placed an App data
// location or folder set inside one (e.g. s.fjordRoot under /var/db/fjord).
// User and mount trees (/mnt, /media, /srv, /opt, /home) and new top-level
// storage folders (/containers, /data, /tank, etc.) are allowed so first-run
// Setup and Settings -> Storage can create new App data and media folders.
var blockedBrowseRoots = []string{
	"/bin", "/boot", "/compat", "/dev", "/etc", "/lib", "/lib32", "/lib64", "/libexec",
	"/proc", "/rescue", "/root", "/run", "/sbin", "/sys", "/tmp", "/usr", "/var", "/zroot",
}

func blockedBrowseSystemRoot(p string) string {
	clean := filepath.Clean(p)
	if clean == "/usr/home" || strings.HasPrefix(clean, "/usr/home/") {
		return ""
	}
	for _, sys := range blockedBrowseRoots {
		if clean == sys || strings.HasPrefix(clean, sys+"/") {
			return sys
		}
	}
	return ""
}

// handleBrowse serves a host-filesystem directory picker for path variables:
//
//	GET  /api/browse?path=/containers   -> list directories under path
//	POST /api/browse  {"path","name"}   -> mkdir path/name
//
// Host mode only: a containerized fjordd only sees inside its own container, so
// browsing the host is meaningless there -- it returns 409 and the UI falls
// back to a plain text field. fjordd runs as root on the host, so this exposes
// the whole filesystem; that's intended for a single-admin homelab tool.
func (s *server) handleBrowse(w http.ResponseWriter, r *http.Request) {
	if doctor.Mode() != "host" {
		http.Error(w, "file browsing is only available when fjordd runs on the host", http.StatusConflict)
		return
	}
	switch r.Method {
	case http.MethodGet:
		s.browseList(w, r)
	case http.MethodPost:
		s.browseMkdir(w, r)
	default:
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
	}
}

// browseList returns the sub-directories of a path (files omitted -- path vars
// are always directories). Defaults to the fjord root's parent so the picker
// opens somewhere sensible. Only directories are listed; symlinks are followed
// via os.Stat so mounted trees resolve.
func hasPathControlChars(s string) bool {
	for i := 0; i < len(s); i++ {
		if s[i] < 0x20 || s[i] == 0x7f {
			return true
		}
	}
	return false
}

func (s *server) browseList(w http.ResponseWriter, r *http.Request) {
	path := r.URL.Query().Get("path")
	if path == "" {
		path = "/"
	}
	if hasPathControlChars(path) {
		http.Error(w, "invalid path", http.StatusBadRequest)
		return
	}
	path = filepath.Clean(path)
	if !filepath.IsAbs(path) {
		http.Error(w, "path must be absolute", http.StatusBadRequest)
		return
	}
	// Climb to the nearest existing directory so a not-yet-created suggestion
	// (e.g. /containers/sonarr/tv) still opens something browsable instead of a
	// dead end. The UI offers to create the missing tail.
	requested := path
	for {
		if fi, err := os.Stat(path); err == nil && fi.IsDir() {
			break
		}
		parent := filepath.Dir(path)
		if parent == path {
			break // reached "/"
		}
		path = parent
	}
	items, err := os.ReadDir(path)
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	entries := []browseEntry{}
	for _, it := range items {
		isDir := it.IsDir()
		if !isDir { // resolve symlinks to dirs
			if fi, err := os.Stat(filepath.Join(path, it.Name())); err == nil {
				isDir = fi.IsDir()
			}
		}
		if isDir {
			entries = append(entries, browseEntry{Name: it.Name(), IsDir: true})
		}
	}
	sort.Slice(entries, func(i, j int) bool { return entries[i].Name < entries[j].Name })

	parent := filepath.Dir(path)
	if parent == path {
		parent = "" // at "/" -- no parent
	}
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(map[string]any{
		"path":      path, // nearest existing dir being listed
		"parent":    parent,
		"entries":   entries,
		"requested": requested, // original path asked for (differs when climbed)
	})
}

// browseMkdir creates a directory under path and returns the new full path.
// Folders inside an existing App data location or folder set are chowned to the
// default service uid/gid (1000:1000); new storage/media roots picked during
// Setup or Settings -> Storage keep root ownership (0755) and remain eligible
// as ZFS dataset mountpoints. OS system trees (/etc, /usr, /var, /bin, ...)
// are blocked unless under managed storage.
func (s *server) browseMkdir(w http.ResponseWriter, r *http.Request) {
	var req struct{ Path, Name string }
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		http.Error(w, "invalid JSON payload", http.StatusBadRequest)
		return
	}
	if hasPathControlChars(req.Path) {
		http.Error(w, "invalid path", http.StatusBadRequest)
		return
	}
	if hasPathControlChars(req.Name) {
		http.Error(w, "invalid directory name", http.StatusBadRequest)
		return
	}
	base := filepath.Clean(req.Path)
	if !filepath.IsAbs(base) {
		http.Error(w, "path must be absolute", http.StatusBadRequest)
		return
	}
	// A relative tail under base -- may be several levels ("sonarr/tv"), but must
	// not escape it (no leading "/" or ".." after cleaning).
	for _, seg := range strings.Split(req.Name, "/") {
		if seg == ".." {
			http.Error(w, "invalid directory name", http.StatusBadRequest)
			return
		}
	}
	name := filepath.Clean(req.Name)
	if name == "" || name == "." || filepath.IsAbs(name) || name == ".." || strings.HasPrefix(name, "../") {
		http.Error(w, "invalid directory name", http.StatusBadRequest)
		return
	}
	full := filepath.Join(base, name)
	managed := s.underManagedStorage(full)
	if !managed {
		if sys := blockedBrowseSystemRoot(full); sys != "" {
			http.Error(w, "cannot create folders inside system directory "+sys+"; pick a storage path like /containers, /mnt, or /media", http.StatusForbidden)
			return
		}
		if realFull, ok := evalNearestSymlinks(full); ok {
			if sys := blockedBrowseSystemRoot(realFull); sys != "" {
				http.Error(w, "cannot create folders inside system directory "+sys+"; pick a storage path like /containers, /mnt, or /media", http.StatusForbidden)
				return
			}
		}
		if !s.requireStepUp(w, r) {
			return
		}
	}
	uid, gid := -1, -1
	if managed {
		uid, gid = 1000, 1000
	}
	// Never traverse untrusted symlinks (review 1.3).
	if _, err := manifest.MkdirOwned(full, 0o755, uid, gid); err != nil {
		http.Error(w, err.Error(), http.StatusForbidden)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(map[string]string{"path": full})
}

// underManagedStorage reports whether p lies inside an App data location, a
// folder-set folder, or the fjord root.
func (s *server) underManagedStorage(p string) bool {
	roots := append([]string{s.fjordRoot}, s.appDataLocations()...)
	for _, fs := range loadSettings(s.fjordRoot).FolderSets {
		for _, f := range fs.Folders {
			if strings.HasPrefix(f, "/") && !strings.Contains(f, "{{") {
				roots = append(roots, f)
			}
		}
	}
	p = filepath.Clean(p)
	realP, hasRealP := evalNearestSymlinks(p)
	for _, root := range roots {
		root = filepath.Clean(root)
		if root == "/" || root == "." {
			continue
		}
		if p == root || strings.HasPrefix(p, root+"/") {
			if !hasRealP {
				return true
			}
			realRoot, hasRealRoot := evalNearestSymlinks(root)
			if !hasRealRoot {
				realRoot = root
			}
			if realP == realRoot || strings.HasPrefix(realP, realRoot+"/") {
				return true
			}
		}
	}
	return false
}
