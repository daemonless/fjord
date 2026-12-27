package appjail

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/netip"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/daemonless/fjord/pkg/compose"
	"github.com/daemonless/fjord/pkg/engine"
	"github.com/daemonless/fjord/pkg/engine/guest"
	"github.com/daemonless/fjord/pkg/hostnet"
	"github.com/daemonless/fjord/pkg/stack"
)

var (
	_ engine.PersistentJailer     = (*Backend)(nil)
	_ engine.JailStorageUnmounter = (*Backend)(nil)
	_ engine.JailInterfaceNamer   = (*Backend)(nil)

	validAppJailNetRe = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9._-]*$`)
)

var (
	releasesMu             sync.Mutex
	releasesCached         []engine.JailRelease
	releasesFetched        time.Time
	remoteReleasesMu       sync.Mutex
	remoteReleasesCached   []string
	remoteReleasesFetched  time.Time
	remoteReleasesErrAt    time.Time
	remoteReleasesInFlight bool
	remoteReleasesDone     chan struct{}
	remoteReleasesBaseURL  = "https://download.freebsd.org/releases/"
	remoteReleasesClient   = http.DefaultClient
	bridgeLeaseMu          sync.Mutex
	acquireBridgeLeaseFn   = acquireBridgeLease
	epairNetForFn          = epairNetFor
)

var (
	freebsdReleaseRe    = regexp.MustCompile(`^(\d+)\.(\d+)-(?:RELEASE|STABLE|CURRENT|RC\d+|BETA\d+|ALPHA\d+)(?:-p\d+)?$`)
	freebsdFTPReleaseRe = regexp.MustCompile(`(\d+\.\d+-RELEASE)`)
)

func appjailNetHelperDir() string {
	return filepath.Join(engine.FjordRootFromEnv(), "appjail-net")
}

// UnmountJailStorage unmounts an OCI AppJail jail's buildah container layer so
// `zfs rollback` can restore a mountpoint=legacy layer while the jail is stopped.
func (b *Backend) UnmountJailStorage(ctx context.Context, name string) error {
	_ = exec.CommandContext(ctx, "appjail", "oci", "umount", name).Run()
	ctrName := "appjail-" + name
	if co, err := exec.CommandContext(ctx, "appjail", "oci", "get-container-name", name).Output(); err == nil {
		if s := strings.TrimSpace(string(co)); s != "" {
			ctrName = s
		}
	}
	_ = exec.CommandContext(ctx, "buildah", "umount", ctrName).Run()
	engine.InvalidateJailStorage(name)
	return nil
}

func isNativeFreeBSDRelease(ref string) bool {
	ref = strings.TrimSpace(ref)
	if ref == "" || strings.ContainsAny(ref, "/:") {
		return false
	}
	return freebsdReleaseRe.MatchString(ref)
}

func invalidateReleasesCache() {
	releasesMu.Lock()
	releasesFetched = time.Time{}
	releasesCached = nil
	releasesMu.Unlock()
}

// Releases returns native FreeBSD releases for AppJail: locally fetched
// releases (`appjail fetch list`, Fetched=true) merged with official published
// FreeBSD releases <= the host kernel version (Fetched=false, auto-fetched on
// create via `appjail fetch www`). Remote discovery never blocks the caller;
// cold or stale remote caches trigger a singleflight background refresh.
func (b *Backend) Releases(ctx context.Context) ([]engine.JailRelease, error) {
	releasesMu.Lock()
	if !releasesFetched.IsZero() && time.Since(releasesFetched) < 30*time.Second {
		cp := append([]engine.JailRelease(nil), releasesCached...)
		releasesMu.Unlock()
		return cp, nil
	}
	releasesMu.Unlock()

	local, err := localFetchedReleases(ctx)
	if err != nil {
		return nil, err
	}
	arch := freebsdArchName(runtime.GOARCH)
	hostVer, hostMaj, hostMin := hostFreeBSDRelease(ctx)
	remote := cachedRemoteFreeBSDReleases(arch)
	res := mergeFreeBSDReleases(arch, hostVer, hostMaj, hostMin, local, remote)

	releasesMu.Lock()
	releasesCached = append([]engine.JailRelease(nil), res...)
	releasesFetched = time.Now()
	releasesMu.Unlock()
	return res, nil
}

func freebsdArchName(goarch string) string {
	switch goarch {
	case "arm64":
		return "arm64"
	case "386":
		return "i386"
	default:
		return "amd64"
	}
}

func localFetchedReleases(ctx context.Context) ([]engine.JailRelease, error) {
	out, err := exec.CommandContext(ctx, "appjail", "fetch", "list").Output()
	if err != nil {
		return nil, err
	}
	var res []engine.JailRelease
	for _, line := range strings.Split(string(out), "\n") {
		f := strings.Fields(line)
		if len(f) < 2 || f[0] == "ARCH" {
			continue
		}
		name := "default"
		if len(f) >= 3 {
			name = f[2]
		}
		res = append(res, engine.JailRelease{
			Arch:    f[0],
			Version: f[1],
			Name:    name,
			Fetched: true,
		})
	}
	return res, nil
}

func parseFreeBSDMajorMinor(ver string) (int, int, bool) {
	m := freebsdReleaseRe.FindStringSubmatch(strings.TrimSpace(ver))
	if len(m) < 3 {
		return 0, 0, false
	}
	maj, err1 := strconv.Atoi(m[1])
	min, err2 := strconv.Atoi(m[2])
	if err1 != nil || err2 != nil {
		return 0, 0, false
	}
	return maj, min, true
}

func hostFreeBSDRelease(ctx context.Context) (baseVer string, maj, min int) {
	for _, cmd := range [][]string{{"/bin/freebsd-version", "-k"}, {"uname", "-r"}} {
		out, err := exec.CommandContext(ctx, cmd[0], cmd[1:]...).Output()
		if err != nil {
			continue
		}
		raw := strings.TrimSpace(string(out))
		if mj, mn, ok := parseFreeBSDMajorMinor(raw); ok {
			if strings.Contains(raw, "-RELEASE") {
				return fmt.Sprintf("%d.%d-RELEASE", mj, mn), mj, mn
			}
			return "", mj, mn
		}
	}
	return "", 0, 0
}

func cachedRemoteFreeBSDReleases(arch string) []string {
	remoteReleasesMu.Lock()
	cp := append([]string(nil), remoteReleasesCached...)
	fresh := !remoteReleasesFetched.IsZero() && time.Since(remoteReleasesFetched) < 15*time.Minute
	cooling := !remoteReleasesErrAt.IsZero() && time.Since(remoteReleasesErrAt) < 2*time.Minute
	if !fresh && !cooling && !remoteReleasesInFlight {
		remoteReleasesInFlight = true
		done := make(chan struct{})
		remoteReleasesDone = done
		baseURL := remoteReleasesBaseURL
		client := remoteReleasesClient
		go refreshRemoteFreeBSDReleases(arch, baseURL, client, done)
	}
	remoteReleasesMu.Unlock()
	return cp
}

func refreshRemoteFreeBSDReleases(arch, baseURL string, client *http.Client, done chan struct{}) {
	defer close(done)
	defer func() {
		remoteReleasesMu.Lock()
		remoteReleasesInFlight = false
		remoteReleasesMu.Unlock()
	}()

	if client == nil {
		client = http.DefaultClient
	}
	reqCtx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	u := strings.TrimRight(baseURL, "/") + "/" + arch + "/"
	req, err := http.NewRequestWithContext(reqCtx, http.MethodGet, u, nil)
	if err != nil {
		remoteReleasesMu.Lock()
		remoteReleasesErrAt = time.Now()
		remoteReleasesMu.Unlock()
		return
	}
	resp, err := client.Do(req)
	if err != nil {
		remoteReleasesMu.Lock()
		remoteReleasesErrAt = time.Now()
		remoteReleasesMu.Unlock()
		return
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		remoteReleasesMu.Lock()
		remoteReleasesErrAt = time.Now()
		remoteReleasesMu.Unlock()
		return
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, 256*1024))
	if err != nil {
		remoteReleasesMu.Lock()
		remoteReleasesErrAt = time.Now()
		remoteReleasesMu.Unlock()
		return
	}
	seen := map[string]bool{}
	var vers []string
	for _, m := range freebsdFTPReleaseRe.FindAllStringSubmatch(string(body), -1) {
		if len(m) >= 2 && !seen[m[1]] {
			seen[m[1]] = true
			vers = append(vers, m[1])
		}
	}
	remoteReleasesMu.Lock()
	if len(vers) > 0 {
		remoteReleasesCached = append([]string(nil), vers...)
		remoteReleasesFetched = time.Now()
		remoteReleasesErrAt = time.Time{}
	} else {
		remoteReleasesErrAt = time.Now()
	}
	remoteReleasesMu.Unlock()
	if len(vers) > 0 {
		invalidateReleasesCache()
	}
}

func mergeFreeBSDReleases(arch, hostVer string, hostMaj, hostMin int, local []engine.JailRelease, remote []string) []engine.JailRelease {
	byVer := map[string]engine.JailRelease{}
	var order []string
	add := func(r engine.JailRelease) {
		if r.Version == "" {
			return
		}
		if cur, exists := byVer[r.Version]; exists {
			if r.Fetched && !cur.Fetched {
				byVer[r.Version] = r
			}
			return
		}
		byVer[r.Version] = r
		order = append(order, r.Version)
	}
	for _, r := range local {
		r.Fetched = true
		add(r)
	}
	compat := func(ver string) bool {
		if hostMaj <= 0 {
			return true
		}
		mj, mn, ok := parseFreeBSDMajorMinor(ver)
		if !ok {
			return false
		}
		return mj < hostMaj || (mj == hostMaj && mn <= hostMin)
	}
	if hostVer != "" {
		add(engine.JailRelease{Arch: arch, Version: hostVer, Name: "default", Fetched: false})
	}
	for _, v := range remote {
		if compat(v) {
			add(engine.JailRelease{Arch: arch, Version: v, Name: "default", Fetched: false})
		}
	}
	sort.SliceStable(order, func(i, j int) bool {
		mi, ni, oki := parseFreeBSDMajorMinor(order[i])
		mj, nj, okj := parseFreeBSDMajorMinor(order[j])
		if oki && okj {
			if mi != mj {
				return mi > mj
			}
			if ni != nj {
				return ni > nj
			}
		}
		return order[i] > order[j]
	})
	out := make([]engine.JailRelease, 0, len(order))
	for _, v := range order {
		out = append(out, byVer[v])
	}
	return out
}

func (b *Backend) ensureFetchedRelease(ctx context.Context, version string, out io.Writer) error {
	arch := freebsdArchName(runtime.GOARCH)
	if local, err := localFetchedReleases(ctx); err == nil {
		for _, r := range local {
			if r.Version == version && (r.Arch == "" || r.Arch == arch) {
				return nil
			}
		}
	}
	fmt.Fprintf(out, "$ appjail fetch www -a %s -v %s\n", arch, version)
	fc := exec.CommandContext(ctx, "appjail", "fetch", "www", "-a", arch, "-v", version)
	fc.Stdout = out
	fc.Stderr = out
	if err := fc.Run(); err != nil {
		fmt.Fprintf(out, "[error] appjail fetch %s failed: %v\n", version, err)
		return err
	}
	invalidateReleasesCache()
	return nil
}

type jailTemplateOpts struct {
	isOCI      bool
	isLinux    bool
	vnetBridge string
	allow      []string
	prestart   string
	poststart  string
}

func writeJailTemplate(opts jailTemplateOpts) (string, error) {
	f, err := os.CreateTemp("", "fjord-appjail-*.conf")
	if err != nil {
		return "", err
	}
	body := buildJailTemplateBody(opts)
	if _, err := f.WriteString(body); err != nil {
		f.Close()
		os.Remove(f.Name())
		return "", err
	}
	if err := f.Chmod(0o644); err != nil {
		f.Close()
		os.Remove(f.Name())
		return "", err
	}
	if err := f.Close(); err != nil {
		os.Remove(f.Name())
		return "", err
	}
	return f.Name(), nil
}

func buildJailTemplateBody(opts jailTemplateOpts) string {
	var body strings.Builder
	body.WriteString("persist\n")
	for _, flag := range cleanAllowFlags(opts.allow) {
		body.WriteString(flag + "\n")
	}
	if !opts.isOCI {
		body.WriteString("mount.devfs\n")
		body.WriteString("exec.start: \"/bin/sh /etc/rc\"\n")
		body.WriteString("exec.stop: \"/bin/sh /etc/rc.shutdown jail\"\n")
	} else if opts.isLinux {
		if opts.vnetBridge != "" {
			fmt.Fprintf(&body, "exec.prestart: \"/sbin/ifconfig %s >/dev/null 2>&1 || (appjail network plug -e fjordinit -n %s && appjail network unplug %s fjordinit)\"\n",
				opts.vnetBridge, opts.vnetBridge, opts.vnetBridge)
		}
	} else {
		body.WriteString("mount.devfs\n")
		body.WriteString("exec.start: \"/bin/sh -c 'if [ -r /etc/rc ]; then exec /bin/sh /etc/rc; fi'\"\n")
		body.WriteString("exec.stop: \"/bin/sh -c 'if [ -r /etc/rc.shutdown ]; then exec /bin/sh /etc/rc.shutdown jail; fi'\"\n")
	}
	if opts.prestart != "" {
		op := ":"
		if opts.isOCI && opts.isLinux && opts.vnetBridge != "" {
			op = "+:"
		}
		fmt.Fprintf(&body, "exec.prestart%s %q\n", op, opts.prestart)
	}
	if opts.poststart != "" {
		fmt.Fprintf(&body, "exec.poststart: %q\n", opts.poststart)
	}
	return body.String()
}

func cleanAllowFlags(allow []string) []string {
	clean, err := engine.ValidateAllowFlags(allow)
	if err != nil {
		return nil
	}
	return clean
}

// ensureSafeJailMountTargets walks and creates each nullfs mount destination
// strictly inside jailRoot using os.OpenRoot so a symlink planted by root
// inside a persistent jail cannot redirect mount_nullfs onto the host.
func ensureSafeJailMountTargets(jailRoot string, dsts []string) error {
	if len(dsts) == 0 {
		return nil
	}
	cleanRoot := filepath.Clean(strings.TrimSpace(jailRoot))
	if cleanRoot == "" || cleanRoot == "/" {
		return fmt.Errorf("%w: invalid jail root %q", engine.ErrInvalidInput, jailRoot)
	}
	root, err := os.OpenRoot(cleanRoot)
	if err != nil {
		return fmt.Errorf("open jail root %s: %w", cleanRoot, err)
	}
	defer root.Close()
	for _, raw := range dsts {
		dst := filepath.Clean(strings.TrimSpace(raw))
		if !strings.HasPrefix(dst, "/") || dst == "/" {
			return fmt.Errorf("%w: invalid mount destination %q", engine.ErrInvalidInput, raw)
		}
		rel := strings.TrimPrefix(dst, "/")
		cur := ""
		for _, seg := range strings.Split(rel, "/") {
			if seg == "" || seg == "." {
				continue
			}
			if seg == ".." {
				return fmt.Errorf("%w: mount destination %q must not contain '..'", engine.ErrInvalidInput, raw)
			}
			if cur == "" {
				cur = seg
			} else {
				cur = filepath.Join(cur, seg)
			}
			fi, lerr := root.Lstat(cur)
			if os.IsNotExist(lerr) {
				if merr := root.Mkdir(cur, 0o755); merr != nil {
					return fmt.Errorf("create mount destination %s: %w", dst, merr)
				}
				continue
			}
			if lerr != nil {
				return fmt.Errorf("%w: inspect mount destination %s: %v", engine.ErrInvalidInput, dst, lerr)
			}
			if fi.Mode()&os.ModeSymlink != 0 {
				return fmt.Errorf("%w: mount destination %s traverses symlink /%s inside jail", engine.ErrInvalidInput, dst, cur)
			}
			if !fi.IsDir() {
				return fmt.Errorf("%w: mount destination %s: /%s is not a directory", engine.ErrInvalidInput, dst, cur)
			}
		}
	}
	return nil
}

func validateExistingJailFstabTargets(ctx context.Context, name, jailRoot string) error {
	out, err := exec.CommandContext(ctx, "appjail", "fstab", "jail", name, "list", "-HIpt", "type", "destination").Output()
	if err != nil {
		return nil
	}
	var dsts []string
	for _, line := range strings.Split(strings.TrimSpace(string(out)), "\n") {
		f := strings.Fields(line)
		if len(f) >= 2 && f[0] == "nullfs" {
			dsts = append(dsts, f[1])
		}
	}
	return ensureSafeJailMountTargets(jailRoot, dsts)
}

// jailEpairMAC derives a stable FreeBSD locally-administered MAC (58:9c:fc:...)
// for a jail on a LAN bridge so DHCP reservations and router leases stick
// across Stop, Start, Restart, and host reboots.
func jailEpairMAC(bridge, jailName string) string {
	host, _ := os.Hostname()
	sum := sha256.Sum256([]byte("fjord-appjail-epair\x00" + host + "\x00" + bridge + "\x00" + jailName))
	return fmt.Sprintf("58:9c:fc:%02x:%02x:%02x", sum[0], sum[1], sum[2])
}

type bridgeLease struct {
	IP      string
	Mask    string
	Gateway string
	DNS     string
}

func parseValidIPv4(raw string) (string, bool) {
	a, err := netip.ParseAddr(strings.TrimSpace(raw))
	if err != nil || !a.IsValid() || a.Zone() != "" || !a.Unmap().Is4() {
		return "", false
	}
	return a.Unmap().String(), true
}

func cleanDNSList(raw string) string {
	var clean []string
	for _, tok := range strings.Fields(strings.ReplaceAll(raw, ",", " ")) {
		a, err := netip.ParseAddr(tok)
		if err == nil && a.IsValid() && a.Zone() == "" {
			clean = append(clean, a.Unmap().String())
		}
	}
	return strings.Join(clean, " ")
}

func acquireBridgeLease(ctx context.Context, bridge, mac, hostname string, out io.Writer) (bridgeLease, error) {
	bridgeLeaseMu.Lock()
	defer bridgeLeaseMu.Unlock()

	epOut, err := exec.CommandContext(ctx, "/sbin/ifconfig", "epair", "create").Output()
	if err != nil {
		return bridgeLease{}, fmt.Errorf("create DHCP probe epair: %w", err)
	}
	epa := strings.TrimSpace(string(epOut))
	if !strings.HasSuffix(epa, "a") {
		return bridgeLease{}, fmt.Errorf("unexpected epair %q", epa)
	}
	epb := strings.TrimSuffix(epa, "a") + "b"
	defer exec.Command("/sbin/ifconfig", epa, "destroy").Run()

	for _, step := range [][]string{
		{epa, "description", "fjord-appjail-dhcp"},
		{epb, "ether", mac},
		{bridge, "addm", epa},
		{epa, "up"},
		{epb, "up"},
	} {
		if msg, err := exec.CommandContext(ctx, "/sbin/ifconfig", step...).CombinedOutput(); err != nil {
			return bridgeLease{}, fmt.Errorf("ifconfig %s: %s", strings.Join(step, " "), strings.TrimSpace(string(msg)))
		}
	}

	dir, err := os.MkdirTemp("", "fjord-aj-dhcp-")
	if err != nil {
		return bridgeLease{}, err
	}
	defer os.RemoveAll(dir)
	resPath := filepath.Join(dir, "res")
	scriptPath := filepath.Join(dir, "script")
	confPath := filepath.Join(dir, "conf")
	script := "#!/bin/sh\ncase \"$reason\" in\nBOUND|RENEW|REBIND|REBOOT)\n" +
		"  printf '%s|%s|%s|%s\\n' \"$new_ip_address\" \"$new_subnet_mask\" \"$new_routers\" \"$new_domain_name_servers\" > " + resPath + "\n" +
		"  ;;\nesac\nexit 0\n"
	if err := os.WriteFile(scriptPath, []byte(script), 0o755); err != nil {
		return bridgeLease{}, err
	}
	conf := fmt.Sprintf("interface %q { send host-name %q; script %q; }\n", epb, hostname, scriptPath)
	if err := os.WriteFile(confPath, []byte(conf), 0o644); err != nil {
		return bridgeLease{}, err
	}

	pctx, cancel := context.WithTimeout(ctx, 12*time.Second)
	defer cancel()
	cmd := exec.CommandContext(pctx, "/sbin/dhclient", "-d",
		"-c", confPath, "-l", filepath.Join(dir, "lease"), "-p", filepath.Join(dir, "pid"), epb)
	if err := cmd.Start(); err != nil {
		return bridgeLease{}, fmt.Errorf("start dhclient: %w", err)
	}
	defer func() {
		_ = cmd.Process.Kill()
		_ = cmd.Wait()
	}()

	for {
		if raw, err := os.ReadFile(resPath); err == nil && len(strings.TrimSpace(string(raw))) > 0 {
			parts := strings.Split(strings.TrimSpace(string(raw)), "|")
			if len(parts) < 2 {
				return bridgeLease{}, fmt.Errorf("invalid DHCP response %q on %s", strings.TrimSpace(string(raw)), bridge)
			}
			ip4, ok1 := parseValidIPv4(parts[0])
			mask4, ok2 := parseValidIPv4(parts[1])
			if !ok1 || !ok2 {
				return bridgeLease{}, fmt.Errorf("invalid DHCP address %q on %s", strings.TrimSpace(string(raw)), bridge)
			}
			var gw, dns string
			if len(parts) > 2 {
				if f := strings.Fields(parts[2]); len(f) > 0 {
					if g, ok := parseValidIPv4(f[0]); ok {
						gw = g
					}
				}
			}
			if len(parts) > 3 {
				dns = cleanDNSList(parts[3])
			}
			l := bridgeLease{IP: ip4, Mask: mask4, Gateway: gw, DNS: dns}
			fmt.Fprintf(out, "[fjord] leased %s (gateway %s) on %s for %s\n", l.IP, l.Gateway, bridge, mac)
			return l, nil
		}
		select {
		case <-pctx.Done():
			return bridgeLease{}, fmt.Errorf("no DHCP server answered on %s within 12s", bridge)
		case <-time.After(200 * time.Millisecond):
		}
	}
}

// writeEpairDHCPHelper installs a host-side prestart/poststart script under
// <fjordRoot>/appjail-net/<jail>[-<iface>].sh so OCI and Linuxulator jails
// without /etc/rc or /sbin/dhclient renew their LAN DHCP lease and configure
// sb_<iface> safely without shell-sourcing untrusted DHCP strings.
func writeEpairDHCPHelper(jailName, bridge, iface, mac string, initial bridgeLease, setDefaultGW bool) (string, error) {
	helperDir := appjailNetHelperDir()
	if err := os.MkdirAll(helperDir, 0o755); err != nil {
		return "", err
	}
	helperKey := jailName
	if iface != "" && iface != shortIface(jailName) {
		helperKey = jailName + "-" + iface
	}
	leaseFile := filepath.Join(helperDir, helperKey+".lease")
	scriptFile := filepath.Join(helperDir, helperKey+".sh")
	leaseBody := fmt.Sprintf("IP=%s\nMASK=%s\nGW=%s\nDNS=%s\nTS=%d\n",
		initial.IP, initial.Mask, initial.Gateway, initial.DNS, time.Now().Unix())
	if err := os.WriteFile(leaseFile, []byte(leaseBody), 0o600); err != nil {
		return "", err
	}
	helper := buildEpairDHCPHelperScript(jailName, bridge, "sb_"+iface, mac, leaseFile, setDefaultGW)
	if err := os.WriteFile(scriptFile, []byte(helper), 0o755); err != nil {
		return "", err
	}
	return scriptFile, nil
}

func buildEpairDHCPHelperScript(jailName, bridge, sbIface, mac, leaseFile string, setDefaultGW bool) string {
	setGW := "0"
	if setDefaultGW {
		setGW = "1"
	}
	return fmt.Sprintf(`#!/bin/sh
