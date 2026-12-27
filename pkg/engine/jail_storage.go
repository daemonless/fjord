package engine

import (
	"context"
	"fmt"
	"io/fs"
	"net/netip"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"
)

// JailStorage describes the persistent writable root filesystem of a jail or
// persistent container (overlay upperdir, ZFS clone/dataset, or jail root).
type JailStorage struct {
	Driver        string `json:"driver,omitempty"`
	Path          string `json:"path,omitempty"`
	Dataset       string `json:"dataset,omitempty"`
	WritableBytes int64  `json:"writableBytes"`
	WritableMore  bool   `json:"writableMore,omitempty"`
	TotalBytes    int64  `json:"totalBytes,omitempty"`
}

// JailStorageSizeBudget bounds how long directory walks spend sizing a jail's
// writable root filesystem so status/detail polls stay responsive.
const JailStorageSizeBudget = 300 * time.Millisecond

const jailStorageCacheTTL = 5 * time.Second

type cachedJailStorage struct {
	at  time.Time
	val *JailStorage
}

var (
	jailStorageMu    sync.Mutex
	jailStorageCache = map[string]cachedJailStorage{}
)

// CachedJailStorage memoizes JailStorage lookups briefly so frequent stack
// detail polls do not repeatedly walk overlay directories or spawn zfs list.
func CachedJailStorage(key string, compute func() (*JailStorage, error)) (*JailStorage, error) {
	now := time.Now()
	jailStorageMu.Lock()
	if hit, ok := jailStorageCache[key]; ok && now.Sub(hit.at) < jailStorageCacheTTL {
		var cp *JailStorage
		if hit.val != nil {
			v := *hit.val
			cp = &v
		}
		jailStorageMu.Unlock()
		return cp, nil
	}
	jailStorageMu.Unlock()

	val, err := compute()
	if err != nil {
		return nil, err
	}
	var store *JailStorage
	if val != nil {
		v := *val
		store = &v
	}
	jailStorageMu.Lock()
	if len(jailStorageCache) >= 256 {
		for k, v := range jailStorageCache {
			if now.Sub(v.at) >= jailStorageCacheTTL {
				delete(jailStorageCache, k)
			}
		}
	}
	jailStorageCache[key] = cachedJailStorage{at: time.Now(), val: store}
	jailStorageMu.Unlock()
	return val, nil
}

// InvalidateJailStorage clears any cached JailStorage entry for name across engines.
func InvalidateJailStorage(name string) {
	if name == "" {
		return
	}
	suffix := ":" + name
	jailStorageMu.Lock()
	for k := range jailStorageCache {
		if strings.HasSuffix(k, suffix) {
			delete(jailStorageCache, k)
		}
	}
	jailStorageMu.Unlock()
}

// BoundedDirSize sums allocated disk bytes for regular files under dir (using
// st_blocks*512 when available so sparse files like /var/log/lastlog do not
// inflate usage, and deduplicating hardlinks), stopping once budget elapses.
// An optional top-level child directory (such as ".appjail" on thin jails) is skipped.
func BoundedDirSize(dir string, budget time.Duration, skipTopDir string) (int64, bool) {
	if strings.TrimSpace(dir) == "" {
		return 0, false
	}
	cleanRoot := filepath.Clean(dir)
	skipPath := ""
	if skipTopDir != "" {
		skipPath = filepath.Join(cleanRoot, skipTopDir)
	}
	deadline := time.Now().Add(budget)
	var total int64
	more := false
	seenHardlinks := map[[2]uint64]bool{}
	_ = filepath.WalkDir(cleanRoot, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return nil
		}
		if skipPath != "" && path == skipPath && d.IsDir() {
			return filepath.SkipDir
		}
		if time.Now().After(deadline) {
			more = true
			return filepath.SkipAll
		}
		if d.Type().IsRegular() {
			if info, err := d.Info(); err == nil {
				if st, ok := info.Sys().(*syscall.Stat_t); ok && st != nil {
					if uint64(st.Nlink) > 1 {
						key := [2]uint64{uint64(st.Dev), uint64(st.Ino)}
						if seenHardlinks[key] {
							return nil
						}
						seenHardlinks[key] = true
					}
					logical := info.Size()
					alloc := int64(st.Blocks) * 512
					if alloc == 0 {
						// Truly sparse (0 blocks allocated) or empty file.
					} else if st.Blocks == 1 && logical > 512 && logical <= 65536 {
						// ZFS reports st_blocks=1 (512B dnode) for newly written files
						// still dirty in ARC before TXG commit; count logical bytes for
						// small files while capping large sparse files like /var/log/lastlog.
						total += logical
					} else if alloc < logical {
						total += alloc
					} else {
						total += logical
					}
					return nil
				}
				total += info.Size()
			}
		}
		return nil
	})
	return total, more
}

