package podman

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"sort"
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

	validPodmanNetRe = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9._-]*$`)
	validMACRe       = regexp.MustCompile(`^([0-9a-fA-F]{2}:){5}[0-9a-fA-F]{2}$`)
)

const jailCommitLabel = "io.daemonless.fjord.jail-commit"

func isPersistentJail(s *stack.Stack) bool {
	return s != nil && s.State != nil && s.State.PersistentJail
}

// UnmountJailStorage unmounts a stopped Podman container's legacy ZFS mount so
// `zfs rollback` can restore its writable layer without EBUSY.
func (b *Backend) UnmountJailStorage(ctx context.Context, name string) error {
	_ = exec.CommandContext(ctx, "podman", podmanFastArgs("umount", name)...).Run()
	engine.InvalidateJailStorage(name)
	return nil
}

// Releases returns empty for Podman: OCI base images come from enabled catalogs
// (catalog.json bases[]) plus Custom image, never hardcoded here.
func (b *Backend) Releases(_ context.Context) ([]engine.JailRelease, error) {
	return nil, nil
}

func (b *Backend) containerExists(ctx context.Context, name string) bool {
	return exec.CommandContext(ctx, "podman", podmanFastArgs("container", "exists", name)...).Run() == nil
}

func (b *Backend) containerRunning(ctx context.Context, name string) bool {
	out, err := exec.CommandContext(ctx, "podman", podmanFastArgs("inspect", "--format", "{{.State.Running}}", name)...).Output()
	return err == nil && strings.TrimSpace(string(out)) == "true"
}

func validatePodmanVolumeSpec(v compose.VolMount, forbidRoot string) (spec, dst, canonKey string, err error) {
	return validatePodmanVolumeSpecForOS(v, forbidRoot, runtime.GOOS)
}

func validatePodmanVolumeSpecForOS(v compose.VolMount, forbidRoot, hostOS string) (spec, dst, canonKey string, err error) {
	rawSrc := strings.TrimSpace(v.Source)
	if rawSrc == "" {
		rawSrc = strings.TrimSpace(v.Name)
	}
	rawDst := strings.TrimSpace(v.Dest)
	if rawSrc == "" || rawDst == "" {
		return "", "", "", nil
	}
	var safeOpts []string
	if v.ReadOnly {
		safeOpts = append(safeOpts, "ro")
	}
	for _, o := range v.Options {
		o = strings.TrimSpace(o)
		switch o {
		case "":
			return "", "", "", fmt.Errorf("%w: empty mount option for %q", engine.ErrInvalidInput, rawDst)
		case "rw":
		case "ro":
			if !slices.Contains(safeOpts, "ro") {
				safeOpts = append(safeOpts, "ro")
			}
		case "z", "Z":
			if hostOS != "linux" {
				return "", "", "", fmt.Errorf("%w: SELinux mount option %q is only supported on Linux hosts; remove :%s", engine.ErrInvalidInput, o, o)
			}
			if !slices.Contains(safeOpts, o) {
				safeOpts = append(safeOpts, o)
			}
		case "rslave", "rshared", "rprivate", "slave", "shared", "private":
			if !slices.Contains(safeOpts, o) {
				safeOpts = append(safeOpts, o)
			}
		default:
			return "", "", "", fmt.Errorf("%w: unsupported mount option %q", engine.ErrInvalidInput, o)
		}
	}

	var src string
	if strings.HasPrefix(rawSrc, "/") {
		s, d, ro, verr := engine.ValidateJailMount(rawSrc+":"+rawDst, forbidRoot)
		if verr != nil {
			return "", "", "", verr
		}
		if ro && !slices.Contains(safeOpts, "ro") {
			safeOpts = append([]string{"ro"}, safeOpts...)
		}
		src, dst = s, d
	} else {
		if !engine.ValidVolumeName(rawSrc) {
			return "", "", "", fmt.Errorf("%w: invalid volume name %q", engine.ErrInvalidInput, rawSrc)
		}
		if !strings.HasPrefix(rawDst, "/") {
			return "", "", "", fmt.Errorf("%w: volume destination %q must be absolute", engine.ErrInvalidInput, rawDst)
		}
		for _, seg := range strings.Split(rawDst, "/") {
			if seg == ".." {
				return "", "", "", fmt.Errorf("%w: volume destination %q must not contain '..'", engine.ErrInvalidInput, rawDst)
			}
		}
		dst = filepath.Clean(rawDst)
		if dst == "/" {
			return "", "", "", fmt.Errorf("%w: mounting volume at '/' is not allowed", engine.ErrInvalidInput)
		}
		src = rawSrc
	}

	spec = src + ":" + dst
	if len(safeOpts) > 0 {
		spec += ":" + strings.Join(safeOpts, ",")
	}
	rwFlag := "true"
	if slices.Contains(safeOpts, "ro") {
		rwFlag = "false"
	}
	optTail := ""
	var nonRO []string
	for _, o := range safeOpts {
		if o != "ro" {
			nonRO = append(nonRO, o)
		}
	}
	sort.Strings(nonRO)
	if len(nonRO) > 0 {
		optTail = ":" + strings.Join(nonRO, ",")
	}
	canonKey = src + "|" + dst + "|" + rwFlag + optTail
	return spec, dst, canonKey, nil
}

// CreateJail creates and starts a persistent Podman container whose writable
// filesystem is preserved across Stop, Start, and Restart (only Delete removes it).
func (b *Backend) CreateJail(ctx context.Context, spec engine.PersistentJailSpec, out io.Writer) error {
	img := strings.TrimSpace(spec.Release)
	if img == "" || strings.Contains(img, ":/") {
		return fmt.Errorf("valid base image is required")
	}
	if b.containerExists(ctx, spec.Name) {
		err := fmt.Errorf("a podman container named %q already exists on this host", spec.Name)
		fmt.Fprintf(out, "[error] %v\n", err)
		return err
	}

	forbidRoot := engine.FjordRootFromEnv()
	createOnly := spec.NoStart && len(spec.Packages) == 0
	var args []string
	if createOnly {
		args = []string{"create"}
	} else {
		args = []string{"run", "-d"}
	}
	args = append(args,
		"--name", spec.Name,
		"--hostname", spec.Name,
		"--label", "io.podman.compose.project="+strings.ToLower(spec.Name),
		"--label", "com.docker.compose.service="+spec.Name,
		"--label", "io.daemonless.fjord.persistent=true",
		"--restart", "unless-stopped",
	)

	netName := strings.TrimSpace(spec.Network)
	switch netName {
	case "", "bridge":
		if spec.WebPort > 0 {
			args = append(args, "-p", fmt.Sprintf("%d:%d", spec.WebPort, spec.WebPort))
		}
	case "host":
		args = append(args, "--network", "host")
	case "none":
		args = append(args, "--network", "none")
		if runtime.GOOS == "freebsd" {
			args = append(args, "--annotation", "org.freebsd.jail.vnet=new")
		}
	default:
		if !validPodmanNetRe.MatchString(netName) {
			err := fmt.Errorf("invalid network name %q", netName)
			fmt.Fprintf(out, "[error] %v\n", err)
			return err
		}
		if perr := b.checkAttachmentPlugins(ctx, []compose.Attachment{{Network: netName}}); perr != nil {
			fmt.Fprintf(out, "[error] %v\n", perr)
			return perr
		}
		args = append(args, "--network", netName)
		if rawIP := strings.TrimSpace(spec.IP); rawIP != "" {
			addr, _, ipErr := engine.ValidateJailIP(rawIP)
			if ipErr != nil {
				fmt.Fprintf(out, "[error] %v\n", ipErr)
				return ipErr
			}
			if addr.Is6() {
				args = append(args, "--ip6", addr.String())
			} else {
				args = append(args, "--ip", addr.String())
			}
		}
	}

	cleanAllow, aerr := engine.ValidateAllowFlags(spec.Allow)
	if aerr != nil {
		fmt.Fprintf(out, "[error] %v\n", aerr)
		return aerr
	}
	if runtime.GOOS == "freebsd" {
		for _, flag := range cleanAllow {
			args = append(args, "--annotation", "org.freebsd.jail."+flag+"=true")
		}
	}

	cleanMounts, merr := engine.ValidateJailMounts(spec.Mounts, forbidRoot)
	if merr != nil {
		fmt.Fprintf(out, "[error] %v\n", merr)
		return merr
	}
	for _, vspec := range cleanMounts {
		args = append(args, "-v", vspec)
	}

	if p := strings.TrimSpace(spec.Platform); p != "" {
		if !strings.Contains(p, "/") {
			p = p + "/" + runtime.GOARCH
		}
		args = append(args, "--platform", p)
	}

	args = append(args, img)
	if spec.KeepAlive {
		args = append(args, "/bin/sh", "-c", guest.KeepAliveLoop)
	}

	fmt.Fprintf(out, "$ podman %s\n", strings.Join(args, " "))
	cmd := localPodmanCmd(ctx, args...)
	cmd.Stdout = out
	cmd.Stderr = out
	if err := cmd.Run(); err != nil {
		if createOnly {
			fmt.Fprintf(out, "[error] podman create failed: %v\n", err)
		} else {
			fmt.Fprintf(out, "[error] podman run failed: %v\n", err)
		}
		return err
	}

	if createOnly {
		engine.InvalidateJailStorage(spec.Name)
		fmt.Fprintf(out, "[fjord] persistent %s created (stopped)\n", spec.Name)
		return nil
	}

	up := false
	for attempt := 0; attempt < 4; attempt++ {
		if b.containerRunning(ctx, spec.Name) {
			up = true
			break
		}
		time.Sleep(150 * time.Millisecond)
	}
	if !up {
		b.lastLogs(ctx, out, "", []string{spec.Name})
		err := fmt.Errorf("container %s exited immediately after start (turn on Keep alive in Advanced if this image has no init process)", spec.Name)
		fmt.Fprintf(out, "[error] %v\n", err)
		return err
	}

	var provArgs []string
	if runtime.GOOS == "freebsd" && strings.HasPrefix(strings.ToLower(spec.Platform), "linux") {
		provArgs = append(provArgs, "--linuxulator")
	}
	_ = b.runGuest(ctx, spec.Name, out, "provision", provArgs...)
	if len(spec.Packages) > 0 {
		if err := b.InstallPackages(ctx, spec.Name, spec.Packages, out); err != nil {
			fmt.Fprintf(out, "[warn] initial package install failed: %v\n", err)
		}
	}
	if spec.NoStart {
		stopCmd := exec.CommandContext(ctx, "podman", podmanFastArgs("stop", "-t", "10", spec.Name)...)
		stopCmd.Stdout = out
		stopCmd.Stderr = out
		if err := stopCmd.Run(); err != nil {
			fmt.Fprintf(out, "[error] podman stop failed: %v\n", err)
			return err
		}
		engine.InvalidateJailStorage(spec.Name)
		fmt.Fprintf(out, "[fjord] persistent %s created and stopped\n", spec.Name)
		return nil
	}
	engine.InvalidateJailStorage(spec.Name)
	fmt.Fprintf(out, "[fjord] persistent %s is running\n", spec.Name)
	return nil
}

// podmanFastArgs routes container lifecycle and exec subcommands through the
// running podman socket when reachable, avoiding multi-second cold ZFS storage
// scans on hosts with thousands of image layers.
func podmanFastArgs(args ...string) []string {
	if os.Getenv("CONTAINER_HOST") == "" {
		if sock := socketPath(); sock != "" {
			if c, err := net.DialTimeout("unix", sock, 200*time.Millisecond); err == nil {
				_ = c.Close()
				return append([]string{"--remote", "--url", "unix://" + sock}, args...)
			}
		}
	}
	return args
}

// DestroyJail stops cleanly (preventing Linuxulator mount teardown races) and
// removes a persistent container (called only on explicit Delete or failed create).
func (b *Backend) DestroyJail(ctx context.Context, name string, out io.Writer) error {
	defer engine.InvalidateJailStorage(name)
	_ = exec.CommandContext(ctx, "podman", podmanFastArgs("stop", "-t", "10", name)...).Run()
	fmt.Fprintf(out, "$ podman rm -f %s\n", name)
	cmd := exec.CommandContext(ctx, "podman", podmanFastArgs("rm", "-f", name)...)
	cmd.Stdout = out
	cmd.Stderr = out
	return cmd.Run()
}

func podmanGuestCmd(ctx context.Context, name, subcmd string, args ...string) *exec.Cmd {
	execArgs := append([]string{"exec", "-i", name}, guest.ExecArgs(subcmd, args...)...)
	cmd := exec.CommandContext(ctx, "podman", podmanFastArgs(execArgs...)...)
	cmd.Stdin = strings.NewReader(guest.Script)
	return cmd
}

func (b *Backend) runGuest(ctx context.Context, name string, out io.Writer, subcmd string, args ...string) error {
	cmd := podmanGuestCmd(ctx, name, subcmd, args...)
	cmd.Stdout = out
	cmd.Stderr = out
	return cmd.Run()
}

// ListPackages lists installed packages inside the container via the embedded guest helper.
func (b *Backend) ListPackages(ctx context.Context, name string) ([]engine.JailPackage, error) {
	out, err := podmanGuestCmd(ctx, name, "pkg-list").Output()
	if err != nil {
		return nil, err
	}
	return guest.ParsePackages(string(out)), nil
}

// InstallPackages installs packages inside the container using its native package manager.
func (b *Backend) InstallPackages(ctx context.Context, name string, pkgs []string, out io.Writer) error {
	if len(pkgs) == 0 {
		return nil
	}
	defer engine.InvalidateJailStorage(name)
	return b.runGuest(ctx, name, out, "pkg-install", pkgs...)
}

// RemovePackage removes a package from the container using its native package manager.
func (b *Backend) RemovePackage(ctx context.Context, name, pkg string, out io.Writer) error {
	defer engine.InvalidateJailStorage(name)
	return b.runGuest(ctx, name, out, "pkg-remove", pkg)
}

// ListServices lists service daemons inside the container via the embedded guest helper.
func (b *Backend) ListServices(ctx context.Context, name string) ([]engine.JailService, error) {
	out, err := podmanGuestCmd(ctx, name, "svc-list").Output()
	if err != nil {
		return nil, err
	}
	return guest.ParseServices(string(out)), nil
}

// ControlService runs start|stop|restart on a service inside the container.
func (b *Backend) ControlService(ctx context.Context, name, service, action string, out io.Writer) error {
	switch action {
	case "start", "stop", "restart":
	default:
		return fmt.Errorf("unsupported service action %q", action)
	}
	return b.runGuest(ctx, name, out, "svc-control", service, action)
}

// SetServiceEnabled toggles boot autostart for a service inside the container.
func (b *Backend) SetServiceEnabled(ctx context.Context, name, service string, enabled bool) error {
	val := "NO"
	if enabled {
		val = "YES"
	}
	out, err := podmanGuestCmd(ctx, name, "svc-enable", service, val).CombinedOutput()
	if err != nil {
		return fmt.Errorf("%w: %s", err, strings.TrimSpace(string(out)))
	}
	return nil
}

func validateAttachment(a compose.Attachment) (target, ip4, ip6, mac string, err error) {
	target = strings.TrimSpace(a.Network)
	if target == "" || target == compose.Bridge {
		target = "podman"
	}
	if !validPodmanNetRe.MatchString(target) {
		return "", "", "", "", fmt.Errorf("%w: invalid network name %q", engine.ErrInvalidInput, target)
	}
	if raw := strings.TrimSpace(a.IP); raw != "" {
		addr, _, ierr := engine.ValidateJailIP(raw)
		if ierr != nil {
			return "", "", "", "", ierr
		}
		if addr.Is6() {
			ip6 = addr.String()
		} else {
			ip4 = addr.String()
		}
	}
	if raw6 := strings.TrimSpace(a.IP6); raw6 != "" {
		addr, _, ierr := engine.ValidateJailIP(raw6)
		if ierr != nil {
			return "", "", "", "", ierr
		}
		if !addr.Is6() {
			return "", "", "", "", fmt.Errorf("%w: expected IPv6 address, got %q", engine.ErrInvalidInput, raw6)
		}
		ip6 = addr.String()
	}
	if m := strings.TrimSpace(a.MAC); m != "" {
		if !validMACRe.MatchString(m) {
			return "", "", "", "", fmt.Errorf("%w: invalid MAC address %q", engine.ErrInvalidInput, m)
		}
		mac = m
	}
	return target, ip4, ip6, mac, nil
}

func (b *Backend) checkAttachmentPlugins(ctx context.Context, atts []compose.Attachment) error {
	if runtime.GOOS != "freebsd" || b.networkBackend(ctx) != backendCNI || pluginInstalled() {
		return nil
	}
	for _, a := range atts {
		target := strings.TrimSpace(a.Network)
		if target == "" || target == compose.Bridge || target == "podman" {
			continue
		}
		if d, ok := hostnet.Get(target); ok && d.Type == epairPlugin {
			return fmt.Errorf("network %s needs the cni-epair plugin (/usr/local/libexec/cni/epair); click Install on System -> Checks (LAN networks)", target)
		}
	}
	return nil
}

func cleanPodmanErr(stderr string, fallback error) error {
	var best string
	for _, raw := range strings.Split(stderr, "\n") {
		line := strings.TrimSpace(raw)
		if line == "" {
			continue
		}
		if strings.HasPrefix(line, "Error:") {
			msg := strings.TrimSpace(strings.TrimPrefix(line, "Error:"))
			if msg != "" {
				return fmt.Errorf("%s", msg)
			}
		}
		if strings.Contains(line, "level=warning") {
			if idx := strings.Index(line, `msg="`); idx >= 0 {
				msg := strings.TrimSuffix(line[idx+5:], `"`)
				if best == "" && msg != "" {
					best = msg
				}
			}
			continue
		}
		best = line
	}
	if best != "" {
		return fmt.Errorf("%s", best)
	}
	return fallback
}

