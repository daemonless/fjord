package main

import (
	"path/filepath"
	"slices"
	"strings"
)

// systemDirs are never an App data location: everything inside one that no
// stack uses is listed as left-over app data, whose Delete removes as root
// (review 1.2: /var listed /var/db and /var/log).
var systemDirs = []string{
	"/", "/bin", "/boot", "/compat", "/dev", "/etc", "/home", "/lib", "/lib32", "/lib64", "/libexec",
	"/media", "/mnt", "/opt", "/proc", "/rescue", "/root", "/run", "/sbin", "/srv", "/sys", "/tmp",
	"/usr", "/usr/home", "/usr/local", "/var", "/var/cache", "/var/db", "/var/lib", "/var/log", "/var/run", "/var/tmp", "/zroot",
}

// blockedSystemRoots are OS system trees that are never valid storage roots
// or folder-set targets (except /usr/home/... on FreeBSD and explicit app data
// subdirectories under fjordRoot such as /var/db/fjord/containers).
var blockedSystemRoots = []string{
	"/bin", "/boot", "/compat", "/dev", "/etc", "/lib", "/lib32", "/lib64", "/libexec",
	"/proc", "/rescue", "/root", "/run", "/sbin", "/sys", "/tmp", "/usr", "/var",
}

// blockedSystemTree returns the OS system root prefix containing p, or "".
func blockedSystemTree(p string) string {
	clean := filepath.Clean(p)
	if clean == "/usr/home" || strings.HasPrefix(clean, "/usr/home/") {
		return ""
	}
	for _, sys := range blockedSystemRoots {
		if clean == sys || strings.HasPrefix(clean, sys+"/") {
			return sys
		}
	}
	return ""
}

var fjordInternalSubdirs = []string{
	"audit", "backups", "cache", "catalogs", "history", "icons", "keys", "stacks", "tls",
}

// fjordRootRelation checks how cand relates to s.fjordRoot (both lexical and
// symlink-resolved). Returns ("", true) if cand is an allowed non-internal
// subdirectory of fjordRoot, (reason, false) if cand overlaps fjordRoot
// unsafely, or ("", false) if unrelated.
func (s *server) fjordRootRelation(p, cand string) (reason string, allowedUnderRoot bool) {
	if s == nil || strings.TrimSpace(s.fjordRoot) == "" {
		return "", false
	}
	roots := []string{filepath.Clean(s.fjordRoot)}
	if realRoot, ok := evalNearestSymlinks(roots[0]); ok && realRoot != roots[0] {
		roots = append(roots, realRoot)
	}
	for _, root := range roots {
		if root == "/" || root == "." {
			continue
		}
		if cand == root || strings.HasPrefix(root, cand+"/") {
			return p + " holds fjord's own folder (" + roots[0] + ")", false
		}
		if strings.HasPrefix(cand, root+"/") {
			rel := strings.TrimPrefix(cand, root+"/")
			seg, _, _ := strings.Cut(rel, "/")
			if slices.Contains(fjordInternalSubdirs, seg) {
				return p + " uses fjord's internal folder (" + filepath.Join(roots[0], seg) + ")", false
			}
			return "", true
		}
	}
	return "", false
}

func (s *server) checkHostStoragePath(p string, rejectExactSystemDirs bool) string {
	clean := filepath.Clean(p)
	cands := []string{clean}
	if realP, ok := evalNearestSymlinks(clean); ok && realP != clean {
		cands = append(cands, realP)
	}
	for _, cand := range cands {
		if why, underRoot := s.fjordRootRelation(p, cand); why != "" {
			return why
		} else if underRoot {
			continue
		}
		if cand == "/" {
			return p + " is a system folder"
		}
		if rejectExactSystemDirs && slices.Contains(systemDirs, cand) {
			return p + " is a system folder"
		}
		if sys := blockedSystemTree(cand); sys != "" {
			return p + " is inside system folder " + sys
		}
	}
	return ""
}

// unsafeDataLocation says why p cannot be an App data location, or "".
func (s *server) unsafeDataLocation(p string) string {
	return s.checkHostStoragePath(p, true)
}

// unsafeFolderSetPath says why p cannot be a host folder in a folder set, or "".
func (s *server) unsafeFolderSetPath(p string) string {
	return s.checkHostStoragePath(p, false)
}

// resolved is p with its symlinks followed, as far as they exist: a mount
// named through a link is the folder it points at.
func resolved(p string) string {
	if r, err := filepath.EvalSymlinks(p); err == nil {
		return r
	}
	return filepath.Clean(p)
}