// ZFSUsageFunc matches ZFSUsage so engine storage helpers can accept test doubles.
type ZFSUsageFunc func(ctx context.Context, target string) (dataset string, used int64, refer int64, mountpoint string, ok bool)

// ZFSUsage queries exact used/referenced byte counts and mountpoint for a ZFS
// dataset name or mounted path via `zfs list -Hp`.
func ZFSUsage(ctx context.Context, target string) (dataset string, used int64, refer int64, mountpoint string, ok bool) {
	target = strings.TrimSpace(target)
	if target == "" {
		return "", 0, 0, "", false
	}
	out, err := exec.CommandContext(ctx, "zfs", "list", "-Hp", "-o", "name,used,refer,mountpoint", target).Output()
	if err != nil {
		return "", 0, 0, "", false
	}
	return ParseZFSUsageLine(string(out))
}

// ParseZFSUsageLine parses one tab-delimited `zfs list -Hp -o name,used,refer,mountpoint` line.
func ParseZFSUsageLine(raw string) (dataset string, used int64, refer int64, mountpoint string, ok bool) {
	line := strings.TrimRight(raw, "\r\n")
	if idx := strings.IndexByte(line, '\n'); idx >= 0 {
		line = strings.TrimRight(line[:idx], "\r")
	}
	parts := strings.SplitN(line, "\t", 4)
	if len(parts) != 4 || parts[0] == "" {
		return "", 0, 0, "", false
	}
	u, err1 := strconv.ParseInt(parts[1], 10, 64)
	r, err2 := strconv.ParseInt(parts[2], 10, 64)
	if err1 != nil || err2 != nil {
		return "", 0, 0, "", false
	}
	return parts[0], u, r, parts[3], true
}

// FjordRootFromEnv derives fjord's host state directory from FJORD_STACKS_DIR
// (defaulting to /var/db/fjord) so engines can reject bind mounts overlapping it.
func FjordRootFromEnv() string {
	if sd := strings.TrimSpace(os.Getenv("FJORD_STACKS_DIR")); sd != "" {
		return filepath.Clean(filepath.Dir(filepath.Clean(sd)))
	}
	return "/var/db/fjord"
}

// ValidateJailIP parses and validates an IPv4/IPv6 address or CIDR prefix for
// a persistent jail/container, rejecting IPv6 %zone suffixes and unparsed text.
func ValidateJailIP(raw string) (addr netip.Addr, prefixBits int, err error) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return netip.Addr{}, 0, fmt.Errorf("%w: empty IP address", ErrInvalidInput)
	}
	if strings.Contains(raw, "%") {
		return netip.Addr{}, 0, fmt.Errorf("%w: IPv6 zone identifiers are not allowed", ErrInvalidInput)
	}
	if strings.Contains(raw, "/") {
		p, perr := netip.ParsePrefix(raw)
		if perr != nil || !p.Addr().IsValid() || p.Addr().Zone() != "" {
			return netip.Addr{}, 0, fmt.Errorf("%w: invalid IP CIDR %q", ErrInvalidInput, raw)
		}
		a := p.Addr().Unmap()
		if a.Is4() && p.Bits() > 32 {
			return netip.Addr{}, 0, fmt.Errorf("%w: invalid IPv4 prefix %q", ErrInvalidInput, raw)
		}
		return a, p.Bits(), nil
	}
	a, aerr := netip.ParseAddr(raw)
	if aerr != nil || !a.IsValid() || a.Zone() != "" {
		return netip.Addr{}, 0, fmt.Errorf("%w: invalid IP address %q", ErrInvalidInput, raw)
	}
	return a.Unmap(), 0, nil
}

// ValidateJailMount validates a persistent jail/container bind mount spec
// ("/host/path:/jail/path" with optional ":ro" or ":rw"), cleaning both paths,
// rejecting extra colons, empty or unsupported options (such as ":U", ":z",
// ":Z", ":ro,"), whitespace/control characters, root mounts ("/"), and any
// host path overlapping forbidRoot (e.g. /var/db/fjord).
func ValidateJailMount(raw, forbidRoot string) (src, dst string, readOnly bool, err error) {
	var selinux string
	src, dst, readOnly, selinux, err = ValidateJailMountWithOptions(raw, forbidRoot)
	if err != nil {
		return "", "", false, err
	}
	if selinux != "" {
		return "", "", false, fmt.Errorf("%w: SELinux mount option %q is not supported for persistent jail mounts (only ro or rw allowed)", ErrInvalidInput, selinux)
	}
	return src, dst, readOnly, nil
}