// ApplyJailConfig applies compose.yaml network (including multiple interfaces,
// static IPs, and MACs), published port, restart policy, and storage mount
// changes to a persistent Podman container without losing its writable
// filesystem. Network-only edits use podman network disconnect/connect in
// place; mount, port, or host/none mode changes commit the writable layer to a
// temporary image and recreate from it.
func (b *Backend) ApplyJailConfig(ctx context.Context, s *stack.Stack, out io.Writer) error {
	defer engine.InvalidateJailStorage(s.Name)

	name := s.Name
	svcs := compose.ParseServices(s.Compose, s.EnvMap())
	if len(svcs) == 0 {
		return fmt.Errorf("no service found in compose")
	}
	svc := svcs[0]
	atts := compose.AttachedNetworks(s.Compose)
	mode := compose.NetworkMode(s.Compose)
	forbidRoot := engine.FjordRootFromEnv()

	var volSpecs []string
	wantMounts := map[string]bool{}
	seenDst := map[string]bool{}
	for _, v := range svc.Volumes {
		vspec, dst, key, verr := validatePodmanVolumeSpec(v, forbidRoot)
		if verr != nil {
			return verr
		}
		if vspec != "" {
			if seenDst[dst] {
				return fmt.Errorf("%w: duplicate mount destination %q", engine.ErrInvalidInput, dst)
			}
			seenDst[dst] = true
			volSpecs = append(volSpecs, vspec)
			wantMounts[key] = true
		}
	}

	if mode != compose.Host && mode != compose.None {
		for _, a := range atts {
			if _, _, _, _, aerr := validateAttachment(a); aerr != nil {
				return aerr
			}
		}
		if perr := b.checkAttachmentPlugins(ctx, atts); perr != nil {
			return perr
		}
	}

	wantAllowFlags, aerr := engine.ComposeAllowFlags(svc.Annotations)
	if aerr != nil {
		return aerr
	}

	inspectOut, err := exec.CommandContext(ctx, "podman", podmanFastArgs("inspect", name)...).Output()
	if err != nil {
		return fmt.Errorf("inspect container %s: %w", name, err)
	}
	var inspected []struct {
		Image string `json:"Image"`
		State struct {
			Running bool `json:"Running"`
		} `json:"State"`
		Config struct {
			Cmd         []string          `json:"Cmd"`
			Annotations map[string]string `json:"Annotations"`
		} `json:"Config"`
		HostConfig struct {
			NetworkMode   string `json:"NetworkMode"`
			RestartPolicy struct {
				Name string `json:"Name"`
			} `json:"RestartPolicy"`
		} `json:"HostConfig"`
		Mounts []struct {
			Type        string   `json:"Type"`
			Name        string   `json:"Name"`
			Source      string   `json:"Source"`
			Destination string   `json:"Destination"`
			RW          bool     `json:"RW"`
			Options     []string `json:"Options"`
		} `json:"Mounts"`
		NetworkSettings struct {
			Ports    map[string][]struct{ HostPort string } `json:"Ports"`
			Networks map[string]struct {
				IPAddress         string `json:"IPAddress"`
				GlobalIPv6Address string `json:"GlobalIPv6Address"`
				MacAddress        string `json:"MacAddress"`
			} `json:"Networks"`
		} `json:"NetworkSettings"`
	}
	if jerr := json.Unmarshal(inspectOut, &inspected); jerr != nil || len(inspected) == 0 {
		return fmt.Errorf("decode podman inspect %s", name)
	}
	cur := inspected[0]
	wasRunning := cur.State.Running
	curMode := strings.TrimSpace(cur.HostConfig.NetworkMode)

	curAllow := map[string]bool{}
	for k, v := range cur.Config.Annotations {
		if !strings.HasPrefix(k, "org.freebsd.jail.allow.") {
			continue
		}
		switch strings.ToLower(strings.TrimSpace(v)) {
		case "", "false", "0", "no":
			continue
		}
		curAllow[strings.TrimPrefix(k, "org.freebsd.jail.")] = true
	}
	wantAllow := map[string]bool{}
	for _, flag := range wantAllowFlags {
		wantAllow[flag] = true
	}
	allowChanged := len(curAllow) != len(wantAllow)
	if !allowChanged {
		for k := range wantAllow {
			if !curAllow[k] {
				allowChanged = true
				break
			}
		}
	}

	curMounts := map[string]bool{}
	for _, m := range cur.Mounts {
		src := strings.TrimSpace(m.Source)
		if m.Type == "volume" && strings.TrimSpace(m.Name) != "" {
			src = strings.TrimSpace(m.Name)
		} else if strings.HasPrefix(src, "/") {
			src = filepath.Clean(src)
		}
		dst := filepath.Clean(strings.TrimSpace(m.Destination))
		if src == "" || dst == "" {
			continue
		}
		rwFlag := "false"
		if m.RW {
			rwFlag = "true"
		}
		var nonRO []string
		for _, o := range m.Options {
			switch o {
			case "z", "Z", "rslave", "rshared", "rprivate", "slave", "shared", "private":
				nonRO = append(nonRO, o)
			}
		}
		sort.Strings(nonRO)
		optTail := ""
		if len(nonRO) > 0 {
			optTail = ":" + strings.Join(nonRO, ",")
		}
		curMounts[src+"|"+dst+"|"+rwFlag+optTail] = true
	}
	mountsChanged := len(curMounts) != len(wantMounts)
	if !mountsChanged {
		for k := range wantMounts {
			if !curMounts[k] {
				mountsChanged = true
				break
			}
		}
	}

	curPorts := map[string]bool{}
	for cport, bindings := range cur.NetworkSettings.Ports {
		for _, bnd := range bindings {
			if strings.TrimSpace(bnd.HostPort) != "" {
				curPorts[strings.TrimSpace(bnd.HostPort)+":"+cport] = true
			}
		}
	}
	wantPorts := map[string]bool{}
	if mode != compose.Host && mode != compose.None {
		for _, p := range svc.Ports {
			if p.Host > 0 && p.Container > 0 {
				proto := strings.ToLower(strings.TrimSpace(p.Proto))
				if proto == "" {
					proto = "tcp"
				}
				wantPorts[fmt.Sprintf("%d:%d/%s", p.Host, p.Container, proto)] = true
			}
		}
	}
	portsChanged := len(curPorts) != len(wantPorts)
	if !portsChanged {
		for k := range wantPorts {
			if !curPorts[k] {
				portsChanged = true
				break
			}
		}
	}

	wantRestart := strings.TrimSpace(compose.ServiceRestarts(s.Compose)[svc.Name])
	if wantRestart == "" {
		wantRestart = "unless-stopped"
	}
	restartChanged := strings.TrimSpace(cur.HostConfig.RestartPolicy.Name) != "" &&
		strings.TrimSpace(cur.HostConfig.RestartPolicy.Name) != wantRestart

	modeNeedsRecreate := mode == compose.Host || mode == compose.None || curMode == "host" || curMode == "none"

	shouldStart := wasRunning || !s.LeftStopped()

	if wasRunning {
		fmt.Fprintf(out, "$ podman stop -t 10 %s\n", name)
		stopCmd := exec.CommandContext(ctx, "podman", podmanFastArgs("stop", "-t", "10", name)...)
		stopCmd.Stdout = out
		stopCmd.Stderr = out
		if err := stopCmd.Run(); err != nil {
			return fmt.Errorf("stop container: %w", err)
		}
	}

	connectAtt := func(a compose.Attachment) error {
		target, ip4, ip6, mac, verr := validateAttachment(a)
		if verr != nil {
			return verr
		}
		cArgs := []string{"network", "connect"}
		if ip4 != "" {
			cArgs = append(cArgs, "--ip", ip4)
		}
		if ip6 != "" {
			cArgs = append(cArgs, "--ip6", ip6)
		}
		if mac != "" {
			cArgs = append(cArgs, "--mac-address", mac)
		}
		cArgs = append(cArgs, "--", target, name)
		fmt.Fprintf(out, "$ podman %s\n", strings.Join(cArgs, " "))
		var errBuf bytes.Buffer
		cc := localPodmanCmd(ctx, cArgs...)
		cc.Stdout = out
		cc.Stderr = io.MultiWriter(out, &errBuf)
		if err := cc.Run(); err != nil {
			return cleanPodmanErr(errBuf.String(), err)
		}
		return nil
	}

	if !mountsChanged && !portsChanged && !modeNeedsRecreate && !allowChanged {
		var prevNames []string
		for netKey := range cur.NetworkSettings.Networks {
			if validPodmanNetRe.MatchString(netKey) {
				prevNames = append(prevNames, netKey)
			}
		}
		sort.Strings(prevNames)
		for _, old := range prevNames {
			fmt.Fprintf(out, "$ podman network disconnect -- %s %s\n", old, name)
			dc := localPodmanCmd(ctx, "network", "disconnect", "--", old, name)
			dc.Stdout = out
			dc.Stderr = out
			if err := dc.Run(); err != nil {
				fmt.Fprintf(out, "[warn] disconnect %s: %v\n", old, err)
			}
		}
		desiredAtts := atts
		if len(desiredAtts) == 0 {
			desiredAtts = []compose.Attachment{{Network: compose.Bridge}}
		}
		var connected []string
		for _, a := range desiredAtts {
			if err := connectAtt(a); err != nil {
				for _, cn := range connected {
					_ = localPodmanCmd(context.Background(), "network", "disconnect", "--", cn, name).Run()
				}
				for _, old := range prevNames {
					_ = localPodmanCmd(context.Background(), "network", "connect", "--", old, name).Run()
				}
				if shouldStart {
					_ = startPodmanContainer(context.Background(), name, io.Discard)
				}
				return fmt.Errorf("connect network %s: %w", a.Network, err)
			}
			t, _, _, _, _ := validateAttachment(a)
			connected = append(connected, t)
		}
		if restartChanged {
			_ = localPodmanCmd(ctx, "update", "--restart", wantRestart, name).Run()
		}
		if shouldStart {
			if err := startPodmanContainer(ctx, name, out); err != nil {
				return err
			}
		}
		return nil
	}

	// Commit-and-recreate path: preserves 100% of the container's writable layer
	// and runtime Cmd (e.g. keep-alive sleep loop) while applying mount, port,
	// allow.* annotation, or host/none network mode changes from Compose, with
	// automatic rollback if podman create fails.
	oldCmd := cur.Config.Cmd

	tmpImg := fmt.Sprintf("localhost/fjord-jail-save-%s:tmp", strings.ToLower(name))
	commitChange := "LABEL " + jailCommitLabel + "=true"
	fmt.Fprintf(out, "$ podman commit --change %q %s %s\n", commitChange, name, tmpImg)
	cm := localPodmanCmd(ctx, "commit", "--change", commitChange, name, tmpImg)
	cm.Stdout = out
	cm.Stderr = out
	if err := cm.Run(); err != nil {
		if wasRunning {
			_ = startPodmanContainer(context.Background(), name, io.Discard)
		}
		return fmt.Errorf("commit container state: %w", err)
	}

	prevName := name + "-fjord-prev"
	_ = localPodmanCmd(ctx, "rm", "-f", prevName).Run()
	if err := localPodmanCmd(ctx, "rename", name, prevName).Run(); err != nil {
		_ = localPodmanCmd(context.Background(), "rmi", tmpImg).Run()
		if wasRunning {
			_ = startPodmanContainer(context.Background(), name, io.Discard)
		}
		return fmt.Errorf("stage old container: %w", err)
	}
	rollbackPrev := func() {
		_ = localPodmanCmd(context.Background(), "rm", "-f", name).Run()
		_ = localPodmanCmd(context.Background(), "rename", prevName, name).Run()
		if wasRunning {
			_ = startPodmanContainer(context.Background(), name, io.Discard)
		}
		_ = localPodmanCmd(context.Background(), "rmi", tmpImg).Run()
	}

	args := []string{
		"create",
		"--name", name,
		"--hostname", name,
		"--label", "io.podman.compose.project=" + strings.ToLower(name),
		"--label", "com.docker.compose.service=" + name,
		"--label", "io.daemonless.fjord.persistent=true",
		"--restart", wantRestart,
	}
	// Apply org.freebsd.jail.allow.* annotations directly from Compose on disk
	// so edits to allow.* take effect and org.freebsd.jail.vnet=new from an
	// earlier bridge container never breaks --network host on FreeBSD.
	for _, flag := range wantAllowFlags {
		args = append(args, "--annotation", "org.freebsd.jail."+flag+"=true")
	}

	switch mode {
	case compose.Host:
		args = append(args, "--network", "host")
	case compose.None:
		args = append(args, "--network", "none")
		if runtime.GOOS == "freebsd" {
			args = append(args, "--annotation", "org.freebsd.jail.vnet=new")
		}
	default:
		if len(atts) > 0 {
			netArg, ip4, ip6, mac, verr := validateAttachment(atts[0])
			if verr != nil {
				rollbackPrev()
				return verr
			}
			args = append(args, "--network", netArg)
			if ip4 != "" {
				args = append(args, "--ip", ip4)
			}
			if ip6 != "" {
				args = append(args, "--ip6", ip6)
			}
			if mac != "" {
				args = append(args, "--mac-address", mac)
			}
		}
		for _, p := range svc.Ports {
			if p.Host > 0 && p.Container > 0 {
				portSpec := fmt.Sprintf("%d:%d", p.Host, p.Container)
				if proto := strings.ToLower(strings.TrimSpace(p.Proto)); proto != "" && proto != "tcp" {
					portSpec += "/" + proto
				}
				args = append(args, "-p", portSpec)
			}
		}
	}
	for _, vspec := range volSpecs {
		args = append(args, "-v", vspec)
	}
	if p := strings.TrimSpace(svc.Platform); p != "" {
		if !strings.Contains(p, "/") {
			p = p + "/" + runtime.GOARCH
		}
		args = append(args, "--platform", p)
	}
	args = append(args, tmpImg)
	args = append(args, oldCmd...)

	fmt.Fprintf(out, "$ podman %s\n", strings.Join(args, " "))
	var crErrBuf bytes.Buffer
	cr := localPodmanCmd(ctx, args...)
	cr.Stdout = out
	cr.Stderr = io.MultiWriter(out, &crErrBuf)
	if err := cr.Run(); err != nil {
		rollbackPrev()
		return fmt.Errorf("recreate container (rolled back cleanly): %w", cleanPodmanErr(crErrBuf.String(), err))
	}
	if mode != compose.Host && mode != compose.None && len(atts) > 1 {
		for _, extra := range atts[1:] {
			if err := connectAtt(extra); err != nil {
				rollbackPrev()
				return fmt.Errorf("connect extra network %s (rolled back cleanly): %w", extra.Network, err)
			}
		}
	}
	// New container is ready; drop the staged previous container, untag tmpImg
	// (the new container holds the committed image layer by ID), and prune the
	// previous untagged jail-commit image if nothing still references it.
	_ = localPodmanCmd(context.Background(), "rm", "-f", prevName).Run()
	_ = localPodmanCmd(context.Background(), "untag", tmpImg).Run()
	cleanupPreviousJailCommitImage(cur.Image)

	if shouldStart {
		if err := startPodmanContainer(ctx, name, out); err != nil {
			return err
		}
	}
	return nil
}

