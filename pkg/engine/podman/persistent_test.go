package podman

import (
	"bytes"
	"context"
	"crypto/rand"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/daemonless/fjord/pkg/engine"
	"github.com/daemonless/fjord/pkg/stack"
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

func TestJailStorageVFSReadOnlyNoPodmanMount(t *testing.T) {
	graphRoot := t.TempDir()
	layerID := "layer-abc123"
	layerDir := filepath.Join(graphRoot, "vfs", "dir", layerID)
	if err := os.MkdirAll(layerDir, 0o755); err != nil {
		t.Fatal(err)
	}
	payload := make([]byte, 8192)
	_, _ = rand.Read(payload)
	if err := os.WriteFile(filepath.Join(layerDir, "rootfs.bin"), payload, 0o644); err != nil {
		t.Fatal(err)
	}
	metaDir := filepath.Join(graphRoot, "vfs-containers")
	if err := os.MkdirAll(metaDir, 0o755); err != nil {
		t.Fatal(err)
	}
	meta := `[{"id":"cid-vfs-1","names":["vfsbox"],"layer":"` + layerID + `"}]`
	if err := os.WriteFile(filepath.Join(metaDir, "containers.json"), []byte(meta), 0o644); err != nil {
		t.Fatal(err)
	}

	// Fake podman binary that fails if mount or inspect --size is ever invoked.
	fakeBin := filepath.Join(t.TempDir(), "bin")
	if err := os.MkdirAll(fakeBin, 0o755); err != nil {
		t.Fatal(err)
	}
	callLog := filepath.Join(t.TempDir(), "podman.log")
	podmanScript := "#!/bin/sh\necho \"$*\" >> " + callLog + "\nexit 99\n"
	if err := os.WriteFile(filepath.Join(fakeBin, "podman"), []byte(podmanScript), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", fakeBin+":/bin:/usr/bin")

	engine.InvalidateJailStorage("vfsbox")
	b := &Backend{
		http: stubDoer(func(r *http.Request) (*http.Response, error) {
			switch r.URL.Path {
			case "/v4.0.0/libpod/containers/vfsbox/json":
				body := `{"Id":"cid-vfs-1","GraphDriver":{"Name":"vfs","Data":null}}`
				return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(body))}, nil
			case "/v4.0.0/libpod/info":
				body := `{"store":{"graphRoot":` + `"` + graphRoot + `"` + `}}`
				return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(body))}, nil
			default:
				t.Fatalf("unexpected request path %s", r.URL.Path)
				return nil, nil
			}
		}),
	}
	st, err := b.JailStorage(context.Background(), "vfsbox")
	if err != nil {
		t.Fatalf("JailStorage(vfsbox): %v", err)
	}
	if st == nil || st.Driver != "vfs" || st.Path != layerDir {
		t.Fatalf("unexpected JailStorage: %+v (want Path=%q)", st, layerDir)
	}
	if st.WritableBytes < 8192 || st.TotalBytes != st.WritableBytes {
		t.Fatalf("unexpected VFS sizes: writable=%d total=%d", st.WritableBytes, st.TotalBytes)
	}
	if raw, err := os.ReadFile(callLog); err == nil && strings.TrimSpace(string(raw)) != "" {
		t.Fatalf("JailStorage must not invoke podman CLI on VFS read path, got calls:\n%s", string(raw))
	}
}

