package podman

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"os"
	"os/exec"
	"regexp"
	"runtime"
	"strings"
	"sync"
	"time"

	"github.com/daemonless/fjord/pkg/engine"
	"github.com/daemonless/fjord/pkg/hostnet"
)

type diskImageEntry struct {
	ID         string `json:"Id"`
	Size       int64
	Containers int
	Names      []string
}

const diskUsageCacheTTL = 60 * time.Second

type diskUsageCache struct {
	mu      sync.Mutex
	rows    []engine.DiskRow
	fetched time.Time
}

// InvalidateDiskUsage clears the cached DiskUsage report so the next call
// re-queries podman.
func (b *Backend) InvalidateDiskUsage() {
	if b == nil {
		return
	}
	b.dfCache.mu.Lock()
	b.dfCache.rows = nil
	b.dfCache.fetched = time.Time{}
	b.dfCache.mu.Unlock()
}

// DiskUsage builds the df report from the cheap listings. `podman system df`
// (CLI and API alike) walks every layer and container to size them and takes
// 10-30 s on a host with a few dozen images -- switching engines on the
// System page hung on it -- while images/ps/volume ls answer in well under a
// second. Image bytes are exact (per-image Size; "unused" = no container on
// it, which is what `image prune -a` reclaims). Containers and volumes are
// reported as counts: sizing them is the slow part.
// Results are cached briefly so tab switches and engine toggles stay fast on
// hosts with hundreds of ZFS-backed images.
func (b *Backend) DiskUsage(ctx context.Context) ([]engine.DiskRow, error) {
	if b != nil {
		b.dfCache.mu.Lock()
		if len(b.dfCache.rows) > 0 && time.Since(b.dfCache.fetched) < diskUsageCacheTTL {
			cached := make([]engine.DiskRow, len(b.dfCache.rows))
			copy(cached, b.dfCache.rows)
			b.dfCache.mu.Unlock()
			return cached, nil
		}
		b.dfCache.mu.Unlock()
	}

	var (
		imgs     []diskImageEntry
		ctrs     []psEntry
		vols     []struct{ Name string }
		dangling []struct{ Name string }
		imgErr   error
		ctrErr   error
		volErr   error
		dangErr  error
		wg       sync.WaitGroup
	)
	wg.Add(4)
	go func() {
		defer wg.Done()
		imgErr = b.listViaSocketOrCLI(ctx, "http://d/v4.0.0/libpod/images/json", &imgs, "images", "--format", "json")
	}()
	go func() {
		defer wg.Done()
		ctrErr = b.listViaSocketOrCLI(ctx, "http://d/v4.0.0/libpod/containers/json?all=true&external=true", &ctrs, "ps", "-a", "--external", "--format", "json")
	}()
	go func() {
		defer wg.Done()
		volErr = b.listViaSocketOrCLI(ctx, "http://d/v4.0.0/libpod/volumes/json", &vols, "volume", "ls", "--format", "json")
	}()
	go func() {
		defer wg.Done()
		dangErr = b.listViaSocketOrCLI(ctx, "http://d/v4.0.0/libpod/volumes/json?filters=%7B%22dangling%22%3A%5B%22true%22%5D%7D", &dangling, "volume", "ls", "--filter", "dangling=true", "--format", "json")
	}()
	wg.Wait()
	if imgErr != nil {
		return nil, fmt.Errorf("podman images: %w", imgErr)
	}

	var total, unused, danglingBytes int64
	active, uniqueCount := 0, 0
	seenImg := make(map[string]bool, len(imgs))
	for _, im := range imgs {
		if im.ID != "" {
			if seenImg[im.ID] {
				continue
			}
			seenImg[im.ID] = true
		}
		uniqueCount++
		total += im.Size
		if im.Containers > 0 {
			active++
		} else {
			unused += im.Size
			if isDanglingImage(im.Names) {
				danglingBytes += im.Size
			}
		}
	}
	pct := ""
	if total > 0 {
		pct = fmt.Sprintf(" (%d%%)", unused*100/total)
	}
	images := engine.DiskRow{
		Type: "Images", Total: uniqueCount, Active: active,
		Size: engine.HumanBytes(total), Reclaimable: engine.HumanBytes(unused) + pct, RawReclaimable: unused,
	}
	var notes []string
	if unused > danglingBytes {
		if danglingBytes == 0 {
			notes = append(notes, "0B dangling; check All unused images to remove unused tagged images.")
		} else {
			notes = append(notes, fmt.Sprintf("%s dangling; check All unused images for the other %s of unused tagged images.",
				engine.HumanBytes(danglingBytes), engine.HumanBytes(unused-danglingBytes)))
		}
	}
	if names := externalNames(ctrs); len(names) > 0 {
		shown := names
		more := ""
		if len(shown) > 4 {
			shown, more = names[:4], fmt.Sprintf(" and %d more", len(names)-4)
		}
		notes = append(notes, fmt.Sprintf("Held by %d external container%s, which prune leaves alone: %s%s (appjail-* are appjail jails' image sources; *-working-container are buildah builds in progress or leftovers)",
			len(names), map[bool]string{true: "", false: "s"}[len(names) == 1], strings.Join(shown, ", "), more))
	}
	images.Note = strings.Join(notes, " ")

	owned, running, reclaimableStopped := 0, 0, 0
	for _, c := range ctrs {
		if strings.EqualFold(c.State, "storage") {
			continue
		}
		owned++
		if strings.EqualFold(c.State, "running") {
			running++
		} else if c.Labels["io.daemonless.fjord.persistent"] != "true" {
			reclaimableStopped++
		}
	}
	containers := engine.DiskRow{
		Type: "Containers", Total: owned, Active: running,
		Size: "-", Reclaimable: fmt.Sprintf("%d stopped", reclaimableStopped), RawReclaimable: int64(reclaimableStopped),
	}
	volActive := len(vols) - len(dangling)
	if volActive < 0 {
		volActive = 0
	}
	volumes := engine.DiskRow{
		Type: "Local Volumes", Total: len(vols), Active: volActive,
		Size: "-", Reclaimable: fmt.Sprintf("%d unused", len(dangling)), RawReclaimable: int64(len(dangling)),
	}
	rows := []engine.DiskRow{images, containers, volumes}
	if b != nil && ctrErr == nil && volErr == nil && dangErr == nil {
		saved := make([]engine.DiskRow, len(rows))
		copy(saved, rows)
		b.dfCache.mu.Lock()
		b.dfCache.rows = saved
		b.dfCache.fetched = time.Now()
		b.dfCache.mu.Unlock()
	}
	return rows, nil
}