// cleanupPreviousJailCommitImage removes prevImage when it carries fjord's
// jail-commit label and has zero remaining containers referencing it, so
// repeated ApplyJailConfig edits do not accumulate multi-GB untagged images.
func cleanupPreviousJailCommitImage(prevImage string) {
	prevImage = strings.TrimSpace(prevImage)
	if prevImage == "" {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()

	out, err := localPodmanCmd(ctx, "image", "inspect", prevImage).Output()
	if err != nil {
		return
	}
	var imgs []struct {
		ID     string            `json:"Id"`
		Labels map[string]string `json:"Labels"`
		Config struct {
			Labels map[string]string `json:"Labels"`
		} `json:"Config"`
	}
	if json.Unmarshal(out, &imgs) != nil || len(imgs) == 0 {
		return
	}
	lbl := imgs[0].Labels[jailCommitLabel]
	if lbl == "" {
		lbl = imgs[0].Config.Labels[jailCommitLabel]
	}
	if !strings.EqualFold(strings.TrimSpace(lbl), "true") {
		return
	}
	normPrev := strings.TrimPrefix(strings.ToLower(prevImage), "sha256:")
	normID := strings.TrimPrefix(strings.ToLower(strings.TrimSpace(imgs[0].ID)), "sha256:")

	psOut, err := localPodmanCmd(ctx, "ps", "-a", "--format", "{{.ImageID}}").Output()
	if err != nil {
		return
	}
	for _, line := range strings.Split(string(psOut), "\n") {
		id := strings.TrimPrefix(strings.ToLower(strings.TrimSpace(line)), "sha256:")
		if id == "" {
			continue
		}
		if id == normPrev || (normID != "" && (id == normID || strings.HasPrefix(normID, id) || strings.HasPrefix(id, normID))) ||
			strings.HasPrefix(normPrev, id) || strings.HasPrefix(id, normPrev) {
			return
		}
	}
	_ = localPodmanCmd(ctx, "rmi", prevImage).Run()
}

const podmanLocalPATH = "/sbin:/bin:/usr/sbin:/usr/bin:/usr/local/sbin:/usr/local/bin"

func withPodmanPath(env []string) []string {
	out := make([]string, 0, len(env)+1)
	pathVal := ""
	for _, e := range env {
		if strings.HasPrefix(e, "PATH=") {
			pathVal = strings.TrimPrefix(e, "PATH=")
			continue
		}
		out = append(out, e)
	}
	var parts []string
	seen := map[string]bool{}
	for _, p := range strings.Split(pathVal, string(os.PathListSeparator)) {
		if p == "" || seen[p] {
			continue
		}
		seen[p] = true
		parts = append(parts, p)
	}
	for _, req := range strings.Split(podmanLocalPATH, ":") {
		if !seen[req] {
			seen[req] = true
			parts = append(parts, req)
		}
	}
	return append(out, "PATH="+strings.Join(parts, string(os.PathListSeparator)))
}

func localPodmanCmd(ctx context.Context, args ...string) *exec.Cmd {
	cmd := exec.CommandContext(ctx, "podman", args...)
	cmd.Env = withPodmanPath(os.Environ())
	return cmd
}

func shouldFallbackToLocalStart(errOutput string) bool {
	return strings.Contains(errOutput, "network not found") ||
		strings.Contains(errOutput, "unable to locate dnsmasq") ||
		strings.Contains(errOutput, "dnsname")
}

var cniNetConfDir = "/usr/local/etc/cni/net.d"

func cniNetUsesDnsname(confDir, netName string) bool {
	if confDir == "" || netName == "" || !validPodmanNetRe.MatchString(netName) {
		return false
	}
	for _, ext := range []string{".conflist", ".conf"} {
		data, err := os.ReadFile(filepath.Join(confDir, netName+ext))
		if err == nil && strings.Contains(string(data), `"dnsname"`) {
			return true
		}
	}
	return false
}

func containerUsesCNIDnsname(ctx context.Context, name string) bool {
	if runtime.GOOS != "freebsd" || cniNetConfDir == "" {
		return false
	}
	entries, err := os.ReadDir(cniNetConfDir)
	if err != nil || len(entries) == 0 {
		return false
	}
	out, err := exec.CommandContext(ctx, "podman", podmanFastArgs("inspect", "--format", "{{range $k,$v := .NetworkSettings.Networks}}{{$k}}\n{{end}}", name)...).Output()
	if err != nil {
		return false
	}
	for _, line := range strings.Split(string(out), "\n") {
		if cniNetUsesDnsname(cniNetConfDir, strings.TrimSpace(line)) {
			return true
		}
	}
	return false
}

type syncWriter struct {
	mu sync.Mutex
	w  io.Writer
}

func (s *syncWriter) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.w.Write(p)
}

