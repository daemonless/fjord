package appjail

import (
	"context"
	"crypto/rand"
	"os"
	"path/filepath"
	"testing"
)

func TestResolveAppJailOCIStorageZFS(t *testing.T) {
	graph := t.TempDir()
	zdir := filepath.Join(graph, "zfs-containers")
	if err := os.MkdirAll(zdir, 0o755); err != nil {
		t.Fatal(err)
	}
	raw := `[{"names":["appjail-pkg"],"layer":"8b5e8b9d"}]`
	if err := os.WriteFile(filepath.Join(zdir, "volatile-containers.json"), []byte(raw), 0o600); err != nil {
		t.Fatal(err)
	}
	jailPath := "/usr/local/appjail/jails/pkg/jail"
	st := resolveAppJailOCIStorage(context.Background(), jailPath, graph, "", "appjail-pkg", func(_ context.Context, target string) (string, int64, int64, string, bool) {
		switch target {
		case filepath.Join(graph, "zfs"):
			return "zroot/ROOT/default", 1000, 2000, "/", true
		case "zroot/ROOT/default/8b5e8b9d":
			return "zroot/ROOT/default/8b5e8b9d", 172032, 75296768, "legacy", true
		default:
			t.Fatalf("unexpected ZFS target %q", target)
			return "", 0, 0, "", false
		}
	})
	if st == nil || st.Driver != "zfs" || st.Path != jailPath ||
		st.Dataset != "zroot/ROOT/default/8b5e8b9d" ||
		st.WritableBytes != 172032 || st.TotalBytes != 75296768 {
		t.Fatalf("unexpected OCI ZFS JailStorage: %+v", st)
	}
}

func TestResolveAppJailNativeStorageIgnoresRootDataset(t *testing.T) {
	jailRoot := filepath.Join(t.TempDir(), "jails", "devbox", "jail")
	if err := os.MkdirAll(filepath.Join(jailRoot, ".appjail"), 0o755); err != nil {
		t.Fatal(err)
	}
	buf := make([]byte, 2048)
	_, _ = rand.Read(buf)
	if err := os.WriteFile(filepath.Join(jailRoot, "local.txz"), buf, 0o644); err != nil {
		t.Fatal(err)
	}
	roBuf := make([]byte, 32768)
	_, _ = rand.Read(roBuf)
	if err := os.WriteFile(filepath.Join(jailRoot, ".appjail", "base.txz"), roBuf, 0o644); err != nil {
		t.Fatal(err)
	}
	// Simulate ENABLE_ZFS=0 where `zfs list <jailPath>` resolves to the host `/` dataset.
	st := resolveAppJailNativeStorage(context.Background(), jailRoot, "thin", func(_ context.Context, _ string) (string, int64, int64, string, bool) {
		return "zroot/ROOT/default", 999999999, 999999999, "/", true
	})
	if st == nil || st.Driver != "thin" || st.Dataset != "" || st.WritableBytes < 2048 || st.WritableBytes > 8192 {
		t.Fatalf("unexpected thin JailStorage: %+v", st)
	}
}

func TestParseStorageConfFsName(t *testing.T) {
	conf := `
[storage]
driver = "zfs"
graphroot = "/var/db/containers/storage"

[storage.options.zfs]
fsname = "tank/containers"
`
	gr, fs := parseStorageConfText(conf)
	if gr != "/var/db/containers/storage" || fs != "tank/containers" {
		t.Fatalf("got graphRoot=%q zfsFsName=%q", gr, fs)
	}
	graph := t.TempDir()
	zdir := filepath.Join(graph, "zfs-containers")
	if err := os.MkdirAll(zdir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(zdir, "containers.json"), []byte(`[{"names":["appjail-web"],"layer":"deadbeef"}]`), 0o600); err != nil {
		t.Fatal(err)
	}
	st := resolveAppJailOCIStorage(context.Background(), "/jails/web/jail", graph, fs, "appjail-web", func(_ context.Context, target string) (string, int64, int64, string, bool) {
		if target != "tank/containers/deadbeef" {
			t.Fatalf("expected fsname target, got %q", target)
		}
		return target, 4096, 1048576, "legacy", true
	})
	if st == nil || st.Dataset != "tank/containers/deadbeef" || st.TotalBytes != 1048576 {
		t.Fatalf("unexpected OCI ZFS storage with fsname: %+v", st)
	}
}