func isDanglingImage(names []string) bool {
	for _, n := range names {
		n = strings.TrimSpace(n)
		if n != "" && n != "<none>:<none>" && !strings.HasSuffix(n, ":<none>") {
			return false
		}
	}
	return true
}

// listViaSocketOrCLI queries the libpod Unix socket first so DiskUsage avoids
// spawning 4 CLI processes that contend with podman.sock for containers/storage
// locks on hosts with hundreds of ZFS image layers; falls back to the CLI when
// no socket is listening (e.g. CLI-shimmed tests).
func (b *Backend) listViaSocketOrCLI(ctx context.Context, sockURL string, v any, cliArgs ...string) error {
	if b != nil && b.http != nil {
		if req, err := http.NewRequestWithContext(ctx, http.MethodGet, sockURL, nil); err == nil {
			if resp, err := b.http.Do(req); err == nil {
				defer resp.Body.Close()
				if resp.StatusCode == http.StatusOK {
					return json.NewDecoder(resp.Body).Decode(v)
				}
			}
		}
	}
	return listJSON(ctx, v, cliArgs...)
}

// listJSON runs `podman <args>` and decodes its JSON output into v.
func listJSON(ctx context.Context, v any, args ...string) error {
	cmd := exec.CommandContext(ctx, "podman", args...)
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	if err != nil {
		if msg := bestErrorLine(stderr.String()); msg != "" {
			return fmt.Errorf("%s", msg)
		}
		return err
	}
	return json.Unmarshal(out, v)
}