func runPodmanWithLocalFallback(ctx context.Context, out io.Writer, args ...string) error {
	// Stdout and Stderr copy on separate goroutines inside os/exec; guard out
	// so callers passing a plain bytes.Buffer or stream writer never race.
	safeOut := &syncWriter{w: out}
	useLocalOnly := len(args) >= 2 && (args[0] == "start" || args[0] == "restart") && containerUsesCNIDnsname(ctx, args[len(args)-1])
	if useLocalOnly {
		var errBuf bytes.Buffer
		local := localPodmanCmd(ctx, args...)
		local.Stdout = safeOut
		local.Stderr = io.MultiWriter(safeOut, &errBuf)
		if err := local.Run(); err != nil {
			return cleanPodmanErr(errBuf.String(), err)
		}
		return nil
	}
	fast := podmanFastArgs(args...)
	var errBuf bytes.Buffer
	cmd := exec.CommandContext(ctx, "podman", fast...)
	cmd.Env = withPodmanPath(os.Environ())
	cmd.Stdout = safeOut
	cmd.Stderr = io.MultiWriter(safeOut, &errBuf)
	err := cmd.Run()
	if err != nil && len(fast) > len(args) && shouldFallbackToLocalStart(errBuf.String()) {
		errBuf.Reset()
		local := localPodmanCmd(ctx, args...)
		local.Stdout = safeOut
		local.Stderr = io.MultiWriter(safeOut, &errBuf)
		err = local.Run()
	}
	if err != nil {
		return cleanPodmanErr(errBuf.String(), err)
	}
	return nil
}

