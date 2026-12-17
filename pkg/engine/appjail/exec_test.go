package appjail

import (
	"reflect"
	"testing"
)

func TestExecArgs(t *testing.T) {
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
			want:     []string{"oci", "exec", "-e", "TERM=xterm-256color", "-e", "FJORD_SHELL=abc123", "healthchecks_app", "/bin/sh"},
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
			want:     []string{"cmd", "jexec", "plain_jail", "-l", "env", "TERM=xterm-256color", "FJORD_SHELL=abc123", "/bin/sh"},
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
