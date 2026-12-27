package appjail

import (
	"context"
	"os"
	"path/filepath"
	"reflect"
	"testing"

	"github.com/daemonless/fjord/pkg/engine"
)

func TestExecArgs(t *testing.T) {
	loginCmd := engine.LoginShellCmd()
	cases := []struct {
		name     string
		jail     string
		isOCI    bool
		shellEnv string
		cmd      []string
		want     []string
	}{
		{
			name:     "oci default shell",
			jail:     "healthchecks_app",
			isOCI:    true,
			shellEnv: "FJORD_SHELL=abc123",
			cmd:      nil,
			want:     append([]string{"oci", "exec", "-e", "TERM=xterm-256color", "-e", "FJORD_SHELL=abc123", "healthchecks_app"}, loginCmd...),
		},
		{
			name:     "oci custom command",
			jail:     "healthchecks_app",
			isOCI:    true,
			shellEnv: "FJORD_SHELL=abc123",
			cmd:      []string{"hcks", "createsuperuser"},
			want:     []string{"oci", "exec", "-e", "TERM=xterm-256color", "-e", "FJORD_SHELL=abc123", "healthchecks_app", "hcks", "createsuperuser"},
		},
		{
			name:     "classic makejail default shell",
			jail:     "plain_jail",
			isOCI:    false,
			shellEnv: "FJORD_SHELL=abc123",
			cmd:      nil,
			want:     append([]string{"cmd", "jexec", "plain_jail", "-e", "TERM=xterm-256color", "-e", "FJORD_SHELL=abc123"}, loginCmd...),
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := execArgs(tc.jail, tc.isOCI, tc.shellEnv, tc.cmd)
			if !reflect.DeepEqual(got, tc.want) {
				t.Fatalf("execArgs() = %v, want %v", got, tc.want)
			}
		})
	}
}

func TestUseOCIExecWithRootUserAndEmptyEnv(t *testing.T) {
	jailBase := t.TempDir()
	jailPath := filepath.Join(jailBase, "jail")
	ociDir := filepath.Join(jailBase, "conf", "boot", "oci")
	if err := os.MkdirAll(filepath.Join(ociDir, "env"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(jailPath, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(ociDir, "user"), []byte("0:0\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	fakeBin := filepath.Join(t.TempDir(), "bin")
	if err := os.MkdirAll(fakeBin, 0o755); err != nil {
		t.Fatal(err)
	}
	script := "#!/bin/sh\necho \"1 " + jailPath + "\"\n"
	if err := os.WriteFile(filepath.Join(fakeBin, "appjail"), []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", fakeBin+":/bin:/usr/bin")

	if !useOCIExec(context.Background(), "linuxjail", nil) {
		t.Fatal("useOCIExec should return true when conf/boot/oci exists even for 0:0 with empty env")
	}

	// Removing conf/boot/oci falls back to false for interactive shells.
	if err := os.RemoveAll(ociDir); err != nil {
		t.Fatal(err)
	}
	if useOCIExec(context.Background(), "linuxjail", nil) {
		t.Fatal("useOCIExec should return false when conf/boot/oci is absent")
	}
}

func TestExecRespectsCanceledContext(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	b := NewBackend()
	if _, err := b.Exec(ctx, engine.ExecOptions{Container: "anyjail"}); err == nil {
		t.Fatal("expected Exec to fail immediately on canceled context")
	}
}