func startPodmanContainer(ctx context.Context, name string, out io.Writer) error {
	fmt.Fprintf(out, "$ podman start %s\n", name)
	if err := runPodmanWithLocalFallback(ctx, out, "start", name); err != nil {
		return fmt.Errorf("start container: %w", err)
	}
	return nil
}

func streamPodmanCmd(ctx context.Context, args ...string) io.ReadCloser {
	pr, pw := io.Pipe()
	go func() {
		defer pw.Close()
		fmt.Fprintf(pw, "$ podman %s\n", strings.Join(args, " "))
		if err := runPodmanWithLocalFallback(ctx, pw, args...); err != nil {
			fmt.Fprintf(pw, "[error] podman %s failed: %v\n", args[0], err)
		}
	}()
	return pr
}

func persistentPodmanUpgrade(ctx context.Context, name string) io.ReadCloser {
	pr, pw := io.Pipe()
	go func() {
		defer pw.Close()
		defer engine.InvalidateJailStorage(name)
		fmt.Fprintf(pw, "Upgrading packages in %s...\n", name)
		cmd := podmanGuestCmd(ctx, name, "pkg-upgrade")
		cmd.Stdout = pw
		cmd.Stderr = pw
		if err := cmd.Run(); err != nil {
			fmt.Fprintf(pw, "[error] package upgrade failed: %v\n", err)
		}
	}()
	return pr
}

