package appjail

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"os/exec"
	"strconv"
	"strings"

	"github.com/daemonless/fjord/pkg/engine"
)

// Storage on the appjail engine is buildah's: OCI images plus the working
// containers builds leave behind. Jails are never touched here (they are the
// stacks), and appjail has no volumes or networks of its own to prune.

func (b *Backend) PruneCapabilities() engine.PruneCapabilities {
	return engine.PruneCapabilities{Images: true, Build: true}
}

// Capabilities: appjail has no remote-volume support -- FreeBSD's smbfs is
// SMB1-only and the OCI path doesn't mount nfs:// / smb:// folders.
func (b *Backend) Capabilities() engine.Capabilities {
	return engine.Capabilities{
		RemoteVolumes: false,
		NetworkRemove: true,
		// A subset, yes; pins and rollback, not yet: director never reads
		// the compose they are written in.
		UpdateServices: true,
		// Pins reach the jails through the director (fjord writes the image
		// into from: or the tag argument), and a rebuilt jail keeps its
		// address on its own (netlab 2026-10-17: DHCP and virtualnet).
		PinServices:    true,
		KeepsAddresses: true,
		// Boot only: a jail stays up after its app exits (persist, which its
		// start needs), so nothing can tell it to come back. fjord's start on
		// boot follows these.
		RestartPolicies: []string{"unless-stopped", "always", "no"},
		LinuxCompat:     true,
		PersistentJails: true,
		NativeReleases:  true,
	}
}

// StoreSMBCredentials is unsupported on appjail (see Capabilities).
func (b *Backend) StoreSMBCredentials(server, username, password string) error {
	return fmt.Errorf("the appjail engine does not support SMB volumes")
}

// buildah prints sizes as humanized strings ("730 MB"); parse them back to bytes.
type buildahImage struct {
	ID    string   `json:"id"`
	Names []string `json:"names"`
	Size  string   `json:"size"`
}

func (im buildahImage) bytes() int64 { return parseHumanBytes(im.Size) }

var unitBytes = map[string]float64{"b": 1, "kb": 1e3, "mb": 1e6, "gb": 1e9, "tb": 1e12, "kib": 1 << 10, "mib": 1 << 20, "gib": 1 << 30, "tib": 1 << 40}

// parseHumanBytes reads "730 MB", "1.2GB", "512 B", "3.5 GiB"; 0 when unparseable.
func parseHumanBytes(s string) int64 {
	s = strings.TrimSpace(strings.ToLower(s))
	i := strings.LastIndexAny(s, "0123456789.")
	if i < 0 {
		return 0
	}
	num, unit := strings.TrimSpace(s[:i+1]), strings.TrimSpace(s[i+1:])
	f, err := strconv.ParseFloat(num, 64)
	if err != nil {
		return 0
	}
	mult, ok := unitBytes[unit]
	if !ok {
		return 0
	}
	return int64(f * mult)
}

func (b *Backend) DiskUsage(ctx context.Context) ([]engine.DiskRow, error) {
	cmd := exec.CommandContext(ctx, "buildah", "images", "--json")
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	if err != nil {
		if msg := bestErrorLine(stderr.String()); msg != "" {
			return nil, fmt.Errorf("buildah images: %s", msg)
		}
		return nil, fmt.Errorf("buildah images: %w", err)
	}
	var images []buildahImage
	if err := json.Unmarshal(out, &images); err != nil {
		return nil, fmt.Errorf("parse buildah images: %w", err)
	}
	rows := []engine.DiskRow{imageRow(images)}

	ctrs := buildahContainers(ctx)
	leftovers := 0
	for _, c := range ctrs {
		if !c.jailBacked() {
			leftovers++
		}
	}
	rows = append(rows, engine.DiskRow{
		Type: "Build containers", Total: len(ctrs), Active: len(ctrs) - leftovers,
		Size: "-", Reclaimable: fmt.Sprintf("%d", leftovers),
		RawReclaimable: int64(leftovers),
		Note:           "appjail-* containers are the image source of a jail and stay; only *-working-container build leftovers are reclaimable",
	})
	return rows, nil
}

// buildahContainer is one row of `buildah containers --json`.
type buildahContainer struct {
	ID            string `json:"id"`
	ContainerName string `json:"containername"`
	ImageName     string `json:"imagename"`
}

// jailBacked reports whether a buildah container is an appjail OCI jail's
// image source (appjail names them "appjail-<jail>"). Removing one takes the
// running jail's root filesystem with it, so prune must never touch these.
func (c buildahContainer) jailBacked() bool {
	return strings.HasPrefix(c.ContainerName, "appjail-")
}

func buildahContainers(ctx context.Context) []buildahContainer {
	out, err := exec.CommandContext(ctx, "buildah", "containers", "--json").Output()
	if err != nil {
		return nil
	}
	var ctrs []buildahContainer
	_ = json.Unmarshal(out, &ctrs)
	return ctrs
}

// imageRow sums buildah images; untagged (dangling) ones are the reclaimable part.
func imageRow(images []buildahImage) engine.DiskRow {
	var total, dangling int64
	var n, nd int
	for _, im := range images {
		n++
		sz := im.bytes()
		total += sz
		if len(im.Names) == 0 {
			nd++
			dangling += sz
		}
	}
	pct := ""
	if total > 0 {
		pct = fmt.Sprintf(" (%d%%)", dangling*100/total)
	}
	return engine.DiskRow{
		Type: "Images", Total: n, Active: n - nd,
		Size: engine.HumanBytes(total), Reclaimable: engine.HumanBytes(dangling) + pct, RawReclaimable: dangling,
	}
}

// bestErrorLine picks the actual error line from command stderr, skipping
// preceding warning lines like logrus `level=warning`.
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

func (b *Backend) Prune(ctx context.Context, opts engine.PruneOptions) (engine.PruneReport, error) {
	var out strings.Builder
	run := func(args ...string) {
		fmt.Fprintf(&out, "$ buildah %s\n", strings.Join(args, " "))
		o, err := exec.CommandContext(ctx, "buildah", args...).CombinedOutput()
		out.Write(o)
		if err != nil {
			fmt.Fprintf(&out, "[warn] %v\n", err)
		}
		out.WriteString("\n")
	}
	var before int64
	if rows, err := b.DiskUsage(ctx); err == nil && len(rows) > 0 {
		before = rows[0].RawReclaimable
	}
	if opts.Build {
		// Never `rm --all`: that includes the appjail-* containers backing
		// running jails. Remove only genuine build leftovers, one by one.
		removed := 0
		for _, c := range buildahContainers(ctx) {
			if c.jailBacked() {
				continue
			}
			run("rm", c.ID)
			removed++
		}
		if removed == 0 {
			out.WriteString("no build leftovers to remove (appjail-* containers belong to jails and are kept)\n\n")
		}
	}
	if opts.Images || opts.AllImages {
		run("rmi", "--prune") // untagged only; tagged images stay for the jails that reference them
	}
	reclaimed := ""
	if before > 0 {
		reclaimed = engine.HumanBytes(before)
	}
	return engine.PruneReport{Reclaimed: reclaimed, Output: out.String()}, nil
}