// psEntry is the slice of `podman ps --format json` DiskUsage and Prune need.
type psEntry struct {
	Names    []string
	ID       string `json:"Id"`
	State    string
	Networks []string
	Labels   map[string]string
}

func (c psEntry) isAppJailBacked(protected map[string]bool) bool {
	for _, n := range c.Names {
		clean := strings.TrimPrefix(n, "/")
		if strings.HasPrefix(clean, "appjail-") || protected[clean] {
			return true
		}
	}
	return false
}

func (c psEntry) isWorkingContainer() bool {
	for _, n := range c.Names {
		clean := strings.TrimPrefix(n, "/")
		if strings.HasSuffix(clean, "-working-container") {
			return true
		}
	}
	return false
}

// appJailProtectedContainers returns the buildah container names backing every
// AppJail OCI jail on the host so prune never destroys custom-named jail roots.
func appJailProtectedContainers(ctx context.Context) (map[string]bool, bool) {
	if _, err := exec.LookPath("appjail"); err != nil {
		return nil, true
	}
	out, err := exec.CommandContext(ctx, "appjail", "jail", "list", "-HIpt", "name", "is_container").Output()
	if err != nil {
		return nil, false
	}
	protected := map[string]bool{}
	for _, line := range strings.Split(strings.TrimSpace(string(out)), "\n") {
		fields := strings.Fields(line)
		if len(fields) < 2 {
			continue
		}
		jailName, isCtr := fields[0], strings.ToLower(fields[1])
		if isCtr != "1" && isCtr != "yes" && isCtr != "true" {
			continue
		}
		protected["appjail-"+jailName] = true
		if cnameOut, cerr := exec.CommandContext(ctx, "appjail", "oci", "get-container-name", jailName).Output(); cerr == nil {
			if cname := strings.TrimSpace(string(cnameOut)); cname != "" {
				protected[cname] = true
			}
		} else {
			return nil, false
		}
	}
	return protected, true
}

// externalNames names the storage containers podman doesn't own (state
// "storage": buildah working containers, appjail's OCI jails, orphaned
// records). Their images count as active, and none of the prune commands
// touch appjail-* jail roots.
func externalNames(list []psEntry) []string {
	var names []string
	for _, c := range list {
		if !strings.EqualFold(c.State, "storage") {
			continue
		}
		name := c.ID
		if len(name) > 12 {
			name = name[:12]
		}
		if len(c.Names) > 0 && c.Names[0] != "" {
			name = c.Names[0]
		}
		names = append(names, name)
	}
	return names
}

func podmanPruneArgs(sock string, args ...string) []string {
	if os.Getenv("CONTAINER_HOST") == "" && sock != "" {
		if c, err := net.DialTimeout("unix", sock, 200*time.Millisecond); err == nil {
			_ = c.Close()
			return append([]string{"--remote", "--url", "unix://" + sock}, args...)
		}
	}
	return args
}

func (b *Backend) imageTotalBytes(ctx context.Context) (int64, bool) {
	var imgs []diskImageEntry
	if err := b.listViaSocketOrCLI(ctx, "http://d/v4.0.0/libpod/images/json", &imgs, "images", "--format", "json"); err != nil {
		return 0, false
	}
	var sum int64
	seen := make(map[string]bool, len(imgs))
	for _, im := range imgs {
		if im.ID != "" {
			if seen[im.ID] {
				continue
			}
			seen[im.ID] = true
		}
		sum += im.Size
	}
	return sum, true
}

var reclaimedRe = regexp.MustCompile(`(?i)Total reclaimed space:\s*(.+)`)

// PruneCapabilities: podman can prune every category.
// Capabilities: podman mounts nfs:// / smb:// folders as named volumes.
func (b *Backend) Capabilities() engine.Capabilities {
	return engine.Capabilities{RemoteVolumes: true, NetworkNote: b.networkNote(), NetworkRemove: true, UpdateServices: true, UpdateDependents: true, PinServices: true,
		RestartPolicies: []string{"unless-stopped", "always", "on-failure", "no"}, RestartOnExit: true, LinuxCompat: runtime.GOOS == "freebsd", PersistentJails: true}
}