// ValidateJailMountWithOptions parses and validates a persistent jail/container
// bind mount spec including optional ro/rw and SELinux z/Z flags.
func ValidateJailMountWithOptions(raw, forbidRoot string) (src, dst string, readOnly bool, selinux string, err error) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return "", "", false, "", fmt.Errorf("%w: empty mount", ErrInvalidInput)
	}
	for i := 0; i < len(raw); i++ {
		c := raw[i]
		if c <= 0x20 || c == 0x7f || c == '"' || c == '\'' || c == '`' || c == ';' || c == '$' {
			return "", "", false, "", fmt.Errorf("%w: invalid characters in mount %q", ErrInvalidInput, raw)
		}
	}
	parts := strings.Split(raw, ":")
	if len(parts) < 2 || len(parts) > 3 {
		return "", "", false, "", fmt.Errorf("%w: invalid mount format %q (expected /host:/container[:opts])", ErrInvalidInput, raw)
	}
	if len(parts) == 3 {
		if parts[2] == "" {
			return "", "", false, "", fmt.Errorf("%w: empty mount option in %q", ErrInvalidInput, raw)
		}
		var hasRO, hasRW bool
		for _, opt := range strings.Split(parts[2], ",") {
			switch opt {
			case "":
				return "", "", false, "", fmt.Errorf("%w: empty mount option in %q", ErrInvalidInput, raw)
			case "ro":
				hasRO = true
				readOnly = true
			case "rw":
				hasRW = true
			case "z", "Z":
				if selinux != "" && selinux != opt {
					return "", "", false, "", fmt.Errorf("%w: conflicting SELinux mount options %s and %s in %q", ErrInvalidInput, selinux, opt, raw)
				}
				selinux = opt
			default:
				return "", "", false, "", fmt.Errorf("%w: unsupported mount option %q (only ro or rw allowed)", ErrInvalidInput, opt)
			}
		}
		if hasRO && hasRW {
			return "", "", false, "", fmt.Errorf("%w: conflicting mount options ro and rw in %q", ErrInvalidInput, raw)
		}
	}
	rawSrc, rawDst := parts[0], parts[1]
	if !strings.HasPrefix(rawSrc, "/") || !strings.HasPrefix(rawDst, "/") {
		return "", "", false, "", fmt.Errorf("%w: mount paths must be absolute", ErrInvalidInput)
	}
	for _, seg := range append(strings.Split(rawSrc, "/"), strings.Split(rawDst, "/")...) {
		if seg == ".." {
			return "", "", false, "", fmt.Errorf("%w: mount paths must not contain '..'", ErrInvalidInput)
		}
	}
	src = filepath.Clean(rawSrc)
	dst = filepath.Clean(rawDst)
	if src == "/" || dst == "/" {
		return "", "", false, "", fmt.Errorf("%w: mounting '/' is not allowed", ErrInvalidInput)
	}
	srcCands := []string{src}
	if realSrc, ok := evalNearestSymlinksPath(src); ok && realSrc != src {
		srcCands = append(srcCands, realSrc)
	}
	var forbidCands []string
	if forbid := strings.TrimSpace(forbidRoot); forbid != "" {
		cleanForbid := filepath.Clean(forbid)
		if cleanForbid != "/" {
			forbidCands = append(forbidCands, cleanForbid)
			if realForbid, ok := evalNearestSymlinksPath(cleanForbid); ok && realForbid != cleanForbid && realForbid != "/" {
				forbidCands = append(forbidCands, realForbid)
			}
		}
	}
	for _, cand := range srcCands {
		if cand == "/" {
			return "", "", false, "", fmt.Errorf("%w: mounting '/' is not allowed", ErrInvalidInput)
		}
		for _, cleanForbid := range forbidCands {
			if cand == cleanForbid ||
				strings.HasPrefix(cand, cleanForbid+string(filepath.Separator)) ||
				strings.HasPrefix(cleanForbid, cand+string(filepath.Separator)) {
				return "", "", false, "", fmt.Errorf("%w: mounting fjord's state directory (%s) is not allowed", ErrInvalidInput, forbidCands[0])
			}
		}
	}
	return src, dst, readOnly, selinux, nil
}