set -e
JAIL=%q
BRIDGE=%q
SB=%q
MAC=%q
LEASE=%q
SET_GW=%q

read_lease() {
  IP=""
  MASK=""
  GW=""
  DNS=""
  TS=0
  [ -r "$LEASE" ] || return 0
  while IFS='=' read -r k v; do
    v="${v#\"}"
    v="${v%%\"}"
    case "$k" in
      IP)   case "$v" in ""|*[!0-9.]*) ;; *) IP="$v" ;; esac ;;
      MASK) case "$v" in ""|*[!0-9.]*) ;; *) MASK="$v" ;; esac ;;
      GW)   case "$v" in ""|*[!0-9.]*) ;; *) GW="$v" ;; esac ;;
      DNS)  case "$v" in *[!0-9a-fA-F:.\ ]*) ;; *) DNS="$v" ;; esac ;;
      TS)   case "$v" in ""|*[!0-9]*) ;; *) TS="$v" ;; esac ;;
    esac
  done < "$LEASE"
}

case "$1" in
prestart)
  NOW=$(date +%%s)
  read_lease
  if [ $((NOW - TS)) -lt 30 ] && [ -n "$IP" ]; then
    exit 0
  fi
  EPA=$(/sbin/ifconfig epair create)
  EPB="${EPA%%a}b"
  TMPD=$(mktemp -d /tmp/fjord-aj-dhcp.XXXXXX)
  trap '/sbin/ifconfig "$EPA" destroy >/dev/null 2>&1 || true; rm -rf "$TMPD"' EXIT
  /sbin/ifconfig "$EPB" ether "$MAC"
  /sbin/ifconfig "$BRIDGE" addm "$EPA"
  /sbin/ifconfig "$EPA" up
  /sbin/ifconfig "$EPB" up
  cat > "$TMPD/script" <<'EOS'