func (b *Backend) PruneCapabilities() engine.PruneCapabilities {
	return engine.PruneCapabilities{Containers: true, Images: true, AllImages: true, Volumes: true, Networks: true, Build: true}
}

// Prune reclaims space with the podman CLI (routed through podman.sock when
// live so daemon and CLI storage views stay in sync without cold ZFS layer
// scans). AppJail OCI jails ("appjail-*") share containers/storage as external
// Buildah containers, so Build cleanup removes only non-appjail external build
// containers instead of running `podman system prune --build` blindly.
func (b *Backend) Prune(ctx context.Context, opts engine.PruneOptions) (engine.PruneReport, error) {
	defer b.InvalidateDiskUsage()
	var out strings.Builder
	var errs []string
	sock := ""
	if b != nil {
		sock = b.sock
	}
	if sock == "" {
		sock = socketPath()
	}

	beforeBytes, haveBefore := b.imageTotalBytes(ctx)

	runPodman := func(args ...string) {
		fmt.Fprintf(&out, "$ podman %s\n", strings.Join(args, " "))
		o, err := exec.CommandContext(ctx, "podman", podmanPruneArgs(sock, args...)...).CombinedOutput()
		out.Write(o)
		if err != nil {
			msg := strings.TrimSpace(string(o))
			if msg == "" {
				msg = err.Error()
			}
			errs = append(errs, fmt.Sprintf("podman %s: %s", args[0], firstNonEmptyLine(msg)))
			fmt.Fprintf(&out, "[error] %v\n", err)
		}
		out.WriteString("\n")
	}

	if opts.Containers {
		runPodman("container", "prune", "-f", "--filter", "label!=io.daemonless.fjord.persistent=true")
	}
	if opts.Build {
		b.pruneBuildLeftovers(ctx, sock, &out, &errs)
	}
	if opts.Images || opts.AllImages {
		if opts.AllImages {
			runPodman("image", "prune", "-a", "-f")
		} else {
			runPodman("image", "prune", "-f")
		}
	}
	if opts.Networks {
		b.pruneUnusedComposeNetworks(ctx, sock, opts.KeepNetworks, opts.KeepProjects, &out, &errs)
	}
	if opts.Volumes {
		runPodman("volume", "prune", "-f")
	}

	if len(errs) > 0 {
		return engine.PruneReport{Output: out.String()}, fmt.Errorf("%s", strings.Join(errs, "; "))
	}

	reclaimed := ""
	for _, m := range reclaimedRe.FindAllStringSubmatch(out.String(), -1) {
		if v := strings.TrimSpace(m[1]); v != "" && v != "0B" {
			reclaimed = v
		}
	}
	if reclaimed == "" && haveBefore {
		if afterBytes, ok := b.imageTotalBytes(ctx); ok && beforeBytes > afterBytes {
			reclaimed = engine.HumanBytes(beforeBytes - afterBytes)
		}
	}
	return engine.PruneReport{Reclaimed: reclaimed, Output: out.String()}, nil
}

func (b *Backend) pruneBuildLeftovers(ctx context.Context, _ string, out *strings.Builder, errs *[]string) {
	if _, err := exec.LookPath("buildah"); err != nil {
		out.WriteString("buildah is not installed; skipping build working container cleanup\n\n")
		return
	}
	protected, ok := appJailProtectedContainers(ctx)
	if !ok {
		out.WriteString("skipping build working container cleanup because AppJail OCI jail containers could not be listed\n\n")
		return
	}
	var ctrs []psEntry
	if err := b.listViaSocketOrCLI(ctx, "http://d/v4.0.0/libpod/containers/json?all=true&external=true", &ctrs, "ps", "-a", "--external", "--format", "json"); err != nil {
		*errs = append(*errs, "list build containers: "+firstNonEmptyLine(err.Error()))
		fmt.Fprintf(out, "[error] %v\n\n", err)
		return
	}
	var buildIDs []string
	for _, c := range ctrs {
		if !strings.EqualFold(c.State, "storage") {
			continue
		}
		if c.isAppJailBacked(protected) || !c.isWorkingContainer() {
			continue
		}
		if c.ID != "" {
			buildIDs = append(buildIDs, c.ID)
		}
	}
	if len(buildIDs) == 0 {
		out.WriteString("no idle *-working-container build leftovers to remove (AppJail containers are kept)\n\n")
		return
	}
	for _, id := range buildIDs {
		fmt.Fprintf(out, "$ buildah rm %s\n", id)
		o, err := exec.CommandContext(ctx, "buildah", "rm", id).CombinedOutput()
		out.Write(o)
		if err != nil {
			msg := strings.TrimSpace(string(o))
			if msg == "" {
				msg = err.Error()
			}
			*errs = append(*errs, "buildah rm: "+firstNonEmptyLine(msg))
			fmt.Fprintf(out, "[error] %v\n", err)
		}
		out.WriteString("\n")
	}
}