const jailStorageSizeBudget = 300 * time.Millisecond

type podmanGraphDriver struct {
	Name string            `json:"Name"`
	Data map[string]string `json:"Data"`
}

// JailStorage reports the persistent container's writable layer (overlay
// UpperDir on Linux, ZFS clone dataset on FreeBSD, or VFS/btrfs directory)
// and how many bytes have been written to it.
func (b *Backend) JailStorage(ctx context.Context, name string) (*engine.JailStorage, error) {
	return engine.CachedJailStorage("podman:"+name, func() (*engine.JailStorage, error) {
		gd, ctrID, err := b.inspectGraphDriver(ctx, name)
		if err != nil {
			return nil, err
		}
		st := resolvePodmanGraphStorage(ctx, gd, engine.ZFSUsage)
		if st != nil && st.Driver == "vfs" && st.Path == "" {
			populateVFSStorage(b.resolveVFSGraphRoot(ctx), name, ctrID, st)
		}
		return st, nil
	})
}

// populateVFSStorage resolves Path, WritableBytes, and TotalBytes read-only
// from <graphroot>/vfs-containers/containers.json -> <graphroot>/vfs/dir/<layer>
// without mutating mount state via `podman mount` or taking Podman's storage
// lock via `podman inspect --size`.
func populateVFSStorage(graphRoot, name, ctrID string, st *engine.JailStorage) {
	dir := vfsContainerDir(graphRoot, name, ctrID)
	if dir == "" {
		return
	}
	st.Path = dir
	n, more := engine.BoundedDirSize(dir, jailStorageSizeBudget, "")
	st.WritableBytes = n
	st.WritableMore = more
	st.TotalBytes = n
}

