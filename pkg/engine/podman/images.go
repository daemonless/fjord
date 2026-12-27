package podman

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"runtime"
	"slices"
	"sort"
	"strings"

	composepkg "github.com/daemonless/fjord/pkg/compose"
	"github.com/daemonless/fjord/pkg/engine"
	"github.com/daemonless/fjord/pkg/stack"
)

// ImageRepoDigests inspects a locally-present image via the libpod REST API and
// returns its RepoDigests ("repo@sha256:..."). An image that isn't pulled yields
// an empty slice (404), not an error, so update detection can report "unknown".
func (b *Backend) ImageRepoDigests(ctx context.Context, ref string) ([]string, error) {
	u := "http://d/v4.0.0/libpod/images/" + url.PathEscape(ref) + "/json"
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
	if err != nil {
		return nil, err
	}
	resp, err := b.http.Do(req)
	if err != nil {
		return nil, fmt.Errorf("libpod images inspect: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode == http.StatusNotFound {
		return nil, nil // image not present locally
	}
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("libpod images inspect: unexpected status %s", resp.Status)
	}
	data, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, err
	}
	var out struct {
		RepoDigests []string `json:"RepoDigests"`
	}
	if err := json.Unmarshal(data, &out); err != nil {
		return nil, fmt.Errorf("decode image inspect: %w", err)
	}
	return out.RepoDigests, nil
}