// pruneUnusedComposeNetworks removes only orphaned compose-created private
// networks (never user-created LAN/macvlan/epair networks or networks referenced
// by any saved stack or existing container).
func (b *Backend) pruneUnusedComposeNetworks(ctx context.Context, sock string, keepNetworks, keepProjects []string, out *strings.Builder, errs *[]string) {
	var nets []libpodNetwork
	if err := b.listViaSocketOrCLI(ctx, "http://d/v4.0.0/libpod/networks/json", &nets, "network", "ls", "--format", "json"); err != nil {
		*errs = append(*errs, "list networks: "+firstNonEmptyLine(err.Error()))
		fmt.Fprintf(out, "[error] %v\n\n", err)
		return
	}
	var ctrs []psEntry
	if err := b.listViaSocketOrCLI(ctx, "http://d/v4.0.0/libpod/containers/json?all=true", &ctrs, "ps", "-a", "--format", "json"); err != nil {
		*errs = append(*errs, "list containers: "+firstNonEmptyLine(err.Error()))
		fmt.Fprintf(out, "[error] %v\n\n", err)
		return
	}
	keepNet := map[string]bool{
		"podman": true,
		"bridge": true,
		"host":   true,
		"none":   true,
	}
	for _, n := range keepNetworks {
		if n != "" {
			keepNet[n] = true
		}
	}
	for _, c := range ctrs {
		for _, n := range c.Networks {
			if n != "" {
				keepNet[n] = true
			}
		}
	}
	keepProj := map[string]bool{}
	for _, p := range keepProjects {
		if p != "" {
			keepProj[p] = true
		}
	}
	removed := 0
	for _, n := range nets {
		if n.Name == "" || keepNet[n.Name] {
			continue
		}
		if _, registered := hostnet.Get(n.Name); registered {
			continue
		}
		proj := n.Labels["com.docker.compose.project"]
		if proj == "" {
			proj = n.Labels["io.podman.compose.project"]
		}
		isComposePrivate := proj != "" || (strings.HasSuffix(n.Name, "_default") && strings.EqualFold(n.Driver, "bridge"))
		if !isComposePrivate {
			continue
		}
		if proj != "" && keepProj[proj] {
			continue
		}
		if strings.HasSuffix(n.Name, "_default") && keepProj[strings.TrimSuffix(n.Name, "_default")] {
			continue
		}
		args := []string{"network", "rm", n.Name}
		fmt.Fprintf(out, "$ podman %s\n", strings.Join(args, " "))
		o, err := exec.CommandContext(ctx, "podman", podmanPruneArgs(sock, args...)...).CombinedOutput()
		out.Write(o)
		if err != nil {
			msg := strings.TrimSpace(string(o))
			if msg == "" {
				msg = err.Error()
			}
			*errs = append(*errs, fmt.Sprintf("podman network rm %s: %s", n.Name, firstNonEmptyLine(msg)))
			fmt.Fprintf(out, "[error] %v\n", err)
		} else {
			removed++
		}
		out.WriteString("\n")
	}
	if removed == 0 {
		out.WriteString("no unused compose private networks to remove\n\n")
	}
}

func firstNonEmptyLine(s string) string {
	for _, line := range strings.Split(s, "\n") {
		if line = strings.TrimSpace(line); line != "" {
			return line
		}
	}
	return s
}

func bestErrorLine(s string) string {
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
