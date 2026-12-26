package podman

import (
	"bytes"
	"context"
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestWithPodmanPathIncludesLocalSbinAndBin(t *testing.T) {
	got := withPodmanPath([]string{"HOME=/root", "PATH=/sbin:/bin:/usr/sbin:/usr/bin"})
	var pathOut string
	for _, e := range got {
		if strings.HasPrefix(e, "PATH=") {
			pathOut = strings.TrimPrefix(e, "PATH=")
		}
	}
	if pathOut != "/sbin:/bin:/usr/sbin:/usr/bin:/usr/local/sbin:/usr/local/bin" {
		t.Fatalf("PATH = %q, want %q", pathOut, "/sbin:/bin:/usr/sbin:/usr/bin:/usr/local/sbin:/usr/local/bin")
	}

	emptyGot := withPodmanPath([]string{"HOME=/root"})
	if len(emptyGot) != 2 || emptyGot[1] != "PATH="+podmanLocalPATH {
		t.Fatalf("empty PATH env = %v", emptyGot)
	}
}

func TestStartPodmanContainerDnsnameFallbackAndPath(t *testing.T) {
	dir := t.TempDir()
	sock := filepath.Join(dir, "podman.sock")
	ln, err := net.Listen("unix", sock)
	if err != nil {
		t.Fatalf("listen unix socket: %v", err)
	}
	defer ln.Close()

	fakeBin := filepath.Join(dir, "bin")
	if err := os.MkdirAll(fakeBin, 0o755); err != nil {
		t.Fatal(err)
	}
	logFile := filepath.Join(dir, "calls.log")
	podmanScript := `#!/bin/sh
echo "ARGS:$*|PATH:$PATH" >> ` + logFile + `
case "$*" in
  --remote*)
    echo 'Error: plugin type="dnsname" failed (add): cni plugin dnsname failed: unable to locate dnsmasq in path' >&2
    exit 125
    ;;
esac
echo "$PATH" | grep -q '/usr/local/sbin' || exit 2
echo "$PATH" | grep -q '/usr/local/bin' || exit 2
exit 0
`
	if err := os.WriteFile(filepath.Join(fakeBin, "podman"), []byte(podmanScript), 0o755); err != nil {
		t.Fatal(err)
	}

	t.Setenv("CONTAINER_HOST", "")
	t.Setenv("FJORD_PODMAN_SOCKET", sock)
	t.Setenv("PATH", fakeBin+":/sbin:/bin:/usr/sbin:/usr/bin")

	var out bytes.Buffer
	if err := startPodmanContainer(context.Background(), "t-dnsname", &out); err != nil {
		t.Fatalf("startPodmanContainer failed: %v\noutput:\n%s", err, out.String())
	}
	calls, err := os.ReadFile(logFile)
	if err != nil {
		t.Fatal(err)
	}
	lines := strings.Split(strings.TrimSpace(string(calls)), "\n")
	if len(lines) != 2 {
		t.Fatalf("expected 2 podman calls (--remote then local), got %d:\n%s", len(lines), string(calls))
	}
	if !strings.Contains(lines[0], "--remote") || strings.Contains(lines[1], "--remote") {
		t.Fatalf("unexpected call sequence:\n%s", string(calls))
	}
	if !strings.Contains(lines[1], "/usr/local/sbin") || !strings.Contains(lines[1], "/usr/local/bin") {
		t.Fatalf("local fallback missing /usr/local/sbin or /usr/local/bin in PATH: %s", lines[1])
	}
}

func TestCNINetUsesDnsnameAndSkipsRemoteToAvoidIPAMLeak(t *testing.T) {
	confDir := t.TempDir()
	if err := os.WriteFile(filepath.Join(confDir, "p1.conflist"), []byte(`{"plugins":[{"type":"bridge"},{"type":"dnsname"}]}`), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(confDir, "ep1.conflist"), []byte(`{"plugins":[{"type":"epair"}]}`), 0o644); err != nil {
		t.Fatal(err)
	}
	if !cniNetUsesDnsname(confDir, "p1") {
		t.Fatal("expected p1 to detect dnsname plugin")
	}
	if cniNetUsesDnsname(confDir, "ep1") {
		t.Fatal("expected ep1 not to report dnsname plugin")
	}
	if cniNetUsesDnsname(confDir, "../bad") {
		t.Fatal("expected invalid network name to be rejected")
	}

	origConfDir := cniNetConfDir
	cniNetConfDir = confDir
	t.Cleanup(func() { cniNetConfDir = origConfDir })

	dir := t.TempDir()
	sock := filepath.Join(dir, "podman.sock")
	ln, err := net.Listen("unix", sock)
	if err != nil {
		t.Fatalf("listen unix socket: %v", err)
	}
	defer ln.Close()

	fakeBin := filepath.Join(dir, "bin")
	if err := os.MkdirAll(fakeBin, 0o755); err != nil {
		t.Fatal(err)
	}
	logFile := filepath.Join(dir, "calls.log")
	podmanScript := `#!/bin/sh
echo "ARGS:$*" >> ` + logFile + `
case "$*" in
  *inspect*)
    echo "p1"
    exit 0
    ;;
  --remote*start*)
    echo "should not have called --remote start for dnsname net" >&2
    exit 99
    ;;
esac
echo "$PATH" | grep -q '/usr/local/sbin' || exit 2
exit 0
`
	if err := os.WriteFile(filepath.Join(fakeBin, "podman"), []byte(podmanScript), 0o755); err != nil {
		t.Fatal(err)
	}

	t.Setenv("CONTAINER_HOST", "")
	t.Setenv("FJORD_PODMAN_SOCKET", sock)
	t.Setenv("PATH", fakeBin+":/sbin:/bin:/usr/sbin:/usr/bin")

	var out bytes.Buffer
	if err := startPodmanContainer(context.Background(), "t-cni-dns", &out); err != nil {
		t.Fatalf("startPodmanContainer failed: %v\noutput:\n%s", err, out.String())
	}
}
