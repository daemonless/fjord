package engine

import (
	"crypto/rand"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestBoundedDirSizeSkipsTopDirAndSparseFiles(t *testing.T) {
	root := t.TempDir()
	buf := make([]byte, 4096)
	_, _ = rand.Read(buf)
	if err := os.WriteFile(filepath.Join(root, "pkg.db"), buf, 0o644); err != nil {
		t.Fatal(err)
	}
	// 64 MiB sparse file with 0 allocated blocks must not inflate BoundedDirSize.
	sf, err := os.Create(filepath.Join(root, "lastlog"))
	if err != nil {
		t.Fatal(err)
	}
	if err := sf.Truncate(64 << 20); err != nil {
		sf.Close()
		t.Fatal(err)
	}
	sf.Close()

	roBase := filepath.Join(root, ".appjail")
	if err := os.MkdirAll(roBase, 0o755); err != nil {
		t.Fatal(err)
	}
	roBuf := make([]byte, 262144)
	_, _ = rand.Read(roBuf)
	if err := os.WriteFile(filepath.Join(roBase, "libc.so"), roBuf, 0o644); err != nil {
		t.Fatal(err)
	}
	n, more := BoundedDirSize(root, time.Second, ".appjail")
	if more {
		t.Fatalf("unexpected more=true")
	}
	// UFS2 allocates up to two 32 KiB indirect pointer blocks (64 KiB) for a
	// 64 MiB truncated sparse file, while ZFS/ext4 allocate 0 blocks; either
	// way total must stay well below the skipped 256 KiB .appjail file and
	// nowhere near the 64 MiB logical sparse size.
	if n < 4096 || n >= int64(len(roBuf)) {
		t.Fatalf("BoundedDirSize = %d, want [4096..%d)", n, len(roBuf))
	}
}

func TestParseZFSUsageLine(t *testing.T) {
	ds, used, refer, mp, ok := ParseZFSUsageLine("zroot/ROOT/default/8b5e8b9d\t172032\t75296768\tlegacy\n")
	if !ok {
		t.Fatal("expected ok=true")
	}
	if ds != "zroot/ROOT/default/8b5e8b9d" || used != 172032 || refer != 75296768 || mp != "legacy" {
		t.Fatalf("got (%q, %d, %d, %q)", ds, used, refer, mp)
	}
}

func TestValidateJailIPRejectsZoneIDAndAcceptsCIDR(t *testing.T) {
	if _, _, err := ValidateJailIP("fe80::1%epair0b;id"); err == nil {
		t.Fatal("expected IPv6 zone ID to be rejected")
	}
	if _, _, err := ValidateJailIP("::1%lo0"); err == nil {
		t.Fatal("expected IPv6 %lo0 zone to be rejected")
	}
	addr, bits, err := ValidateJailIP("192.168.10.25/24")
	if err != nil || addr.String() != "192.168.10.25" || bits != 24 {
		t.Fatalf("got (%v, %d, %v)", addr, bits, err)
	}
	addr6, bits6, err := ValidateJailIP("fd00:1234::10")
	if err != nil || !addr6.Is6() || bits6 != 0 {
		t.Fatalf("got (%v, %d, %v)", addr6, bits6, err)
	}
}

func TestValidateJailMountProtectsFjordRootAndOptions(t *testing.T) {
	src, dst, ro, err := ValidateJailMount("/mnt/media:/media:ro", "/var/db/fjord")
	if err != nil || src != "/mnt/media" || dst != "/media" || !ro {
		t.Fatalf("valid ro mount failed: (%q, %q, %v, %v)", src, dst, ro, err)
	}
	srcZ, dstZ, roZ, selZ, err := ValidateJailMountWithOptions("/mnt/share:/share:ro,z", "/var/db/fjord")
	if err != nil || srcZ != "/mnt/share" || dstZ != "/share" || !roZ || selZ != "z" {
		t.Fatalf("valid ro,z mount failed: (%q, %q, %v, %q, %v)", srcZ, dstZ, roZ, selZ, err)
	}
	if got := FormatJailMountOpt(roZ, selZ); got != ":ro,z" {
		t.Fatalf("FormatJailMountOpt = %q, want :ro,z", got)
	}
	for _, bad := range []string{
		"/:/mnt",
		"/mnt:/",
		"/var/db/fjord:/fjord",
		"/var/db/fjord/stacks:/stacks",
		"/var/db:/hostdb",
		"/etc:/mnt:U",
		"/mnt:/data:",
		"/mnt:/data:ro,",
		"/mnt:/data:,ro",
		"/mnt:/data:ro,,rw",
		"/mnt:/data:ro,rw",
		"/mnt:/data:z",
		"/mnt:/data:Z",
		"/mnt:/data:ro,z",
		"/mnt/../var/db/fjord:/mnt",
		"relative:/mnt",
		"/mnt/with space:/mnt",
	} {
		if _, _, _, err := ValidateJailMount(bad, "/var/db/fjord"); err == nil {
			t.Fatalf("expected ValidateJailMount(%q) to fail", bad)
		} else if !errors.Is(err, ErrInvalidInput) {
			t.Fatalf("ValidateJailMount(%q): error = %v, want ErrInvalidInput", bad, err)
		}
	}
	if _, _, _, err := ValidateJailMount("/mnt:/data:z", "/var/db/fjord"); err == nil || !strings.Contains(err.Error(), "SELinux") {
		t.Fatalf("expected actionable SELinux error, got %v", err)
	}
	if _, _, ro, err := ValidateJailMount("/mnt/media:/media:rw", "/var/db/fjord"); err != nil || ro {
		t.Fatalf("valid rw mount failed: ro=%v err=%v", ro, err)
	}
}

func TestValidateJailMountsRejectsDuplicateDestinations(t *testing.T) {
	got, err := ValidateJailMounts([]string{"", "/mnt/a:/data/:ro", "/mnt/b:/logs:rw"}, "/var/db/fjord")
	if err != nil {
		t.Fatalf("valid mount list failed: %v", err)
	}
	if len(got) != 2 || got[0] != "/mnt/a:/data:ro" || got[1] != "/mnt/b:/logs" {
		t.Fatalf("got = %+v", got)
	}
	if _, err := ValidateJailMounts([]string{"/mnt/a:/data", "/mnt/b:/data/"}, "/var/db/fjord"); !errors.Is(err, ErrInvalidInput) {
		t.Fatalf("duplicate cleaned dest: err = %v, want ErrInvalidInput", err)
	}
}

func TestValidateJailMountSymlinkEscapesAndAllowFlags(t *testing.T) {
	dir := t.TempDir()
	forbid := filepath.Join(dir, "fjord")
	if err := os.MkdirAll(forbid, 0o755); err != nil {
		t.Fatal(err)
	}
	linkToForbid := filepath.Join(dir, "link-fjord")
	if err := os.Symlink(forbid, linkToForbid); err != nil {
		t.Fatal(err)
	}
	linkToRoot := filepath.Join(dir, "link-root")
	if err := os.Symlink("/", linkToRoot); err != nil {
		t.Fatal(err)
	}
	for _, bad := range []string{
		linkToForbid + ":/mnt",
		filepath.Join(linkToForbid, "sub") + ":/mnt",
		linkToRoot + ":/mnt",
	} {
		if _, _, _, err := ValidateJailMount(bad, forbid); !errors.Is(err, ErrInvalidInput) {
			t.Fatalf("ValidateJailMount(%q): err = %v, want ErrInvalidInput", bad, err)
		}
	}

	got, err := ValidateAllowFlags([]string{"allow.mlock", "raw_sockets", "allow.mlock"})
	if err != nil {
		t.Fatalf("valid allow flags failed: %v", err)
	}
	if len(got) != 2 || got[0] != "allow.mlock" || got[1] != "allow.raw_sockets" {
		t.Fatalf("ValidateAllowFlags = %v", got)
	}
	for _, bad := range []string{
		"allow.mlock\nexec.prestart: \"id\"",
		"allow.mlock=true",
		"allow.mlock: true",
		"allow.bad flag",
		"allow.UPPER",
	} {
		if _, err := ValidateAllowFlags([]string{bad}); !errors.Is(err, ErrInvalidInput) {
			t.Fatalf("ValidateAllowFlags(%q): err = %v, want ErrInvalidInput", bad, err)
		}
	}
}

func TestBestErrorLine(t *testing.T) {
	cases := []struct {
		name string
		in   string
		want string
	}{
		{
			name: "prefers error over warnings",
			in:   "time=... level=warning msg=\"using vfs\"\nError: permission denied\ntrailing info\n",
			want: "Error: permission denied",
		},
		{
			name: "prefers logrus level=fatal",
			in:   "level=info msg=starting\nlevel=fatal msg=boom\n",
			want: "level=fatal msg=boom",
		},
		{
			name: "skips warning when non-log line exists",
			in:   "level=warning msg=noisy\nactual failure line\nlevel=debug msg=trace\n",
			want: "actual failure line",
		},
		{
			name: "falls back to first warning when only warnings",
			in:   "\nlevel=warning msg=only-warning\nlevel=info msg=second\n",
			want: "level=warning msg=only-warning",
		},
		{
			name: "empty input",
			in:   "   \n\t\n",
			want: "",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := BestErrorLine(tc.in); got != tc.want {
				t.Fatalf("BestErrorLine() = %q, want %q", got, tc.want)
			}
		})
	}
}