#!/bin/sh
clean_v4() {
  case "$1" in
    ""|*[!0-9.]*) printf '' ;;
    *) printf '%%s' "$1" ;;
  esac
}
case "$reason" in
BOUND|RENEW|REBIND|REBOOT)
  ip=$(clean_v4 "$new_ip_address")
  mask=$(clean_v4 "$new_subnet_mask")
  gw=$(clean_v4 "${new_routers%%%% *}")
  if [ -n "$ip" ] && [ -n "$mask" ]; then
    printf 'IP=%%s\nMASK=%%s\nGW=%%s\n' "$ip" "$mask" "$gw" > "$RES_OUT"
  fi
  ;;
esac
exit 0
EOS
  sed -i '' "s|\$RES_OUT|$TMPD/res|" "$TMPD/script"
  chmod 755 "$TMPD/script"
  printf 'interface "%%s" { send host-name "%%s"; script "%%s"; }\n' "$EPB" "$JAIL" "$TMPD/script" > "$TMPD/conf"
  /sbin/dhclient -d -c "$TMPD/conf" -l "$TMPD/lease" -p "$TMPD/pid" "$EPB" >/dev/null 2>&1 &
  DPID=$!
  i=0
  while [ $i -lt 40 ]; do
    [ -s "$TMPD/res" ] && break
    sleep 0.3
    i=$((i + 1))
  done
  kill "$DPID" >/dev/null 2>&1 || true
  if [ -s "$TMPD/res" ]; then
    cat "$TMPD/res" > "$LEASE"
    printf 'TS=%%s\n' "$(date +%%s)" >> "$LEASE"
    chmod 600 "$LEASE" 2>/dev/null || true
  fi
  ;;
poststart)
  read_lease
  [ -n "$IP" ] || exit 0
  /sbin/ifconfig -j "$JAIL" lo0 inet 127.0.0.1/8 up
  /sbin/ifconfig -j "$JAIL" "$SB" ether "$MAC" >/dev/null 2>&1 || true
  /sbin/ifconfig -j "$JAIL" "$SB" inet "$IP" netmask "${MASK:-255.255.255.0}" up 2>/dev/null || \
    /sbin/ifconfig -j "$JAIL" "$SB" inet "$IP" netmask 255.255.255.255 up
  if [ "$SET_GW" = "1" ] && [ -n "$GW" ]; then
    /sbin/route -j "$JAIL" change default "$GW" >/dev/null 2>&1 || /sbin/route -j "$JAIL" add default "$GW" >/dev/null 2>&1 || true
  fi
  ;;