func vfsContainerDir(graphRoot, name, ctrID string) string {
	graphRoot = strings.TrimSpace(graphRoot)
	if graphRoot == "" {
		return ""
	}
	dir := filepath.Join(graphRoot, "vfs-containers")
	for _, fn := range []string{"volatile-containers.json", "containers.json"} {
		raw, err := os.ReadFile(filepath.Join(dir, fn))
		if err != nil {
			continue
		}
		var items []struct {
			ID    string   `json:"id"`
			Names []string `json:"names"`
			Layer string   `json:"layer"`
		}
		if json.Unmarshal(raw, &items) != nil {
			continue
		}
		for _, it := range items {
			layer := strings.TrimSpace(it.Layer)
			if layer == "" || filepath.Base(layer) != layer || layer == "." || layer == ".." {
				continue
			}
			if ctrID != "" && it.ID == ctrID {
				return filepath.Join(graphRoot, "vfs", "dir", layer)
			}
			for _, n := range it.Names {
				if n == name {
					return filepath.Join(graphRoot, "vfs", "dir", layer)
				}
			}
		}
	}
	return ""
}

func (b *Backend) resolveVFSGraphRoot(ctx context.Context) string {
	client := b.http
	if client == nil {
		client = sharedSocketClient()
	}
	if req, err := http.NewRequestWithContext(ctx, http.MethodGet, "http://d/v4.0.0/libpod/info", nil); err == nil {
		if resp, doErr := client.Do(req); doErr == nil {
			var info struct {
				Store struct {
					GraphRoot string `json:"graphRoot"`
				} `json:"store"`
			}
			if resp.StatusCode == http.StatusOK && json.NewDecoder(resp.Body).Decode(&info) == nil && strings.TrimSpace(info.Store.GraphRoot) != "" {
				resp.Body.Close()
				return filepath.Clean(info.Store.GraphRoot)
			}
			_, _ = io.Copy(io.Discard, resp.Body)
			resp.Body.Close()
		}
	}
	return podmanStorageGraphRoot()
}

