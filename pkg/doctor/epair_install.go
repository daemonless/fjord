package doctor

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"time"
)

// The cni-epair plugin fjord installs, pinned by version and checksum. It is
// not in the FreeBSD ports tree, so fjord offers to put it in place itself;
// fjordd runs as root, so what it writes must be exactly this file.
// Bump all three together when a new cni-epair is released.
var (
	epairVersion = "v1.2.1"
	epairSHA256  = "78fd96fce1f021d8f828cf76715d80bbcf45712657a3218749f63c89bd8ef718"
	epairURL     = "https://raw.githubusercontent.com/daemonless/cni-epair/" + epairVersion + "/epair"
	epairDest    = "/usr/local/libexec/cni/epair"
	epairService = func(ctx context.Context, w io.Writer, args ...string) error {
		cmd := exec.CommandContext(ctx, "service", args...)
		if w != nil {
			cmd.Stdout = w
			cmd.Stderr = w
		}
		return cmd.Run()
	}
)

// installEpair downloads the pinned plugin, checks it byte for byte against
// its checksum, and moves it into place in one rename: a failed or tampered
// download never replaces a working plugin.
func installEpair(ctx context.Context, w io.Writer) error {
	ctx, cancel := context.WithTimeout(ctx, 60*time.Second)
	defer cancel()
	fmt.Fprintf(w, "$ fetch -o %s %s\n", epairDest, epairURL)
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, epairURL, nil)
	if err != nil {
		return err
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return fmt.Errorf("download cni-epair %s: %w", epairVersion, err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("download cni-epair %s: %s", epairVersion, resp.Status)
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return fmt.Errorf("download cni-epair %s: %w", epairVersion, err)
	}
	sum := sha256.Sum256(body)
	if got := hex.EncodeToString(sum[:]); got != epairSHA256 {
		return fmt.Errorf("cni-epair %s did not match its checksum (got %s) -- not installed", epairVersion, got)
	}
	fmt.Fprintf(w, "%d bytes, sha256 %s: matches %s\n$ chmod 755 %s\n", len(body), epairSHA256, epairVersion, epairDest)
	dir := filepath.Dir(epairDest)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(dir, ".epair-*")
	if err != nil {
		return err
	}
	defer os.Remove(tmp.Name()) // a no-op once renamed
	if _, err := tmp.Write(body); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Chmod(0o755); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	if err := os.Rename(tmp.Name(), epairDest); err != nil {
		return err
	}
	// podman_service validates CNI conflists when they change or when it starts;
	// conflists written before cni-epair existed stay unloaded until restart.
	if epairDest == "/usr/local/libexec/cni/epair" {
		if err := restartPodmanServiceIfRunning(ctx, w); err != nil {
			return err
		}
	}
	return nil
}

// restartPodmanServiceIfRunning restarts podman_service when it is currently
// running, verifies it came back up, and runs `service podman_service start`
// if restart left it stopped.
func restartPodmanServiceIfRunning(ctx context.Context, w io.Writer) error {
	if epairService(ctx, nil, "podman_service", "status") != nil {
		return nil
	}
	fmt.Fprintln(w, "$ service podman_service restart")
	_ = epairService(ctx, w, "podman_service", "restart")
	if epairService(ctx, nil, "podman_service", "status") == nil {
		return nil
	}
	fmt.Fprintln(w, "$ service podman_service start")
	if err := epairService(ctx, w, "podman_service", "start"); err != nil {
		return fmt.Errorf("podman_service did not stay running after restart: %w", err)
	}
	if err := epairService(ctx, nil, "podman_service", "status"); err != nil {
		return fmt.Errorf("podman_service is still stopped after start: %w", err)
	}
	return nil
}

// epairCommands is what installEpair does, as the commands a person would
// type: fjordd does the same in Go, and refuses a download that does not
// match the pinned checksum.
func epairCommands() []string {
	return []string{
		"fetch -o " + epairDest + " " + epairURL,
		"# refused unless its sha256 is " + epairSHA256,
		"chmod 755 " + epairDest,
	}
}