esac
`, jailName, bridge, sbIface, mac, leaseFile, setGW)
}

func removeEpairDHCPHelper(jailName string) {
	if jailName == "" || strings.ContainsAny(jailName, "/\\*?[]") || strings.Contains(jailName, "..") {
		return
	}
	helperDir := filepath.Clean(appjailNetHelperDir())
	_ = os.Remove(filepath.Join(helperDir, jailName+".sh"))
	_ = os.Remove(filepath.Join(helperDir, jailName+".lease"))
	if matches, err := filepath.Glob(filepath.Join(helperDir, jailName+"-*.*")); err == nil {
		for _, m := range matches {
			if strings.HasSuffix(m, ".sh") || strings.HasSuffix(m, ".lease") {
				if rel, rerr := filepath.Rel(helperDir, m); rerr == nil && !strings.HasPrefix(rel, "..") && !filepath.IsAbs(rel) {
					_ = os.Remove(m)
				}
			}
		}
	}
}

func ensureDefaultVirtualnet(ctx context.Context) string {
	vnet := defaultVirtualnet(ctx)
	if vnet == "" {
		_ = exec.CommandContext(ctx, "appjail", "network", "auto-create").Run()
		vnet = defaultVirtualnet(ctx)
	}
	if vnet != "" && exec.CommandContext(ctx, "/sbin/ifconfig", vnet).Run() != nil {
		_ = exec.CommandContext(ctx, "appjail", "network", "plug", "-e", "fjordinit", "-n", vnet).Run()
		_ = exec.CommandContext(ctx, "appjail", "network", "unplug", vnet, "fjordinit").Run()
	}
	return vnet
}

func jailExists(ctx context.Context, name string) bool {
	return exec.CommandContext(ctx, "appjail", "jail", "get", "-I", "--", name, "path").Run() == nil
}

func hostResolvOnlyLoopback() bool {
	raw, err := os.ReadFile("/etc/resolv.conf")
	if err != nil {
		return false
	}
	sawAny := false
	for _, line := range strings.Split(string(raw), "\n") {
		line = strings.TrimSpace(line)
		if strings.HasPrefix(line, "#") || !strings.HasPrefix(line, "nameserver") {
			continue
		}
		f := strings.Fields(line)
		if len(f) < 2 {
			continue
		}
		sawAny = true
		a, perr := netip.ParseAddr(f[1])
		if perr == nil && !a.IsLoopback() {
			return false
		}
	}
	return sawAny
}

func buildStaticEpairPoststart(jailName, iface, mac, cidr, gateway string) (string, error) {
	addr, bits, err := engine.ValidateJailIP(cidr)
	if err != nil {
		return "", err
	}
	if !addr.Is4() {
		return "", fmt.Errorf("%w: AppJail LAN epair requires an IPv4 address", engine.ErrInvalidInput)
	}
	if bits <= 0 {
		bits = 24
	}
	ipArg := fmt.Sprintf("%s/%d", addr.String(), bits)
	gwCmd := ""
	if gw := strings.TrimSpace(gateway); gw != "" {
		gwAddr, gerr := netip.ParseAddr(gw)
		if gerr != nil || !gwAddr.IsValid() || gwAddr.Zone() != "" || !gwAddr.Unmap().Is4() {
			return "", fmt.Errorf("%w: invalid gateway %q", engine.ErrInvalidInput, gw)
		}
		g4 := gwAddr.Unmap().String()
		gwCmd = fmt.Sprintf("; /sbin/route -j %s change default %s >/dev/null 2>&1 || /sbin/route -j %s add default %s >/dev/null 2>&1 || true",
			jailName, g4, jailName, g4)
	}
	return fmt.Sprintf("/sbin/ifconfig -j %s lo0 inet 127.0.0.1/8 up; /sbin/ifconfig -j %s sb_%s ether %s >/dev/null 2>&1 || true; (/sbin/ifconfig -j %s sb_%s inet %s up 2>/dev/null || /sbin/ifconfig -j %s sb_%s inet %s/32 up)%s",
		jailName, jailName, iface, mac, jailName, iface, ipArg, jailName, iface, addr.String(), gwCmd), nil
}

// CreateJail creates and starts a persistent FreeBSD release or OCI jail via `appjail quick`.
func (b *Backend) CreateJail(ctx context.Context, spec engine.PersistentJailSpec, out io.Writer) error {
	if jailExists(ctx, spec.Name) {
		err := fmt.Errorf("an AppJail jail named %q already exists on this host", spec.Name)
		fmt.Fprintf(out, "[error] %v\n", err)
		return err
	}
	isOCI := !isNativeFreeBSDRelease(spec.Release)
	if isOCI && strings.Contains(spec.Release, ":/") {
		err := fmt.Errorf("unsupported OCI image reference %q", spec.Release)
		fmt.Fprintf(out, "[error] %v\n", err)
		return err
	}
	if !isOCI && strings.TrimSpace(spec.Release) != "" {
		if err := b.ensureFetchedRelease(ctx, strings.TrimSpace(spec.Release), out); err != nil {
			return err
		}
	}
	isLinux := isOCI && strings.HasPrefix(strings.ToLower(strings.TrimSpace(spec.Platform)), "linux")
	netName := strings.TrimSpace(spec.Network)
	if netName != "" && !validAppJailNetRe.MatchString(netName) {
		err := fmt.Errorf("invalid network name %q", netName)
		fmt.Fprintf(out, "[error] %v\n", err)
		return err
	}

	var linuxVnetBridge string
	if isLinux {
		switch {
		case netName == "none" || netName == "host":
		case netName == "" || netName == "bridge":
			linuxVnetBridge = ensureDefaultVirtualnet(ctx)
			if linuxVnetBridge == "" {
				err := fmt.Errorf("could not initialize an AppJail virtual network for %s", spec.Name)
				fmt.Fprintf(out, "[error] %v\n", err)
				return err
			}
		default:
			if _, ok := epairNetFor(netName); !ok {
				linuxVnetBridge = netName
			}
		}
	}

	var prestartHook, poststartHook, epairDNS string
	var netArgs []string
	switch {
	case netName == "none":
		// Isolated jail with no network interface.
	case netName == "host":
		netArgs = append(netArgs, "alias", "ip4_inherit", "ip6_inherit")
	case isLinux && (netName == "" || netName == "bridge"):
		netArgs = append(netArgs, "alias", fmt.Sprintf("virtualnet=%s:%s default", linuxVnetBridge, linuxVnetBridge), "nat")
		if spec.WebPort > 0 {
			netArgs = append(netArgs, fmt.Sprintf("expose=%d:%d", spec.WebPort, spec.WebPort))
		}
	case netName == "" || netName == "bridge":
		vnet := ensureDefaultVirtualnet(ctx)
		iface := shortIface(spec.Name)
		if vnet != "" {
			netArgs = append(netArgs, fmt.Sprintf("virtualnet=%s:%s default", vnet, iface), "nat")
		} else {
			netArgs = append(netArgs, fmt.Sprintf("virtualnet=:%s default", iface), "nat")
		}
		if spec.WebPort > 0 {
			netArgs = append(netArgs, fmt.Sprintf("expose=%d:%d", spec.WebPort, spec.WebPort))
		}
	default:
		if hn, ok := epairNetFor(netName); ok {
			iface := shortIface(spec.Name)
			mac := jailEpairMAC(hn.Bridge, spec.Name)
			netArgs = append(netArgs,
				fmt.Sprintf("bridge=epair:%s bridge:%s", iface, hn.Bridge),
				fmt.Sprintf("macaddr=sb_%s:%s", iface, mac),
			)
			if rawIP := strings.TrimSpace(spec.IP); rawIP != "" {
				cidr := rawIP
				if !strings.Contains(cidr, "/") {
					prefix := "24"
					if _, p, has := strings.Cut(hn.Subnet, "/"); has && p != "" {
						prefix = p
					}
					cidr += "/" + prefix
				}
				psHook, perr := buildStaticEpairPoststart(spec.Name, iface, mac, cidr, hn.Gateway)
				if perr != nil {
					fmt.Fprintf(out, "[error] %v\n", perr)
					return perr
				}
				poststartHook = psHook
				if hostResolvOnlyLoopback() {
					if gw, ok := parseValidIPv4(hn.Gateway); ok {
						epairDNS = gw
					}
				}
			} else {
				lease, err := acquireBridgeLease(ctx, hn.Bridge, mac, spec.Name, out)
				if err != nil {
					fmt.Fprintf(out, "[error] %v\n", err)
					return err
				}
				epairDNS = lease.DNS
				helperPath, err := writeEpairDHCPHelper(spec.Name, hn.Bridge, iface, mac, lease, true)
				if err != nil {
					fmt.Fprintf(out, "[error] write DHCP helper: %v\n", err)
					return err
				}
				prestartHook = helperPath + " prestart"
				poststartHook = helperPath + " poststart"
			}
		} else {
			var cleanIP string
			if rawIP := strings.TrimSpace(spec.IP); rawIP != "" {
				addr, _, ierr := engine.ValidateJailIP(rawIP)
				if ierr != nil || !addr.Is4() {
					err := fmt.Errorf("invalid IPv4 address %q for AppJail virtualnet", rawIP)
					fmt.Fprintf(out, "[error] %v\n", err)
					return err
				}
				cleanIP = addr.String()
			}
			if isLinux {
				if cleanIP != "" {
					netArgs = append(netArgs, "alias", fmt.Sprintf("virtualnet=%s:%s default address:%s", netName, netName, cleanIP), "nat")
				} else {
					netArgs = append(netArgs, "alias", fmt.Sprintf("virtualnet=%s:%s default", netName, netName), "nat")
				}
			} else {
				iface := shortIface(spec.Name)
				if cleanIP != "" {
					netArgs = append(netArgs, fmt.Sprintf("virtualnet=%s:%s default address:%s", netName, iface, cleanIP), "nat")
				} else {
					netArgs = append(netArgs, fmt.Sprintf("virtualnet=%s:%s default", netName, iface), "nat")
				}
			}
		}
	}

	forbidRoot := engine.FjordRootFromEnv()
	var fstabArgs []string
	seenDst := map[string]bool{}
	for _, m := range spec.Mounts {
		if strings.TrimSpace(m) == "" {
			continue
		}
		src, dst, ro, selinux, merr := engine.ValidateJailMountWithOptions(m, forbidRoot)
		if merr != nil {
			removeEpairDHCPHelper(spec.Name)
			fmt.Fprintf(out, "[error] %v\n", merr)
			return merr
		}
		if selinux != "" {
			err := fmt.Errorf("%w: SELinux mount option %q is not supported on FreeBSD AppJail", engine.ErrInvalidInput, selinux)
			removeEpairDHCPHelper(spec.Name)
			fmt.Fprintf(out, "[error] %v\n", err)
			return err
		}
		if seenDst[dst] {
			err := fmt.Errorf("%w: duplicate mount destination %q", engine.ErrInvalidInput, dst)
			removeEpairDHCPHelper(spec.Name)
			fmt.Fprintf(out, "[error] %v\n", err)
			return err
		}
		seenDst[dst] = true
		mode := "rw"
		if ro {
			mode = "ro"
		}
		fstabArgs = append(fstabArgs, fmt.Sprintf("fstab=%s %s nullfs %s", src, dst, mode))
	}

	cleanAllow, aerr := engine.ValidateAllowFlags(spec.Allow)
	if aerr != nil {
		removeEpairDHCPHelper(spec.Name)
		fmt.Fprintf(out, "[error] %v\n", aerr)
		return aerr
	}

	createOnly := spec.NoStart && len(spec.Packages) == 0 && !isLinux && epairDNS == ""
	args := []string{"quick", spec.Name}
	if !createOnly {
		args = append(args, "start")
	}
	needTemplate := isOCI || len(cleanAllow) > 0 || prestartHook != "" || poststartHook != ""
	if needTemplate {
		tplPath, err := writeJailTemplate(jailTemplateOpts{
			isOCI:      isOCI,
			isLinux:    isLinux,
			vnetBridge: linuxVnetBridge,
			allow:      cleanAllow,
			prestart:   prestartHook,
			poststart:  poststartHook,
		})
		if err != nil {
			removeEpairDHCPHelper(spec.Name)
			return fmt.Errorf("create appjail template: %w", err)
		}
		defer os.Remove(tplPath)
		args = append(args, "template="+tplPath)
	}
	if isOCI {
		args = append(args, "from="+spec.Release)
		if isLinux {
			args = append(args,
				"container=args:--os=linux",
				"nomount_devfs",
				"linuxfs",
				"device=include $devfsrules_hide_all",
				"device=include $devfsrules_unhide_basic",
				"device=include $devfsrules_unhide_login",
				"device=path shm unhide",
				"device=path shm/* unhide",
			)
		} else {
			args = append(args, "container=boot")
		}
	} else {
		jailType := spec.Type
		if jailType != "thick" {
			jailType = "thin"
		}
		args = append(args, "type="+jailType)
		if spec.Release != "" {
			args = append(args, "osversion="+spec.Release)
		}
	}
	args = append(args, netArgs...)
	args = append(args, fstabArgs...)

	fmt.Fprintf(out, "$ appjail %s\n", strings.Join(args, " "))
	cmd := exec.CommandContext(ctx, "appjail", args...)
	cmd.Stdout = out
	cmd.Stderr = out
	if err := cmd.Run(); err != nil {
		removeEpairDHCPHelper(spec.Name)
		fmt.Fprintf(out, "[error] appjail quick failed: %v\n", err)
		return err
	}

	if createOnly {
		engine.InvalidateJailStorage(spec.Name)
		fmt.Fprintf(out, "[fjord] persistent jail %s created (stopped)\n", spec.Name)
		return nil
	}

	if _, up := jailRunning(ctx, spec.Name, nil, false); !up {
		removeEpairDHCPHelper(spec.Name)
		err := fmt.Errorf("jail %s did not stay running after creation", spec.Name)
		fmt.Fprintf(out, "[error] %v\n", err)
		return err
	}

	if cleanDNS := cleanDNSList(epairDNS); cleanDNS != "" {
		var nsLines strings.Builder
		for _, srv := range strings.Fields(cleanDNS) {
			nsLines.WriteString("nameserver " + srv + "\n")
		}
		if nsLines.Len() > 0 {
			_ = exec.CommandContext(ctx, "appjail", "cmd", "jexec", spec.Name, "/bin/sh", "-c",
				"printf '%s' \"$1\" > /etc/resolv.conf", "sh", nsLines.String()).Run()
		}
	}
	if isLinux {
		_ = exec.CommandContext(ctx, "appjail", "oci", "set-user", spec.Name, "0:0").Run()
		_ = b.runGuest(ctx, spec.Name, out, "provision", "--linuxulator")
	} else if isOCI {
		_ = b.runGuest(ctx, spec.Name, out, "provision")
	}
	if len(spec.Packages) > 0 {
		if err := b.InstallPackages(ctx, spec.Name, spec.Packages, out); err != nil {
			fmt.Fprintf(out, "[warn] initial package install failed: %v\n", err)
		}
	}
	if spec.NoStart {
		stopCmd := exec.CommandContext(ctx, "appjail", "stop", spec.Name)
		stopCmd.Stdout = out
		stopCmd.Stderr = out
		if err := stopCmd.Run(); err != nil {
			fmt.Fprintf(out, "[error] appjail stop failed: %v\n", err)
			return err
		}
		engine.InvalidateJailStorage(spec.Name)
		fmt.Fprintf(out, "[fjord] persistent jail %s created and stopped\n", spec.Name)
		return nil
	}
	engine.InvalidateJailStorage(spec.Name)
	fmt.Fprintf(out, "[fjord] persistent jail %s is running\n", spec.Name)
	return nil
}

// DestroyJail stops and permanently destroys a persistent jail (called on stack Delete).
func (b *Backend) DestroyJail(ctx context.Context, name string, out io.Writer) error {
	defer engine.InvalidateJailStorage(name)
	_ = exec.CommandContext(ctx, "appjail", "stop", name).Run()
	fmt.Fprintf(out, "$ appjail jail destroy -Rf %s\n", name)
	cmd := exec.CommandContext(ctx, "appjail", "jail", "destroy", "-Rf", name)
	cmd.Stdout = out
	cmd.Stderr = out
	err := cmd.Run()
	_ = exec.CommandContext(ctx, "buildah", "rm", "appjail-"+name).Run()
	removeEpairDHCPHelper(name)
	removeJailLogs(name)
	return err
}

func appjailGuestCmd(ctx context.Context, name, subcmd string, args ...string) *exec.Cmd {
	execArgs := append([]string{"cmd", "jexec", name}, guest.ExecArgs(subcmd, args...)...)
	cmd := exec.CommandContext(ctx, "appjail", execArgs...)
	cmd.Stdin = strings.NewReader(guest.Script)
	return cmd
}

func (b *Backend) runGuest(ctx context.Context, name string, out io.Writer, subcmd string, args ...string) error {
	cmd := appjailGuestCmd(ctx, name, subcmd, args...)
	cmd.Stdout = out
	cmd.Stderr = out
	return cmd.Run()
}

// ListPackages returns installed packages inside the jail via the embedded guest helper.
func (b *Backend) ListPackages(ctx context.Context, name string) ([]engine.JailPackage, error) {
	out, err := appjailGuestCmd(ctx, name, "pkg-list").Output()
	if err != nil {
		return nil, err
	}
	return parsePackageLines(string(out)), nil
}

// InstallPackages installs packages inside the running jail using its native package manager.
func (b *Backend) InstallPackages(ctx context.Context, name string, pkgs []string, out io.Writer) error {
	if len(pkgs) == 0 {
		return nil
	}
	defer engine.InvalidateJailStorage(name)
	return b.runGuest(ctx, name, out, "pkg-install", pkgs...)
}

// RemovePackage removes a package from the running jail using its native package manager.
func (b *Backend) RemovePackage(ctx context.Context, name, pkg string, out io.Writer) error {
	defer engine.InvalidateJailStorage(name)
	return b.runGuest(ctx, name, out, "pkg-remove", pkg)
}

// ListServices lists service daemons inside the running jail via the embedded guest helper.
func (b *Backend) ListServices(ctx context.Context, name string) ([]engine.JailService, error) {
	out, err := appjailGuestCmd(ctx, name, "svc-list").Output()
	if err != nil {
		return nil, err
	}
	return parseServiceLines(string(out)), nil
}

// ControlService runs start|stop|restart on a service inside the jail.
func (b *Backend) ControlService(ctx context.Context, name, service, action string, out io.Writer) error {
	switch action {
	case "start", "stop", "restart":
	default:
		return fmt.Errorf("unsupported service action %q", action)
	}
	return b.runGuest(ctx, name, out, "svc-control", service, action)
}

// SetServiceEnabled toggles boot autostart for a service inside the jail.
func (b *Backend) SetServiceEnabled(ctx context.Context, name, service string, enabled bool) error {
	val := "NO"
	if enabled {
		val = "YES"
	}
	out, err := appjailGuestCmd(ctx, name, "svc-enable", service, val).CombinedOutput()
	if err != nil {
		return fmt.Errorf("%w: %s", err, strings.TrimSpace(string(out)))
	}
	return nil
}

// stripAppJailTemplateNetworking removes vnet/ip4/network/nat/expose-hook
// lines from an existing AppJail template.conf while preserving base lifecycle
// parameters (persist, allow.*, mount.devfs, devfs_ruleset, exec.start,
// exec.stop, etc.).
func stripAppJailTemplateNetworking(raw string) []string {
	var kept []string
	for _, line := range strings.Split(raw, "\n") {
		trimmed := strings.TrimSpace(line)
		if trimmed == "" {
			continue
		}
		key := trimmed
		if idx := strings.IndexAny(trimmed, ":+="); idx >= 0 {
			key = strings.TrimSpace(trimmed[:idx])
		}
		switch key {
		case "vnet", "vnet.interface", "ip4", "ip4.addr", "ip6", "ip6.addr", "interface":
			continue
		case "exec.prestart", "exec.poststart", "exec.poststop":
			if strings.Contains(trimmed, "appjail network ") ||
				strings.Contains(trimmed, "appjail nat ") ||
				strings.Contains(trimmed, "appjail expose ") ||
				strings.Contains(trimmed, "appjail-net/") ||
				strings.Contains(trimmed, "/sbin/ifconfig ") ||
				strings.Contains(trimmed, "/sbin/route ") {
				continue
			}
		}
		kept = append(kept, line)
	}
	return kept
}

// replaceAppJailTemplateAllow replaces all allow.* directives in a parsed
// AppJail template with the desired allowFlags from Compose.
func replaceAppJailTemplateAllow(lines []string, allowFlags []string) []string {
	var filtered []string
	for _, line := range lines {
		trimmed := strings.TrimSpace(line)
		if trimmed == "" {
			continue
		}
		key := trimmed
		if idx := strings.IndexAny(trimmed, ":+="); idx >= 0 {
			key = strings.TrimSpace(trimmed[:idx])
		}
		if strings.HasPrefix(key, "allow.") {
			continue
		}
		filtered = append(filtered, line)
	}
	if len(allowFlags) == 0 {
		return filtered
	}
	out := make([]string, 0, len(filtered)+len(allowFlags))
	inserted := false
	for _, line := range filtered {
		out = append(out, line)
		if !inserted && strings.TrimSpace(line) == "persist" {
			out = append(out, allowFlags...)
			inserted = true
		}
	}
	if !inserted {
		out = append(append([]string(nil), allowFlags...), out...)
	}
	return out
}

type savedHelperFile struct {
	data []byte
	mode os.FileMode
}

func snapshotEpairDHCPHelpers(jailName string) map[string]savedHelperFile {
	if jailName == "" || strings.ContainsAny(jailName, "/\\*?[]") || strings.Contains(jailName, "..") {
		return nil
	}
	helperDir := filepath.Clean(appjailNetHelperDir())
	candidates := []string{
		filepath.Join(helperDir, jailName+".sh"),
		filepath.Join(helperDir, jailName+".lease"),
	}
	if matches, err := filepath.Glob(filepath.Join(helperDir, jailName+"-*.*")); err == nil {
		for _, m := range matches {
			if strings.HasSuffix(m, ".sh") || strings.HasSuffix(m, ".lease") {
				if rel, rerr := filepath.Rel(helperDir, m); rerr == nil && !strings.HasPrefix(rel, "..") && !filepath.IsAbs(rel) {
					candidates = append(candidates, m)
				}
			}
		}
	}
	saved := map[string]savedHelperFile{}
	for _, p := range candidates {
		fi, err := os.Stat(p)
		if err != nil || fi.IsDir() {
			continue
		}
		data, err := os.ReadFile(p)
		if err != nil {
			continue
		}
		saved[p] = savedHelperFile{data: data, mode: fi.Mode().Perm()}
	}
	return saved
}

func restoreEpairDHCPHelpers(jailName string, saved map[string]savedHelperFile) {
	removeEpairDHCPHelper(jailName)
	if len(saved) == 0 {
		return
	}
	_ = os.MkdirAll(appjailNetHelperDir(), 0o755)
	for p, f := range saved {
		mode := f.mode
		if mode == 0 {
			mode = 0o600
		}
		_ = stack.WriteFileAtomic(p, f.data, mode)
	}
}

type stagedDHCPHelper struct {
	scriptPath   string
	leasePath    string
	scriptStaged string
	leaseStaged  string
}

func stageEpairDHCPHelper(jailName, bridge, iface, mac string, initial bridgeLease, setDefaultGW bool) (stagedDHCPHelper, error) {
	helperDir := appjailNetHelperDir()
	if err := os.MkdirAll(helperDir, 0o755); err != nil {
		return stagedDHCPHelper{}, err
	}
	helperKey := jailName
	if iface != "" && iface != shortIface(jailName) {
		helperKey = jailName + "-" + iface
	}
	leaseFile := filepath.Join(helperDir, helperKey+".lease")
	scriptFile := filepath.Join(helperDir, helperKey+".sh")
	leaseStaged := leaseFile + ".staged"
	scriptStaged := scriptFile + ".staged"

	leaseBody := fmt.Sprintf("IP=%s\nMASK=%s\nGW=%s\nDNS=%s\nTS=%d\n",
		initial.IP, initial.Mask, initial.Gateway, initial.DNS, time.Now().Unix())
	if err := os.WriteFile(leaseStaged, []byte(leaseBody), 0o600); err != nil {
		return stagedDHCPHelper{}, err
	}
	helper := buildEpairDHCPHelperScript(jailName, bridge, "sb_"+iface, mac, leaseFile, setDefaultGW)
	if err := os.WriteFile(scriptStaged, []byte(helper), 0o755); err != nil {
		_ = os.Remove(leaseStaged)
		return stagedDHCPHelper{}, err
	}
	return stagedDHCPHelper{
		scriptPath:   scriptFile,
		leasePath:    leaseFile,
		scriptStaged: scriptStaged,
		leaseStaged:  leaseStaged,
	}, nil
}

func cleanupStagedHelpers(staged []stagedDHCPHelper) {
	for _, st := range staged {
		_ = os.Remove(st.scriptStaged)
		_ = os.Remove(st.leaseStaged)
	}
}

// ApplyJailConfig applies compose.yaml network, port, allow.*, and fstab
// storage mount changes to a persistent AppJail jail in place without touching
// its rootfs.
func (b *Backend) ApplyJailConfig(ctx context.Context, s *stack.Stack, out io.Writer) error {
	return b.applyJailConfig(ctx, s, out, false)
}

func (b *Backend) applyJailConfig(ctx context.Context, s *stack.Stack, out io.Writer, forceStart bool) error {
	defer engine.InvalidateJailStorage(s.Name)

	name := s.Name
	svcs := compose.ParseServices(s.Compose, s.EnvMap())
	if len(svcs) == 0 {
		return fmt.Errorf("no service found in compose")
	}
	svc := svcs[0]
	atts := compose.AttachedNetworks(s.Compose)
	mode := compose.NetworkMode(s.Compose)
	if mode == compose.Host || mode == compose.None {
		return fmt.Errorf("switching an AppJail jail to %q network mode requires recreating the jail", mode)
	}

	wantAllowFlags, aerr := engine.ComposeAllowFlags(svc.Annotations)
	if aerr != nil {
		return aerr
	}

	forbidRoot := engine.FjordRootFromEnv()
	type cleanVol struct {
		src  string
		dst  string
		opts string
	}
	var vols []cleanVol
	seenDst := map[string]bool{}
	for _, v := range svc.Volumes {
		if strings.TrimSpace(v.Dest) == "" || (strings.TrimSpace(v.Source) == "" && strings.TrimSpace(v.Name) == "") {
			continue
		}
		if strings.TrimSpace(v.Source) == "" || !strings.HasPrefix(strings.TrimSpace(v.Source), "/") {
			volName := strings.TrimSpace(v.Name)
			if volName == "" {
				volName = strings.TrimSpace(v.Source)
			}
			return fmt.Errorf("named volumes (%s) are not supported on AppJail jails; mount a host folder instead", volName)
		}
		optRO, oerr := directorMountOptions(v.Options)
		if oerr != nil {
			return fmt.Errorf("%w: %v", engine.ErrInvalidInput, oerr)
		}
		src, dst, ro, verr := engine.ValidateJailMount(v.Source+":"+v.Dest, forbidRoot)
		if verr != nil {
			return verr
		}
		if seenDst[dst] {
			return fmt.Errorf("%w: duplicate mount destination %q", engine.ErrInvalidInput, dst)
		}
		seenDst[dst] = true
		opts := "rw"
		if v.ReadOnly || ro || optRO {
			opts = "ro"
		}
		vols = append(vols, cleanVol{src: src, dst: dst, opts: opts})
	}

	for _, a := range atts {
		netName := strings.TrimSpace(a.Network)
		if netName != "" && netName != compose.Bridge && !validAppJailNetRe.MatchString(netName) {
			return fmt.Errorf("%w: invalid network name %q", engine.ErrInvalidInput, netName)
		}
		if rawIP := strings.TrimSpace(a.IP); rawIP != "" {
			addr, _, ierr := engine.ValidateJailIP(rawIP)
			if ierr != nil || !addr.Is4() {
				return fmt.Errorf("%w: invalid IPv4 address %q", engine.ErrInvalidInput, rawIP)
			}
		}
		if rawMAC := strings.TrimSpace(a.MAC); rawMAC != "" {
			hw, merr := net.ParseMAC(rawMAC)
			if merr != nil || len(hw) != 6 || hw[0]&1 != 0 {
				return fmt.Errorf("%w: invalid unicast MAC address %q", engine.ErrInvalidInput, rawMAC)
			}
		}
	}

	pathOut, err := exec.CommandContext(ctx, "appjail", "jail", "get", "-I", "--", name, "path").Output()
	if err != nil || strings.TrimSpace(string(pathOut)) == "" {
		return fmt.Errorf("locate AppJail jail %s: %w", name, err)
	}
	jailRoot := filepath.Clean(strings.TrimSpace(string(pathOut)))
	confDir := filepath.Join(filepath.Dir(jailRoot), "conf")
	tplPath := filepath.Join(confDir, "template.conf")

	rawTplBytes, err := os.ReadFile(tplPath)
	if err != nil {
		return fmt.Errorf("read %s: %w", tplPath, err)
	}
	isLinux := strings.Contains(string(rawTplBytes), "linuxfs") ||
		strings.HasPrefix(strings.ToLower(strings.TrimSpace(svc.Platform)), "linux")
	baseLines := replaceAppJailTemplateAllow(stripAppJailTemplateNetworking(string(rawTplBytes)), wantAllowFlags)

	desiredAtts := atts
	if len(desiredAtts) == 0 {
		desiredAtts = []compose.Attachment{{Network: compose.Bridge}}
	}

	anyEpair := false
	for _, a := range desiredAtts {
		target := strings.TrimSpace(a.Network)
		if target != "" && target != compose.Bridge {
			if _, ok := epairNetForFn(target); ok {
				anyEpair = true
				break
			}
		}
	}
	usesVnet := !isLinux || anyEpair

	var netLines []string
	hasPre := false
	hasPost := false
	hasStop := false
	hasVnetIface := false
	hasIP4Addr := false
	for _, l := range baseLines {
		t := strings.TrimSpace(l)
		if strings.HasPrefix(t, "exec.prestart") {
			hasPre = true
		}
		if strings.HasPrefix(t, "exec.poststart") {
			hasPost = true
		}
		if strings.HasPrefix(t, "exec.poststop") {
			hasStop = true
		}
		if strings.HasPrefix(t, "vnet.interface") {
			hasVnetIface = true
		}
		if strings.HasPrefix(t, "ip4.addr") {
			hasIP4Addr = true
		}
	}
	addLine := func(key, val string, seen *bool) {
		op := ":"
		if *seen {
			op = "+:"
		}
		*seen = true
		netLines = append(netLines, fmt.Sprintf("%s%s %s", key, op, val))
	}
	addHook := func(key, cmdStr string, seen *bool) {
		addLine(key, fmt.Sprintf("%q", cmdStr), seen)
	}

	// Stage all DHCP leases, helper files, and virtualnet IP reservations
	// BEFORE stopping the jail or deleting previous helpers/fstab/template.conf.
	var stagedHelpers []stagedDHCPHelper
	var virtualnets []string
	seenVnet := map[string]bool{}
	stageFail := func(err error) error {
		cleanupStagedHelpers(stagedHelpers)
		return err
	}

	for idx, a := range desiredAtts {
		target := strings.TrimSpace(a.Network)
		if target == "" || target == compose.Bridge {
			target = ensureDefaultVirtualnet(ctx)
			if target == "" {
				return stageFail(fmt.Errorf("no default AppJail virtual network available"))
			}
		}
		iface := shortIndexedIface(name, idx)
		if hn, isEpair := epairNetForFn(target); isEpair {
			mac := jailEpairMAC(hn.Bridge, name)
			if idx > 0 {
				mac = jailEpairMAC(hn.Bridge, fmt.Sprintf("%s-%d", name, idx))
			}
			if rawMAC := strings.TrimSpace(a.MAC); rawMAC != "" {
				if hw, merr := net.ParseMAC(rawMAC); merr == nil && len(hw) == 6 {
					mac = strings.ToLower(hw.String())
				}
			}
			addHook("vnet.interface", "sb_"+iface, &hasVnetIface)
			addHook("exec.prestart", fmt.Sprintf("appjail network attach -b %s epair:%s", hn.Bridge, iface), &hasPre)
			addHook("exec.poststop", fmt.Sprintf("appjail network detach -b %s -id epair:%s", hn.Bridge, iface), &hasStop)

			if rawIP := strings.TrimSpace(a.IP); rawIP != "" {
				cidr := rawIP
				if !strings.Contains(cidr, "/") {
					prefix := "24"
					if _, p, has := strings.Cut(hn.Subnet, "/"); has && p != "" {
						prefix = p
					}
					cidr += "/" + prefix
				}
				gw := ""
				if idx == 0 {
					gw = hn.Gateway
				}
				psHook, perr := buildStaticEpairPoststart(name, iface, mac, cidr, gw)
				if perr != nil {
					return stageFail(perr)
				}
				addHook("exec.poststart", psHook, &hasPost)
			} else {
				lease, lerr := acquireBridgeLeaseFn(ctx, hn.Bridge, mac, name, out)
				if lerr != nil {
					return stageFail(lerr)
				}
				sh, herr := stageEpairDHCPHelper(name, hn.Bridge, iface, mac, lease, idx == 0)
				if herr != nil {
					return stageFail(herr)
				}
				stagedHelpers = append(stagedHelpers, sh)
				addHook("exec.prestart", sh.scriptPath+" prestart", &hasPre)
				addHook("exec.poststart", sh.scriptPath+" poststart", &hasPost)
			}
			continue
		}

		// AppJail virtualnet attachment.
		reqAddr := "forceauto"
		if rawIP := strings.TrimSpace(a.IP); rawIP != "" {
			addr, _, _ := engine.ValidateJailIP(rawIP)
			reqAddr = addr.String()
		}
		resOut, rerr := exec.CommandContext(ctx, "appjail", "network", "reserve", "-j", name, "-n", target, "-a", reqAddr).CombinedOutput()
		if rerr != nil {
			return stageFail(fmt.Errorf("reserve address on %s: %s", target, strings.TrimSpace(string(resOut))))
		}
		reservedIP := strings.TrimSpace(string(resOut))
		if !seenVnet[target] {
			seenVnet[target] = true
			virtualnets = append(virtualnets, target)
		}
		if !usesVnet {
			cidrOut, cerr := exec.CommandContext(ctx, "appjail", "network", "get", "-I", "--", target, "cidr").Output()
			cidr := strings.TrimSpace(string(cidrOut))
			if cerr != nil || cidr == "" {
				cidr = "24"
			}
			addHook("exec.prestart", fmt.Sprintf("/sbin/ifconfig %s >/dev/null 2>&1 || (appjail network plug -e fjordinit -n %s && appjail network unplug %s fjordinit)", target, target, target), &hasPre)
			addLine("ip4.addr", fmt.Sprintf("%s|%s/%s", target, reservedIP, cidr), &hasIP4Addr)
		} else {
			addHook("vnet.interface", "eb_"+iface, &hasVnetIface)
			addHook("exec.prestart", fmt.Sprintf("appjail network plug -e %s -n %s", iface, target), &hasPre)
			defFlag := ""
			if idx == 0 {
				defFlag = "-d "
			}
			addHook("exec.poststart", fmt.Sprintf("appjail network assign %s-e %s -j %s -n %s", defFlag, iface, name, target), &hasPost)
			addHook("exec.poststop", fmt.Sprintf("appjail network unplug %s %s", target, iface), &hasStop)
		}
	}

	var validPorts []compose.PortMap
	for _, p := range svc.Ports {
		if p.Host > 0 && p.Container > 0 {
			validPorts = append(validPorts, p)
		}
	}
	if len(virtualnets) > 0 {
		addHook("exec.prestart", `appjail nat on jail "${name}"`, &hasPre)
		addHook("exec.poststop", `appjail nat off jail "${name}"`, &hasStop)
		if len(validPorts) > 0 {
			addHook("exec.prestart", `appjail expose on "${name}"`, &hasPre)
			addHook("exec.poststop", `appjail expose off "${name}"`, &hasStop)
		}
	}

	var outLines []string
	outLines = append(outLines, baseLines...)
	if usesVnet {
		outLines = append(outLines, "vnet")
	}
	outLines = append(outLines, netLines...)
	newTpl := strings.Join(outLines, "\n") + "\n"

	// Snapshot previous helpers and nullfs fstab entries so any post-stop
	// failure restores the jail cleanly.
	prevHelpers := snapshotEpairDHCPHelpers(name)
	var prevFstab []cleanVol
	if fstabSnap, ferr := exec.CommandContext(ctx, "appjail", "fstab", "jail", name, "list", "-HIpt", "device", "mountpoint", "type", "options").Output(); ferr == nil {
		for _, line := range strings.Split(strings.TrimSpace(string(fstabSnap)), "\n") {
			f := strings.Fields(line)
			if len(f) >= 3 && f[2] == "nullfs" {
				opts := "rw"
				if len(f) >= 4 && f[3] != "" {
					opts = f[3]
				}
				prevFstab = append(prevFstab, cleanVol{src: f[0], dst: f[1], opts: opts})
			}
		}
	}

	_, wasRunning := jailRunning(ctx, name, nil, false)
	if wasRunning {
		fmt.Fprintf(out, "$ appjail stop %s\n", name)
		sc := exec.CommandContext(ctx, "appjail", "stop", name)
		sc.Stdout = out
		sc.Stderr = out
		if err := sc.Run(); err != nil {
			cleanupStagedHelpers(stagedHelpers)
			return fmt.Errorf("stop jail: %w", err)
		}
	}

	fstabChanged := false
	rollback := func() {
		cleanupStagedHelpers(stagedHelpers)
		_ = stack.WriteFileAtomic(tplPath, rawTplBytes, 0o644)
		restoreEpairDHCPHelpers(name, prevHelpers)
		if fstabChanged {
			if fstabOut, lerr := exec.CommandContext(context.Background(), "appjail", "fstab", "jail", name, "list", "-HIpt", "nro", "type").Output(); lerr == nil {
				var nros []string
				for _, line := range strings.Split(strings.TrimSpace(string(fstabOut)), "\n") {
					f := strings.Fields(line)
					if len(f) >= 2 && f[1] == "nullfs" {
						nros = append(nros, f[0])
					}
				}
				for i := len(nros) - 1; i >= 0; i-- {
					_ = exec.CommandContext(context.Background(), "appjail", "fstab", "jail", name, "remove", "-n", nros[i]).Run()
				}
			}
			for _, pv := range prevFstab {
				_ = exec.CommandContext(context.Background(), "appjail", "fstab", "jail", name, "set", "-d", pv.src, "-m", pv.dst, "-t", "nullfs", "-o", pv.opts).Run()
			}
			_ = exec.CommandContext(context.Background(), "appjail", "fstab", "jail", name, "compile").Run()
		}
		if wasRunning {
			_ = exec.CommandContext(context.Background(), "appjail", "start", name).Run()
		}
	}

	dsts := make([]string, 0, len(vols))
	for _, v := range vols {
		dsts = append(dsts, v.dst)
	}
	if err := ensureSafeJailMountTargets(jailRoot, dsts); err != nil {
		rollback()
		return err
	}

	// Remove all existing nullfs entries first so `fstab set` never appends duplicate NRO rows.
	fstabChanged = true
	if fstabOut, lerr := exec.CommandContext(ctx, "appjail", "fstab", "jail", name, "list", "-HIpt", "nro", "type").Output(); lerr == nil {
		var nros []string
		for _, line := range strings.Split(strings.TrimSpace(string(fstabOut)), "\n") {
			f := strings.Fields(line)
			if len(f) >= 2 && f[1] == "nullfs" {
				nros = append(nros, f[0])
			}
		}
		// Remove in reverse order so NRO indices stay stable if renumbered.
		for i := len(nros) - 1; i >= 0; i-- {
			_ = exec.CommandContext(ctx, "appjail", "fstab", "jail", name, "remove", "-n", nros[i]).Run()
		}
	}
	for _, v := range vols {
		fArgs := []string{"fstab", "jail", name, "set", "-d", v.src, "-m", v.dst, "-t", "nullfs", "-o", v.opts}
		fmt.Fprintf(out, "$ appjail %s\n", strings.Join(fArgs, " "))
		fc := exec.CommandContext(ctx, "appjail", fArgs...)
		fc.Stdout = out
		fc.Stderr = out
		if err := fc.Run(); err != nil {
			rollback()
			return fmt.Errorf("fstab %s -> %s: %w", v.src, v.dst, err)
		}
	}
	cc := exec.CommandContext(ctx, "appjail", "fstab", "jail", name, "compile")
	cc.Stdout = out
	cc.Stderr = out
	if err := cc.Run(); err != nil {
		rollback()
		return fmt.Errorf("compile fstab: %w", err)
	}

	// Reconcile AppJail NAT rules for virtualnet attachments.
	if natOut, nerr := exec.CommandContext(ctx, "appjail", "nat", "list", "jail", "-HIpt", name, "network").Output(); nerr == nil {
		for _, line := range strings.Split(strings.TrimSpace(string(natOut)), "\n") {
			if oldNet := strings.TrimSpace(line); oldNet != "" {
				_ = exec.CommandContext(ctx, "appjail", "nat", "remove", "jail", "-n", oldNet, "--", name).Run()
			}
		}
	}
	for _, vn := range virtualnets {
		nArgs := []string{"nat", "add", "jail", "-n", vn, "--", name}
		fmt.Fprintf(out, "$ appjail %s\n", strings.Join(nArgs, " "))
		nc := exec.CommandContext(ctx, "appjail", nArgs...)
		nc.Stdout = out
		nc.Stderr = out
		if err := nc.Run(); err != nil {
			rollback()
			return fmt.Errorf("configure nat on %s: %w", vn, err)
		}
	}

	// Reconcile AppJail expose rules from svc.Ports.
	_ = exec.CommandContext(ctx, "appjail", "expose", "remove", "all", name).Run()
	if len(virtualnets) > 0 && len(validPorts) > 0 {
		exposeNet := virtualnets[0]
		for _, p := range validPorts {
			protoFlag := "-t"
			if strings.EqualFold(strings.TrimSpace(p.Proto), "udp") {
				protoFlag = "-u"
			}
			eArgs := []string{"expose", "set", "-k", exposeNet, "-p", fmt.Sprintf("%d:%d", p.Host, p.Container), protoFlag, "--", name}
			fmt.Fprintf(out, "$ appjail %s\n", strings.Join(eArgs, " "))
			ec := exec.CommandContext(ctx, "appjail", eArgs...)
			ec.Stdout = out
			ec.Stderr = out
			if err := ec.Run(); err != nil {
				rollback()
				return fmt.Errorf("expose port %d:%d: %w", p.Host, p.Container, err)
			}
		}
	}

	// Atomically promote staged DHCP helpers and write template.conf.
	removeEpairDHCPHelper(name)
	for _, sh := range stagedHelpers {
		if err := os.Rename(sh.leaseStaged, sh.leasePath); err != nil {
			rollback()
			return fmt.Errorf("install DHCP lease %s: %w", sh.leasePath, err)
		}
		if err := os.Rename(sh.scriptStaged, sh.scriptPath); err != nil {
			rollback()
			return fmt.Errorf("install DHCP helper %s: %w", sh.scriptPath, err)
		}
	}
	if err := stack.WriteFileAtomic(tplPath, []byte(newTpl), 0o644); err != nil {
		rollback()
		return fmt.Errorf("update %s: %w", tplPath, err)
	}

	if forceStart || wasRunning || !s.LeftStopped() {
		fmt.Fprintf(out, "$ appjail start %s\n", name)
		st := exec.CommandContext(ctx, "appjail", "start", name)
		st.Stdout = out
		st.Stderr = out
		if err := st.Run(); err != nil {
			rollback()
			return fmt.Errorf("start jail: %w", err)
		}
	}
	return nil
}

func needsAppJailTemplateRepair(raw string) bool {
	vnetIfaces := 0
	ip4Addrs := 0
	for _, line := range strings.Split(raw, "\n") {
		t := strings.TrimSpace(line)
		if t == "" || strings.HasPrefix(t, "#") {
			continue
		}
		if idx := strings.IndexAny(t, ":+="); idx > 0 {
			key := strings.TrimSpace(t[:idx])
			rest := t[idx:]
			if strings.HasPrefix(rest, "+=") {
				return true
			}
			if strings.HasPrefix(rest, ":") {
				switch key {
				case "vnet.interface":
					vnetIfaces++
					if vnetIfaces > 1 {
						return true
					}
				case "ip4.addr":
					ip4Addrs++
					if ip4Addrs > 1 {
						return true
					}
				}
			}
		}
	}
	return false
}

func (b *Backend) persistentStart(ctx context.Context, s *stack.Stack) io.ReadCloser {
	name := s.Name
	engine.InvalidateJailStorage(name)
	if pathOut, err := exec.CommandContext(ctx, "appjail", "jail", "get", "-I", "--", name, "path").Output(); err == nil {
		if jailRoot := strings.TrimSpace(string(pathOut)); jailRoot != "" {
			tplPath := filepath.Join(filepath.Dir(filepath.Clean(jailRoot)), "conf", "template.conf")
			if raw, rerr := os.ReadFile(tplPath); rerr == nil && needsAppJailTemplateRepair(string(raw)) {
				pr, pw := io.Pipe()
				go func() {
					defer pw.Close()
					if err := b.applyJailConfig(ctx, s, pw, true); err != nil {
						fmt.Fprintf(pw, "[error] %v\n", err)
					}
				}()
				return pr
			}
			if verr := validateExistingJailFstabTargets(ctx, name, jailRoot); verr != nil {
				return streamErrorLine(verr)
			}
		}
	}
	return streamAppJailCmd(ctx, "start", name)
}

func persistentStop(ctx context.Context, name string) io.ReadCloser {
	engine.InvalidateJailStorage(name)
	return streamAppJailCmd(ctx, "stop", name)
}

func persistentRestart(ctx context.Context, name string) io.ReadCloser {
	engine.InvalidateJailStorage(name)
	if pathOut, err := exec.CommandContext(ctx, "appjail", "jail", "get", "-I", "--", name, "path").Output(); err == nil {
		if jailRoot := strings.TrimSpace(string(pathOut)); jailRoot != "" {
			if verr := validateExistingJailFstabTargets(ctx, name, jailRoot); verr != nil {
				return streamErrorLine(verr)
			}
		}
	}
	return streamAppJailCmd(ctx, "restart", name)
}

func streamErrorLine(err error) io.ReadCloser {
	pr, pw := io.Pipe()
	go func() {
		defer pw.Close()
		fmt.Fprintf(pw, "[error] %v\n", err)
	}()
	return pr
}

func persistentUpgrade(ctx context.Context, name string) io.ReadCloser {
	pr, pw := io.Pipe()
	go func() {
		defer pw.Close()
		defer engine.InvalidateJailStorage(name)
		fmt.Fprintf(pw, "Upgrading packages in %s...\n", name)
		cmd := appjailGuestCmd(ctx, name, "pkg-upgrade")
		cmd.Stdout = pw
		cmd.Stderr = pw
		if err := cmd.Run(); err != nil {
			fmt.Fprintf(pw, "[error] package upgrade failed: %v\n", err)
		}
	}()
	return pr
}

func streamAppJailCmd(ctx context.Context, args ...string) io.ReadCloser {
	pr, pw := io.Pipe()
	go func() {
		defer pw.Close()
		fmt.Fprintf(pw, "$ appjail %s\n", strings.Join(args, " "))
		cmd := exec.CommandContext(ctx, "appjail", args...)
		cmd.Stdout = pw
		cmd.Stderr = pw
		if err := cmd.Run(); err != nil {
			fmt.Fprintf(pw, "[error] appjail %s failed: %v\n", args[0], err)
		}
	}()
	return pr
}

func persistentStatus(ctx context.Context, s *stack.Stack) engine.StackStatus {
	name := s.Name
	jid, up := jailRunning(ctx, name, nil, false)
	state := "stopped"
	if up {
		state = "running"
	}
	addr := ""
	var addrs map[string]string
	var ports []engine.Port
	if up {
		svcs := compose.ParseServices(s.Compose, s.EnvMap())
		if len(svcs) > 0 {
			for _, p := range svcs[0].Ports {
				if p.Host > 0 && p.Container > 0 {
					ports = append(ports, engine.Port{
						HostIP:        p.IP,
						HostPort:      p.Host,
						ContainerPort: p.Container,
						Protocol:      p.Proto,
					})
				}
			}
		}
		if out, err := exec.CommandContext(ctx, "appjail", "jail", "get", "-I", "--", name, "network_ip4").Output(); err == nil {
			addr = strings.TrimSpace(string(out))
			if idx := strings.IndexByte(addr, ','); idx >= 0 {
				addr = strings.TrimSpace(addr[:idx])
			}
			if addr == "-" {
				addr = ""
			}
		}
		var byIface map[string]string
		var allIPs []string
		if out, err := exec.CommandContext(ctx, "/sbin/ifconfig", "-j", name).Output(); err == nil {
			first, m, list := parseIfconfigIPv4ByIface(string(out))
			if addr == "" {
				addr = first
			}
			byIface, allIPs = m, list
		} else if out, err := exec.CommandContext(ctx, "jexec", name, "ifconfig").Output(); err == nil {
			first, m, list := parseIfconfigIPv4ByIface(string(out))
			if addr == "" {
				addr = first
			}
			byIface, allIPs = m, list
		}
		atts := compose.AttachedNetworks(s.Compose)
		if len(atts) > 0 {
			isLinux := false
			for _, svc := range svcs {
				if strings.HasPrefix(strings.ToLower(strings.TrimSpace(svc.Platform)), "linux") {
					isLinux = true
					break
				}
			}
			named := PersistentAttachmentIfaces(name, isLinux, atts)
			addrs = map[string]string{}
			var nets []string
			subnets := map[string]string{}
			for _, a := range named {
				if a.Network == "" {
					continue
				}
				nets = append(nets, a.Network)
				if ip := byIface[a.Iface]; ip != "" && addrs[a.Network] == "" {
					addrs[a.Network] = ip
				}
			}
			if len(addrs) < len(nets) {
				if len(allIPs) == 0 {
					allIPs = hostnet.JailAddresses(ctx, name)
				}
				for _, n := range nets {
					if _, asked := subnets[n]; asked {
						continue
					}
					if sub := hostnet.DefinedSubnet(n); sub != "" {
						subnets[n] = sub
					} else {
						v, _ := Virtualnet(ctx, n)
						subnets[n] = v.Subnet
					}
				}
				hostnet.MatchAddresses(allIPs, nets, addrs, func(n string) string { return subnets[n] })
			}
			if addr == "" {
				for _, n := range nets {
					if ip := addrs[n]; ip != "" {
						addr = ip
						break
					}
				}
			}
			if len(addrs) == 0 {
				addrs = nil
			}
		}
	}
	return engine.StackStatus{
		State: state,
		Containers: []engine.ContainerStatus{
			{
				Name:      name,
				ID:        jid,
				Service:   name,
				State:     state,
				Address:   addr,
				Addresses: addrs,
				Ports:     ports,
			},
		},
	}
}

func parsePackageLines(raw string) []engine.JailPackage { return guest.ParsePackages(raw) }

func parseServiceLines(raw string) []engine.JailService { return guest.ParseServices(raw) }

func firstJailIPv4(ifconfigOut string) string {
	first, _, _ := parseIfconfigIPv4ByIface(ifconfigOut)
	return first
}

func parseIfconfigIPv4ByIface(ifconfigOut string) (first string, byIface map[string]string, all []string) {
	byIface = map[string]string{}
	curIface := ""
	for _, line := range strings.Split(ifconfigOut, "\n") {
		if line == "" {
			continue
		}
		if line[0] != ' ' && line[0] != '\t' {
			f := strings.Fields(line)
			if len(f) > 0 && strings.HasSuffix(f[0], ":") {
				curIface = strings.TrimSuffix(f[0], ":")
			}
			continue
		}
		f := strings.Fields(line)
		if len(f) >= 2 && f[0] == "inet" && f[1] != "127.0.0.1" && f[1] != "0.0.0.0" {
			ip := net.ParseIP(f[1])
			if ip == nil || ip.IsLoopback() || ip.To4() == nil {
				continue
			}
			ipStr := ip.To4().String()
			if first == "" {
				first = ipStr
			}
			all = append(all, ipStr)
			if curIface != "" && byIface[curIface] == "" {
				byIface[curIface] = ipStr
			}
		}
	}
	return first, byIface, all
}

// JailInterfaceNames reports the jail-side interface name AppJail assigns to
// each network attachment in order.
func (b *Backend) JailInterfaceNames(jailName string, isLinux bool, networks []string) []string {
	atts := make([]compose.Attachment, len(networks))
	for i, n := range networks {
		atts[i] = compose.Attachment{Network: n}
	}
	named := PersistentAttachmentIfaces(jailName, isLinux, atts)
	out := make([]string, len(named))
	for i, a := range named {
		out[i] = a.Iface
	}
	return out
}

// PersistentAttachmentIfaces populates Attachment.Iface with the real jail-side
// interface names AppJail assigns to a persistent jail (sb_<iface> on LAN epair
// bridges, eb_<iface> on VNET virtualnets, or the virtualnet bridge name for
// non-VNET Linuxulator jails).
func PersistentAttachmentIfaces(jailName string, isLinux bool, atts []compose.Attachment) []compose.Attachment {
	return persistentAttachmentIfacesWith(jailName, isLinux, atts, func(netName string) bool {
		_, ok := epairNetFor(netName)
		return ok
	})
}

func persistentAttachmentIfacesWith(jailName string, isLinux bool, atts []compose.Attachment, isEpair func(string) bool) []compose.Attachment {
	out := make([]compose.Attachment, len(atts))
	anyEpair := false
	for _, a := range atts {
		target := strings.TrimSpace(a.Network)
		if target != "" && target != compose.Bridge && isEpair(target) {
			anyEpair = true
			break
		}
	}
	usesVnet := !isLinux || anyEpair
	for idx, a := range atts {
		target := strings.TrimSpace(a.Network)
		iface := shortIndexedIface(jailName, idx)
		switch {
		case target != "" && target != compose.Bridge && isEpair(target):
			a.Iface = "sb_" + iface
		case usesVnet:
			a.Iface = "eb_" + iface
		case target != "" && target != compose.Bridge:
			a.Iface = target
		default:
			a.Iface = "lo0"
		}
		out[idx] = a
	}
	return out
}

func defaultVirtualnet(ctx context.Context) string {
	out, err := exec.CommandContext(ctx, "appjail", "network", "list", "-H").Output()
	if err != nil {
		return ""
	}
	for _, line := range strings.Split(string(out), "\n") {
		f := strings.Fields(line)
		if len(f) > 0 && f[0] != "" {
			return f[0]
		}
	}
	return ""
}

func epairNetFor(netName string) (hostnet.Network, bool) {
	for _, n := range hostnet.List() {
		if n.Name == netName && n.Type == "epair" && n.Bridge != "" {
			return n, true
		}
	}
	return hostnet.Network{}, false
}

func shortIface(name string) string {
	var b strings.Builder
	for _, r := range strings.ToLower(name) {
		if (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9') {
			b.WriteRune(r)
		}
	}
	s := b.String()
	if s == "" {
		s = "jail"
	}
	if s[0] >= '0' && s[0] <= '9' {
		s = "j" + s
	}
	if len(s) > 10 {
		s = s[:10]
	}
	return s
}

func shortIndexedIface(name string, idx int) string {
	base := shortIface(name)
	if idx <= 0 {
		return base
	}
	suffix := strconv.Itoa(idx)
	budget := 10 - len(suffix)
	if budget < 1 {
		budget = 1
	}
	if len(base) > budget {
		base = base[:budget]
	}
	return base + suffix
}

const jailStorageSizeBudget = 300 * time.Millisecond

// JailStorage reports the persistent jail's writable root filesystem (OCI ZFS
// or VFS container layer, dedicated ZFS jail dataset, or thin/thick jail folder)
// and how many bytes have been written to it.
func (b *Backend) JailStorage(ctx context.Context, name string) (*engine.JailStorage, error) {
	return engine.CachedJailStorage("appjail:"+name, func() (*engine.JailStorage, error) {
		out, err := exec.CommandContext(ctx, "appjail", "jail", "get", "-I", "--", name, "path", "is_container", "type").Output()
		if err != nil {
			return nil, err
		}
		fields := strings.Fields(string(out))
		if len(fields) == 0 || fields[0] == "" {
			return nil, fmt.Errorf("appjail jail %s has no path", name)
		}
		jailPath := filepath.Clean(fields[0])
		isContainer := len(fields) >= 2 && fields[1] == "1"
		jailType := ""
		if len(fields) >= 3 {
			jailType = fields[2]
		}
		if isContainer {
			ctrName := "appjail-" + name
			if co, err := exec.CommandContext(ctx, "appjail", "oci", "get-container-name", name).Output(); err == nil {
				if s := strings.TrimSpace(string(co)); s != "" {
					ctrName = s
				}
			}
			graphRoot, zfsFsName := containersStorageConfig()
			if st := resolveAppJailOCIStorage(ctx, jailPath, graphRoot, zfsFsName, ctrName, engine.ZFSUsage); st != nil {
				return st, nil
			}
			// Never fall through to resolveAppJailNativeStorage for an OCI jail:
			// the jail wrapper dataset only holds conf/ while the OCI rootfs
			// lives in containers/storage.
			return &engine.JailStorage{Driver: "oci", Path: jailPath}, nil
		}
		return resolveAppJailNativeStorage(ctx, jailPath, jailType, engine.ZFSUsage), nil
	})
}

func parseStorageConfText(raw string) (graphRoot, zfsFsName string) {
	section := ""
	for _, line := range strings.Split(raw, "\n") {
		line = strings.TrimSpace(line)
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		if strings.HasPrefix(line, "[") && strings.HasSuffix(line, "]") {
			section = strings.ToLower(strings.TrimSpace(line[1 : len(line)-1]))
			continue
		}
		k, val, ok := strings.Cut(line, "=")
		if !ok {
			continue
		}
		if idx := strings.Index(val, "#"); idx >= 0 {
			val = val[:idx]
		}
		k = strings.ToLower(strings.TrimSpace(k))
		val = strings.Trim(strings.TrimSpace(val), `"'`)
		if val == "" {
			continue
		}
		switch {
		case section == "storage" && k == "graphroot":
			graphRoot = filepath.Clean(val)
		case section == "storage.options.zfs" && k == "fsname":
			zfsFsName = strings.Trim(val, "/")
		}
	}
	return graphRoot, zfsFsName
}