func podmanStorageGraphRoot() string {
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
		if gr := parseStorageConfGraphRoot(string(data)); gr != "" {
			return gr
		}
	}
	if runtime.GOOS == "freebsd" {
		return "/var/db/containers/storage"
	}
	return "/var/lib/containers/storage"
}

func parseStorageConfGraphRoot(raw string) string {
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
		if section == "storage" && k == "graphroot" && val != "" {
			return filepath.Clean(val)
		}
	}
	return ""
}

func (b *Backend) inspectGraphDriver(ctx context.Context, name string) (podmanGraphDriver, string, error) {
	client := b.http
	if client == nil {
		client = sharedSocketClient()
	}
	u := "http://d/v4.0.0/libpod/containers/" + url.PathEscape(name) + "/json"
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
	if err == nil {
		resp, doErr := client.Do(req)
		if doErr == nil {
			defer resp.Body.Close()
			if resp.StatusCode == http.StatusOK {
				var body struct {
					ID          string            `json:"Id"`
					GraphDriver podmanGraphDriver `json:"GraphDriver"`
				}
				if json.NewDecoder(resp.Body).Decode(&body) == nil && body.GraphDriver.Name != "" {
					return body.GraphDriver, strings.TrimSpace(body.ID), nil
				}
			}
			_, _ = io.Copy(io.Discard, resp.Body)
		}
	}
	out, err := exec.CommandContext(ctx, "podman", podmanFastArgs("inspect", name)...).Output()
	if err != nil {
		return podmanGraphDriver{}, "", err
	}
	var arr []struct {
		ID          string            `json:"Id"`
		GraphDriver podmanGraphDriver `json:"GraphDriver"`
	}
	if err := json.Unmarshal(out, &arr); err != nil || len(arr) == 0 {
		return podmanGraphDriver{}, "", fmt.Errorf("decode podman inspect %s", name)
	}
	return arr[0].GraphDriver, strings.TrimSpace(arr[0].ID), nil
}

type zfsUsageFn func(ctx context.Context, target string) (dataset string, used int64, refer int64, mountpoint string, ok bool)

func resolvePodmanGraphStorage(ctx context.Context, gd podmanGraphDriver, zfsFn zfsUsageFn) *engine.JailStorage {
	driver := strings.ToLower(strings.TrimSpace(gd.Name))
	if driver == "" && len(gd.Data) == 0 {
		return nil
	}
	switch driver {
	case "zfs":
		ds := strings.TrimSpace(gd.Data["Dataset"])
		mp := strings.TrimSpace(gd.Data["Mountpoint"])
		target := ds
		if target == "" {
			target = mp
		}
		if zfsFn != nil && target != "" {
			if name, used, refer, zmp, ok := zfsFn(ctx, target); ok {
				if mp == "" && zmp != "" && zmp != "legacy" && zmp != "none" {
					mp = zmp
				}
				return &engine.JailStorage{
					Driver:        "zfs",
					Path:          mp,
					Dataset:       name,
					WritableBytes: used,
					TotalBytes:    refer,
				}
			}
		}
		return &engine.JailStorage{Driver: "zfs", Path: mp, Dataset: ds}
	case "overlay", "overlay2":
		upper := strings.TrimSpace(gd.Data["UpperDir"])
		n, more := engine.BoundedDirSize(upper, jailStorageSizeBudget, "")
		return &engine.JailStorage{
			Driver:        driver,
			Path:          upper,
			WritableBytes: n,
			WritableMore:  more,
		}
	default:
		var dir string
		for _, k := range []string{"UpperDir", "Dir", "Subvolume", "Mountpoint"} {
			if v := strings.TrimSpace(gd.Data[k]); v != "" {
				dir = v
				break
			}
		}
		n, more := engine.BoundedDirSize(dir, jailStorageSizeBudget, "")
		st := &engine.JailStorage{
			Driver:        driver,
			Path:          dir,
			WritableBytes: n,
			WritableMore:  more,
		}
		if driver == "vfs" {
			st.TotalBytes = n
		}
		return st
	}
}