// ImageVersion is a locally-present image's org.opencontainers.image.version
// label: the running image's version when the registry no longer has it.
// Not pulled -> "", nil.
func (b *Backend) ImageVersion(ctx context.Context, ref string) (string, error) {
	u := "http://d/v4.0.0/libpod/images/" + url.PathEscape(ref) + "/json"
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
	if err != nil {
		return "", err
	}
	resp, err := b.http.Do(req)
	if err != nil {
		return "", fmt.Errorf("libpod images inspect: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode == http.StatusNotFound {
		return "", nil
	}
	if resp.StatusCode != http.StatusOK {
		return "", fmt.Errorf("libpod images inspect: unexpected status %s", resp.Status)
	}
	var out struct {
		Labels map[string]string `json:"Labels"`
		Config struct {
			Labels map[string]string `json:"Labels"`
		} `json:"Config"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
		return "", fmt.Errorf("decode image inspect: %w", err)
	}
	const key = "org.opencontainers.image.version"
	if v := out.Labels[key]; v != "" {
		return v, nil
	}
	return out.Config.Labels[key], nil
}

// ImageExposedPorts returns a locally-present image's EXPOSE entries as
// "port/proto" keys ("5432/tcp"). Not pulled yet -> nil, nil. Pre-flight uses
// it for network_mode: host services, whose ports never appear in `ports:`.
func (b *Backend) ImageExposedPorts(ctx context.Context, ref string) ([]string, error) {
	u := "http://d/v4.0.0/libpod/images/" + url.PathEscape(ref) + "/json"
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
	if err != nil {
		return nil, err
	}
	resp, err := b.http.Do(req)
	if err != nil {
		return nil, fmt.Errorf("libpod images inspect: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode == http.StatusNotFound {
		return nil, nil
	}
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("libpod images inspect: unexpected status %s", resp.Status)
	}
	var out struct {
		Config struct {
			ExposedPorts map[string]struct{} `json:"ExposedPorts"`
		} `json:"Config"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
		return nil, fmt.Errorf("decode image inspect: %w", err)
	}
	keys := make([]string, 0, len(out.Config.ExposedPorts))
	for k := range out.Config.ExposedPorts {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys, nil
}

// RunningImages reports the image each of the stack's containers was created
// from, keyed to its compose service by podman-compose's service label.
//
// The digest comes from the CONTAINER (ImageDigest), not from the image. A
// pull that moves a tag strips the old image's RepoDigests entirely, so asking
// the image what it was pulled as stops working exactly when it matters.
func (b *Backend) RunningImages(ctx context.Context, s *stack.Stack) ([]engine.RunningImage, error) {
	cs, err := b.listStackContainers(ctx, s.Name)
	if err != nil {
		return nil, err
	}
	var out []engine.RunningImage
	seen := map[string]bool{}
	for _, c := range cs {
		svc := composeService(c.Labels)
		if svc == "" || seen[svc] {
			continue // one container per service answers for it
		}
		id, ref, digest, err := b.containerImage(ctx, c.ID)
		if err != nil {
			return nil, err
		}
		seen[svc] = true
		digests := []string{}
		if digest != "" {
			digests = append(digests, digest)
		}
		if repo, err := b.ImageRepoDigests(ctx, id); err == nil {
			for _, d := range repo {
				if at := strings.LastIndex(d, "@"); at >= 0 && d[at+1:] != digest {
					digests = append(digests, d[at+1:])
				}
			}
		}
		out = append(out, engine.RunningImage{Service: svc, ImageID: id, Ref: ref, Digest: digest, Digests: digests})
	}
	return out, nil
}

// containerImage is a container's image ID, the ref it was created from, and
// the digest that ref was pulled as.
func (b *Backend) containerImage(ctx context.Context, id string) (imageID, ref, digest string, err error) {
	u := "http://d/v4.0.0/libpod/containers/" + url.PathEscape(id) + "/json"
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
	if err != nil {
		return "", "", "", err
	}
	resp, err := b.http.Do(req)
	if err != nil {
		return "", "", "", fmt.Errorf("libpod containers inspect: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode == http.StatusNotFound {
		return "", "", "", nil // removed between list and inspect
	}
	if resp.StatusCode != http.StatusOK {
		return "", "", "", fmt.Errorf("libpod containers inspect: unexpected status %s", resp.Status)
	}
	var out struct {
		Image       string `json:"Image"`
		ImageName   string `json:"ImageName"`
		ImageDigest string `json:"ImageDigest"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
		return "", "", "", fmt.Errorf("decode container inspect: %w", err)
	}
	return out.Image, out.ImageName, out.ImageDigest, nil
}

// ImagePlatform is a locally-present image's "os/arch" ("freebsd/amd64").
// Not pulled yet -> "", nil.
func (b *Backend) ImagePlatform(ctx context.Context, ref string) (string, error) {
	u := "http://d/v4.0.0/libpod/images/" + url.PathEscape(ref) + "/json"
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
	if err != nil {
		return "", err
	}
	resp, err := b.http.Do(req)
	if err != nil {
		return "", fmt.Errorf("libpod images inspect: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode == http.StatusNotFound {
		return "", nil
	}
	if resp.StatusCode != http.StatusOK {
		return "", fmt.Errorf("libpod images inspect: unexpected status %s", resp.Status)
	}
	var out struct {
		Os           string `json:"Os"`
		Architecture string `json:"Architecture"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
		return "", fmt.Errorf("decode image inspect: %w", err)
	}
	if out.Os == "" {
		return "", nil
	}
	return out.Os + "/" + out.Architecture, nil
}

// hostPlatform is this host as an image names it.
func hostPlatform() string { return runtime.GOOS + "/" + runtime.GOARCH }

// normalizeDeclaredPlatform expands bare OS platforms like "linux" or "freebsd"
// to "<os>/<goarch>" so comparisons with ImagePlatform ("os/arch") match.
func normalizeDeclaredPlatform(goarch, declared string) string {
	p := strings.ToLower(strings.TrimSpace(declared))
	if p == "" {
		return ""
	}
	if !strings.Contains(p, "/") {
		return p + "/" + goarch
	}
	return p
}

// expectedPlatform returns the platform a pulled image must match on goos/goarch.
// On FreeBSD, a service declaring platform: linux/<goarch> (or bare linux) runs
// via Linuxulator and expects that platform; any other declared platform still
// falls back to the host platform so wrong-arch images are refused.
func expectedPlatform(goos, goarch, declared string) string {
	host := goos + "/" + goarch
	norm := normalizeDeclaredPlatform(goarch, declared)
	if norm != "" && (norm == host || (goos == "freebsd" && norm == "linux/"+goarch)) {
		return norm
	}
	return host
}

// wrongPlatform says which of a stack's services (all when none are named)
// have a pulled image built for another platform, as "[error]" lines: podman
// pulls such an image with one WARNING and creates a container that cannot
// run. Empty when every image fits or is not pulled yet.
func (b *Backend) wrongPlatform(ctx context.Context, s *stack.Stack, services []string) []string {
	var out []string
	for _, svc := range composepkg.ParseServices(s.Compose, s.EnvMap()) {
		if len(services) > 0 && !slices.Contains(services, svc.Name) {
			continue
		}
		p, err := b.ImagePlatform(ctx, svc.Image)
		want := expectedPlatform(runtime.GOOS, runtime.GOARCH, svc.Platform)
		if err != nil || p == "" || p == want {
			continue
		}
		out = append(out, fmt.Sprintf("[error] %s: %s is built for %s; expected %s, so it cannot run here",
			svc.Name, svc.Image, p, want))
	}
	return out
}

type pullTarget struct {
	image    string
	platform string
}

func (b *Backend) missingPullTargets(ctx context.Context, s *stack.Stack, services []string) ([]pullTarget, []string) {
	var missing []pullTarget
	var missingImages []string
	for _, svc := range composepkg.ParseServices(s.Compose, s.EnvMap()) {
		if len(services) > 0 && !slices.Contains(services, svc.Name) || svc.Image == "" || svc.Built {
			continue
		}
		p, err := b.ImagePlatform(ctx, svc.Image)
		if err != nil {
			continue
		}
		wantPlat := normalizeDeclaredPlatform(runtime.GOARCH, svc.Platform)
		if p != "" && (wantPlat == "" || p == wantPlat) {
			continue
		}
		missing = append(missing, pullTarget{image: svc.Image, platform: wantPlat})
		missingImages = append(missingImages, svc.Image)
	}
	return missing, missingImages
}

// pullMissing pulls each of a stack's images (all services when none are
// named) that is not present yet (or present for a different platform than
// service.platform) -- what compose up would pull anyway, done first so the
// image can be looked at before the stack is touched. A pull that fails is
// left for compose up to report in its own words.
func (b *Backend) pullMissing(ctx context.Context, pw io.Writer, s *stack.Stack, services []string) error {
	missing, missingImages := b.missingPullTargets(ctx, s, services)
	if err := b.checkPullSpace(ctx, pw, missingImages, true); err != nil {
		return err
	}
	for _, t := range missing {
		seen := &lastBytes{}
		if err := b.pullNoticed(ctx, io.MultiWriter(pw, seen), s.Dir, t.image, t.platform); err != nil {
			fmt.Fprintf(pw, "\n[error] %s\n", pullFailure(seen.String(), t.image, err))
			return err
		}
	}
	return nil
}

// pullFailure says why img could not be pulled, from podman's own output.
func pullFailure(out, img string, err error) string {
	if why := pullError(out); why != "" {
		return why
	}
	// Older podman words the failure another way ("initializing source
	// docker://...: reading manifest ...: manifest unknown").
	return pullWhy(img, commandError(out, err))
}