func containersStorageConfig() (graphRoot, zfsFsName string) {
	for _, cfg := range []string{
		"/usr/local/etc/containers/storage.conf",
		"/etc/containers/storage.conf",
		"/usr/local/share/containers/storage.conf",
		"/usr/share/containers/storage.conf",
	} {
		data, err := os.ReadFile(cfg)
		if err != nil {
			continue
		}
		gr, fs := parseStorageConfText(string(data))
		if gr != "" || fs != "" {
			if gr == "" {
				gr = "/var/db/containers/storage"
			}
			return gr, fs
		}
	}
	return "/var/db/containers/storage", ""
}

func appjailContainerLayer(graphRoot, containerName string) (driver, layer string) {
	for _, d := range []string{"zfs", "overlay", "vfs"} {
		dir := filepath.Join(graphRoot, d+"-containers")
		for _, fn := range []string{"volatile-containers.json", "containers.json"} {
			raw, err := os.ReadFile(filepath.Join(dir, fn))
			if err != nil {
				continue
			}
			var items []struct {
				Names []string `json:"names"`
				Layer string   `json:"layer"`
			}
			if json.Unmarshal(raw, &items) != nil {
				continue
			}
			for _, it := range items {
				for _, n := range it.Names {
					if n == containerName && it.Layer != "" {
						return d, it.Layer
					}
				}
			}
		}
	}
	return "", ""
}

