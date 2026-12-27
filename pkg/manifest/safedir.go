package manifest

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"syscall"
)

// MkdirOwned creates path as root would for an app, owned by uid:gid --
// only the levels it makes; an existing folder is left as it is. created
// says whether path itself was made.
//
// It follows no symlink an unprivileged user could have planted: a link in
// a folder not owned by root, or one anyone can write to. A container runs
// as uid 1000 and owns its data folder; a link it leaves there pointing at
// /etc made fjord create and chown a folder there as root (review 1.3). A
// system link (FreeBSD's /home -> /usr/home, in /) is followed. A path with
// ".." in it is refused: a prefix check upstream passed it lexically.
func MkdirOwned(path string, mode os.FileMode, uid, gid int) (created bool, err error) {
	if !filepath.IsAbs(path) {
		return false, fmt.Errorf("%s is not an absolute path", path)
	}
	for _, part := range strings.Split(path, "/") {
		if part == ".." {
			return false, fmt.Errorf("%s climbs out with ..", path)
		}
	}
	path = filepath.Clean(path)
	// Walk down from / through os.Root handles, checking each existing level.
	// Follow symlinks one hop at a time and only inside root-owned directories
	// so a trusted link pointing into an untrusted directory cannot chain
	// through an untrusted symlink, and create missing levels inside the open
	// os.Root so no symlink planted after the walk can be traversed.
	dir, err := os.OpenRoot("/")
	if err != nil {
		return false, fmt.Errorf("open root /: %w", err)
	}
	defer func() {
		if dir != nil {
			dir.Close()
		}
	}()

	var missing []string
	cur := "/"
	parts := splitAbsParts(path)
	const maxSymlinkHops = 40
	hops := 0
	// Components before mustExist came from an expanded symlink target and must
	// already exist so a dangling symlink is never materialized through.
	mustExist := 0
	for i := 0; i < len(parts); i++ {
		part := parts[i]
		if part == "" || part == "." {
			continue
		}
		if part == ".." || strings.Contains(part, "/") {
			return false, fmt.Errorf("%s climbs out with ..", path)
		}
		next := filepath.Join(cur, part)
		if len(missing) > 0 {
			missing = append(missing, part)
			continue
		}
		fi, err := dir.Lstat(part)
		if os.IsNotExist(err) {
			if i < mustExist {
				return false, fmt.Errorf("%s goes through a dangling symlink", path)
			}
			missing = append(missing, part)
			continue
		}
		if err != nil {
			return false, err
		}
		if fi.Mode()&os.ModeSymlink != 0 {
			curInfo, statErr := dir.Stat(".")
			if statErr != nil || !trustedDirInfo(curInfo) {
				return false, fmt.Errorf("%s goes through the symlink %s, in a folder that is not root's: create it by hand", path, next)
			}
			hops++
			if hops > maxSymlinkHops {
				return false, fmt.Errorf("%s has too many symlinks", path)
			}
			linkTarget, err := dir.Readlink(part)
			if err != nil {
				return false, fmt.Errorf("%s goes through unreadable symlink %s: %w", path, next, err)
			}
			var resolved string
			if filepath.IsAbs(linkTarget) {
				resolved = filepath.Clean(linkTarget)
			} else {
				resolved = filepath.Clean(filepath.Join(cur, linkTarget))
			}
			targetParts := splitAbsParts(resolved)
			rest := parts[i+1:]
			remMust := 0
			if mustExist > i+1 {
				remMust = mustExist - (i + 1)
			}
			parts = append(targetParts, rest...)
			mustExist = len(targetParts) + remMust
			top, err := os.OpenRoot("/")
			if err != nil {
				return false, fmt.Errorf("open root /: %w", err)
			}
			dir.Close()
			dir = top
			cur = "/"
			i = -1
			continue
		} else if !fi.IsDir() {
			return false, fmt.Errorf("%s is not a folder", next)
		}
		nextDir, err := dir.OpenRoot(part)
		if err != nil {
			return false, err
		}
		dir.Close()
		dir = nextDir
		cur = next
	}
	if len(missing) == 0 {
		return false, nil
	}
	rel := ""
	real := cur
	for _, part := range missing {
		if rel == "" {
			rel = part
		} else {
			rel = filepath.Join(rel, part)
		}
		real = filepath.Join(real, part)
		if err := dir.Mkdir(rel, mode); err != nil {
			return false, fmt.Errorf("mkdir %s: %w", real, err)
		}
		if err := dir.Lchown(rel, uid, gid); err != nil {
			return true, fmt.Errorf("chown %s: %w", real, err)
		}
	}
	return true, nil
}

func splitAbsParts(p string) []string {
	trimmed := strings.TrimPrefix(filepath.Clean(p), "/")
	if trimmed == "" {
		return nil
	}
	return strings.Split(trimmed, "/")
}

// trustedDirInfo: owned by root and writable by no one else, so a symlink in
// it was put there by root.
func trustedDirInfo(fi os.FileInfo) bool {
	if fi == nil {
		return false
	}
	st, ok := fi.Sys().(*syscall.Stat_t)
	if !ok {
		return false
	}
	return st.Uid == 0 && fi.Mode().Perm()&0o022 == 0
}