func TestApplyJailConfigAllowAnnotationsAndCommitImageCleanup(t *testing.T) {
	dir := t.TempDir()
	fakeBin := filepath.Join(dir, "bin")
	if err := os.MkdirAll(fakeBin, 0o755); err != nil {
		t.Fatal(err)
	}
	logFile := filepath.Join(dir, "podman.log")
	prevCommitID := "sha256:111122223333444455556666777788889999aaaabbbbccccddddeeeeffff0000"
	baseImgID := "sha256:aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"

	podmanScript := `#!/bin/sh
echo "CALL:$*" >> ` + logFile + `
case "$1" in
  inspect)
    cat <<EOF
[{
  "Image": "${FAKE_CUR_IMAGE}",
  "State": {"Running": false},
  "Config": {
    "Cmd": ["/bin/sh", "-c", "sleep 86400"],
    "Annotations": {"org.freebsd.jail.allow.mlock": "true"}
  },
  "HostConfig": {
    "NetworkMode": "bridge",
    "RestartPolicy": {"Name": "unless-stopped"}
  },
  "Mounts": [],
  "NetworkSettings": {"Ports": {}, "Networks": {"podman": {}}}
}]
EOF
    exit 0
    ;;
  image)
    if [ "$2" = "inspect" ]; then
      if [ "$3" = "` + prevCommitID + `" ]; then
        printf '[{"Id":"%s","Labels":{"io.daemonless.fjord.jail-commit":"true"}}]\n' "` + prevCommitID + `"
      else
        printf '[{"Id":"%s","Labels":{}}]\n' "$3"
      fi
      exit 0
    fi
    ;;
  ps)
    printf '%s\n' "${FAKE_PS_IMAGE_IDS}"
    exit 0
    ;;
esac
exit 0
`
	if err := os.WriteFile(filepath.Join(fakeBin, "podman"), []byte(podmanScript), 0o755); err != nil {
		t.Fatal(err)
	}

	t.Setenv("CONTAINER_HOST", "")
	t.Setenv("FJORD_PODMAN_SOCKET", filepath.Join(dir, "missing.sock"))
	t.Setenv("PATH", fakeBin+":/bin:/usr/bin")

	st := &stack.Stack{
		Name: "jailbox",
		Compose: `services:
  jailbox:
    image: freebsd:15
    restart: unless-stopped
    annotations:
      org.freebsd.jail.allow.raw_sockets: "true"
      org.freebsd.jail.allow.mlock: "false"
`,
		State: &stack.State{PersistentJail: true, DesiredState: "stopped"},
	}

	// Case 1: Previous image carries jail-commit label and has 0 containers -> rmi called,
	// commit is labeled, and allow.raw_sockets (not allow.mlock) is passed to create.
	t.Setenv("FAKE_CUR_IMAGE", prevCommitID)
	t.Setenv("FAKE_PS_IMAGE_IDS", "sha256:deadbeef")
	var out bytes.Buffer
	b := &Backend{}
	if err := b.ApplyJailConfig(context.Background(), st, &out); err != nil {
		t.Fatalf("ApplyJailConfig case 1: %v\n%s", err, out.String())
	}
	log1, err := os.ReadFile(logFile)
	if err != nil {
		t.Fatal(err)
	}
	s1 := string(log1)
	if !strings.Contains(s1, "CALL:commit --change LABEL io.daemonless.fjord.jail-commit=true jailbox localhost/fjord-jail-save-jailbox:tmp") {
		t.Fatalf("commit missing jail-commit label:\n%s", s1)
	}
	if !strings.Contains(s1, "--annotation org.freebsd.jail.allow.raw_sockets=true") {
		t.Fatalf("create missing Compose allow.raw_sockets annotation:\n%s", s1)
	}
	if strings.Contains(s1, "org.freebsd.jail.allow.mlock=true") {
		t.Fatalf("create kept stale allow.mlock annotation despite Compose false:\n%s", s1)
	}
	if !strings.Contains(s1, "CALL:rmi "+prevCommitID) {
		t.Fatalf("expected cleanup rmi of previous labeled commit image:\n%s", s1)
	}

	// Case 2: Previous image is still referenced by another container -> rmi NOT called.
	_ = os.WriteFile(logFile, nil, 0o644)
	t.Setenv("FAKE_CUR_IMAGE", prevCommitID)
	t.Setenv("FAKE_PS_IMAGE_IDS", prevCommitID)
	out.Reset()
	if err := b.ApplyJailConfig(context.Background(), st, &out); err != nil {
		t.Fatalf("ApplyJailConfig case 2: %v\n%s", err, out.String())
	}
	log2, _ := os.ReadFile(logFile)
	if strings.Contains(string(log2), "CALL:rmi "+prevCommitID) {
		t.Fatalf("must not rmi previous commit image while another container still uses it:\n%s", string(log2))
	}

	// Case 3: Previous image is an unlabeled base image -> rmi NOT called.
	_ = os.WriteFile(logFile, nil, 0o644)
	t.Setenv("FAKE_CUR_IMAGE", baseImgID)
	t.Setenv("FAKE_PS_IMAGE_IDS", "")
	out.Reset()
	if err := b.ApplyJailConfig(context.Background(), st, &out); err != nil {
		t.Fatalf("ApplyJailConfig case 3: %v\n%s", err, out.String())
	}
	log3, _ := os.ReadFile(logFile)
	if strings.Contains(string(log3), "CALL:rmi "+baseImgID) {
		t.Fatalf("must not rmi unlabeled base image:\n%s", string(log3))
	}
}

func TestExecHandshakeRespectsDeadlineAndClearsAfterUpgrade(t *testing.T) {
	sock := filepath.Join(t.TempDir(), "exec.sock")
	ln, err := net.Listen("unix", sock)
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()

	// Accept a connection that stalls before sending HTTP upgrade status.
	stalledDone := make(chan struct{})
	go func() {
		defer close(stalledDone)
		conn, err := ln.Accept()
		if err != nil {
			return
		}
		defer conn.Close()
		time.Sleep(500 * time.Millisecond)
	}()

	b := &Backend{
		sock: sock,
		http: stubDoer(func(r *http.Request) (*http.Response, error) {
			return &http.Response{
				StatusCode: http.StatusCreated,
				Body:       io.NopCloser(strings.NewReader(`{"Id":"exec123"}`)),
			}, nil
		}),
	}
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Millisecond)
	defer cancel()
	start := time.Now()
	if _, err := b.Exec(ctx, engine.ExecOptions{Container: "c1"}); err == nil {
		t.Fatal("expected Exec to time out on stalled upgrade")
	}
	if time.Since(start) > 400*time.Millisecond {
		t.Fatalf("Exec handshake took %v, expected <=400ms", time.Since(start))
	}
	<-stalledDone
}