type zfsUsageFn func(ctx context.Context, target string) (dataset string, used int64, refer int64, mountpoint string, ok bool)

func resolveAppJailOCIStorage(ctx context.Context, jailPath, graphRoot, zfsFsName, containerName string, zfsFn zfsUsageFn) *engine.JailStorage {
	driver, layer := appjailContainerLayer(graphRoot, containerName)
	if driver == "" || layer == "" {
		return nil
	}
	switch driver {
	case "zfs":
		if zfsFn != nil {
			parentDS := strings.TrimSpace(zfsFsName)
			if parentDS == "" {
				if p, _, _, _, ok := zfsFn(ctx, filepath.Join(graphRoot, "zfs")); ok {
					parentDS = p
				} else if p2, _, _, _, ok2 := zfsFn(ctx, graphRoot); ok2 {
					parentDS = p2
				}
			}
			if parentDS != "" {
				if ds, used, refer, _, ok2 := zfsFn(ctx, parentDS+"/"+layer); ok2 {
					return &engine.JailStorage{
						Driver:        "zfs",
						Path:          jailPath,
						Dataset:       ds,
						WritableBytes: used,
						TotalBytes:    refer,
					}
				}
			}
		}
		return &engine.JailStorage{Driver: "zfs", Path: jailPath}
	case "overlay":
		upper := filepath.Join(graphRoot, "overlay", layer, "diff")
		n, more := engine.BoundedDirSize(upper, jailStorageSizeBudget, "")
		return &engine.JailStorage{
			Driver:        "overlay",
			Path:          jailPath,
			WritableBytes: n,
			WritableMore:  more,
		}
	case "vfs":
		dir := filepath.Join(graphRoot, "vfs", "dir", layer)
		n, more := engine.BoundedDirSize(dir, jailStorageSizeBudget, "")
		return &engine.JailStorage{
			Driver:        "vfs",
			Path:          jailPath,
			WritableBytes: n,
			TotalBytes:    n,
			WritableMore:  more,
		}
	}
	return nil
}

func resolveAppJailNativeStorage(ctx context.Context, jailPath, jailType string, zfsFn zfsUsageFn) *engine.JailStorage {
	if zfsFn != nil {
		if ds, used, refer, mp, ok := zfsFn(ctx, jailPath); ok {
			mpClean := filepath.Clean(mp)
			if mpClean == jailPath || mpClean == filepath.Dir(jailPath) {
				return &engine.JailStorage{
					Driver:        "zfs",
					Path:          jailPath,
					Dataset:       ds,
					WritableBytes: used,
					TotalBytes:    refer,
				}
			}
		}
	}
	driver := strings.TrimSpace(jailType)
	if driver == "" {
		driver = "dir"
	}
	n, more := engine.BoundedDirSize(jailPath, jailStorageSizeBudget, ".appjail")
	return &engine.JailStorage{
		Driver:        driver,
		Path:          jailPath,
		WritableBytes: n,
		WritableMore:  more,
	}
}
