package registry

import (
	"slices"
	"testing"
)

func TestFilterBaseTags(t *testing.T) {
	cases := []struct {
		name string
		raw  []string
		pref string
		want []string
	}{
		{
			name: "alpine drops YYYYMMDD snapshots and keeps 3.x",
			raw: []string{
				"20261128", "20260805", "20260127", "20251224",
				"3", "3.25", "3.25.1", "3.24", "3.23", "3.22", "3.21", "3.20", "2.7",
				"latest", "edge",
			},
			pref: "3",
			want: []string{"3", "3.25", "3.24", "3.23", "3.22", "3.21", "latest", "edge"},
		},
		{
			name: "debian drops date snapshots and ancient releases",
			raw: []string{
				"stable-slim", "stable", "latest",
				"13", "13-slim", "13.1", "13.1-slim",
				"12", "12-slim", "12.11", "12.11-slim",
				"11", "11-slim", "10", "10-slim", "9", "8", "7",
				"bookworm-20261128", "wheezy-20190228", "wheezy-backports",
			},
			pref: "stable-slim",
			want: []string{"stable-slim", "13", "13-slim", "12", "12-slim", "11", "11-slim", "10", "10-slim", "latest"},
		},
		{
			name: "ubuntu keeps recent LTS/releases without dates",
			raw: []string{
				"latest", "rolling", "26.10", "26.04", "25.10", "24.04", "22.04", "20.04", "18.04",
				"noble-20261128", "jammy-20261128",
			},
			pref: "latest",
			want: []string{"latest", "26.04", "24.04", "22.04", "20.04", "18.04", "rolling"},
		},
		{
			name: "ubuntu prioritizes LTS over EOL interim and devel tags",
			raw: []string{
				"latest", "rolling", "devel",
				"26.10", "26.04", "25.10", "25.04", "24.10", "24.04", "23.10", "23.04", "22.04",
			},
			pref: "24.04",
			want: []string{"24.04", "26.04", "22.04", "26.10", "25.10", "latest", "rolling", "devel"},
		},
		{
			name: "arch keeps rolling named tags without dated builds",
			raw: []string{
				"latest", "base", "base-devel",
				"20261220", "base-20261220.0.641360", "multilib-devel-20261220.0.641360",
			},
			pref: "latest",
			want: []string{"latest", "base", "base-devel"},
		},
		{
			name: "freebsd official drops snaps betas rcs and patch tags",
			raw: []string{
				"15.snap", "15.snap20250515052010", "15.2.beta1", "15.2.rc1", "15.2",
				"15.1", "15.0", "14.5", "14.4", "14.2p0",
			},
			pref: "",
			want: []string{"15.2", "15.1", "15.0", "14.5", "14.4"},
		},
		{
			name: "daemonless base-rcd drops arch sha256 and RELEASE pins",
			raw: []string{
				"sha256-abc", "15-amd64", "15.1-RELEASE-p8-15.1", "15.2.rc1",
				"15", "15-latest", "15-quarterly", "15.2", "15.1", "latest", "pkg", "pkg-latest",
			},
			pref: "15",
			want: []string{"15", "15-latest", "15-quarterly", "15.2", "15.1", "latest", "pkg", "pkg-latest"},
		},
		{
			name: "daemonless preserves pkg suffixes and minors across two majors",
			raw: []string{
				"15", "15-pkg", "15-pkg-latest", "15.1", "15.1-pkg",
				"14", "14-pkg", "14.2", "latest",
			},
			pref: "15",
			want: []string{"15", "15-pkg", "15-pkg-latest", "14", "14-pkg", "15.1", "15.1-pkg", "14.2", "latest"},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := FilterBaseTags(tc.raw, tc.pref)
			if !slices.Equal(got, tc.want) {
				t.Fatalf("FilterBaseTags() = %v, want %v", got, tc.want)
			}
		})
	}
}