func evalNearestSymlinksPath(p string) (string, bool) {
	cur := filepath.Clean(p)
	var tail []string
	for {
		if _, err := os.Lstat(cur); err == nil {
			realCur, err := filepath.EvalSymlinks(cur)
			if err != nil {
				return "", false
			}
			for i := len(tail) - 1; i >= 0; i-- {
				realCur = filepath.Join(realCur, tail[i])
			}
			return filepath.Clean(realCur), true
		}
		parent := filepath.Dir(cur)
		if parent == cur {
			return "", false
		}
		tail = append(tail, filepath.Base(cur))
		cur = parent
	}
}

var validAllowFlagRe = regexp.MustCompile(`^allow\.[a-z0-9._]+$`)

// ValidateAllowFlags validates and deduplicates FreeBSD jail allow.* flags at
// the engine boundary so malformed entries cannot inject template or annotation
// syntax.
func ValidateAllowFlags(allow []string) ([]string, error) {
	seen := make(map[string]bool, len(allow))
	var out []string
	for _, raw := range allow {
		flag := strings.TrimSpace(raw)
		if flag == "" {
			continue
		}
		if !strings.HasPrefix(flag, "allow.") {
			flag = "allow." + flag
		}
		if !validAllowFlagRe.MatchString(flag) {
			return nil, fmt.Errorf("%w: invalid allow flag %q", ErrInvalidInput, raw)
		}
		if !seen[flag] {
			seen[flag] = true
			out = append(out, flag)
		}
	}
	return out, nil
}

// ComposeAllowFlags extracts and validates FreeBSD org.freebsd.jail.allow.*
// annotations from a Compose service's annotations map. Truthy entries
// ("true", "1", "yes") are normalized to "allow.<flag>" in sorted order;
// falsy entries ("false", "0", "no", "") are omitted.
func ComposeAllowFlags(annotations map[string]string) ([]string, error) {
	if len(annotations) == 0 {
		return nil, nil
	}
	var keys []string
	for k := range annotations {
		if strings.HasPrefix(k, "org.freebsd.jail.allow.") {
			keys = append(keys, k)
		}
	}
	if len(keys) == 0 {
		return nil, nil
	}
	sort.Strings(keys)
	var raw []string
	for _, k := range keys {
		val := strings.ToLower(strings.TrimSpace(annotations[k]))
		switch val {
		case "", "false", "0", "no":
			continue
		case "true", "1", "yes":
			raw = append(raw, strings.TrimPrefix(k, "org.freebsd.jail."))
		default:
			return nil, fmt.Errorf("%w: invalid value %q for annotation %s", ErrInvalidInput, annotations[k], k)
		}
	}
	return ValidateAllowFlags(raw)
}

// FormatJailMountOpt formats canonical mount option flags (ro, z, Z).
func FormatJailMountOpt(readOnly bool, selinux string) string {
	var opts []string
	if readOnly {
		opts = append(opts, "ro")
	}
	if selinux == "z" || selinux == "Z" {
		opts = append(opts, selinux)
	}
	if len(opts) == 0 {
		return ""
	}
	return ":" + strings.Join(opts, ",")
}

// ValidateJailMounts validates and normalizes a list of persistent jail bind
// mount specs, rejecting duplicate cleaned destination paths.
func ValidateJailMounts(mounts []string, forbidRoot string) ([]string, error) {
	seenDst := make(map[string]bool, len(mounts))
	var clean []string
	for _, m := range mounts {
		if strings.TrimSpace(m) == "" {
			continue
		}
		src, dst, ro, err := ValidateJailMount(m, forbidRoot)
		if err != nil {
			return nil, err
		}
		if seenDst[dst] {
			return nil, fmt.Errorf("%w: duplicate mount destination %q", ErrInvalidInput, dst)
		}
		seenDst[dst] = true
		spec := src + ":" + dst
		if ro {
			spec += ":ro"
		}
		clean = append(clean, spec)
	}
	return clean, nil
}

// BestErrorLine picks the most relevant error line from command stderr,
// skipping preceding warning/info/debug lines such as logrus `level=warning`.
func BestErrorLine(s string) string {
	last := ""
	for _, line := range strings.Split(s, "\n") {
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}
		lower := strings.ToLower(line)
		if strings.HasPrefix(lower, "error:") || strings.HasPrefix(lower, "fatal:") || strings.Contains(lower, "level=error") || strings.Contains(lower, "level=fatal") {
			return line
		}
		if !strings.Contains(lower, "level=warning") && !strings.Contains(lower, "level=info") && !strings.Contains(lower, "level=debug") {
			last = line
		} else if last == "" {
			last = line
		}
	}
	return last
}
