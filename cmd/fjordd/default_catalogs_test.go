package main

import (
	"slices"
	"testing"

	"github.com/daemonless/fjord/pkg/catalog"
)

func ids(s []catalog.Source) []string {
	var out []string
	for _, c := range s {
		out = append(out, c.ID)
	}
	return out
}

func TestNewDefaults(t *testing.T) {
	linux := defaultCatalogs("linux")
	ls := linux[:1]
	allLinux := []string{"linuxserver", "daemonless", "bases-linux"}
	cases := []struct {
		name         string
		sources      []catalog.Source
		given        []string
		bootstrapped bool
		want, wantG  []string
	}{
		{"fresh Linux gets all defaults", nil, nil, false, allLinux, allLinux},
		// existing Linux install: bootstrapped with linuxserver before daemonless and bases-linux were defaults
		{"upgrade adds new defaults once", ls, nil, true, allLinux, allLinux},
		{"removed stays removed", ls, allLinux, true, []string{"linuxserver"}, allLinux},
		{"removed main default stays removed", nil, nil, true, []string{"daemonless", "bases-linux"}, allLinux},
		{"added by hand is not doubled", []catalog.Source{ls[0], {ID: "mine", URL: "https://catalog.daemonless.io/v1/daemonless/"}}, nil, true, []string{"linuxserver", "mine", "bases-linux"}, allLinux},
	}
	for _, c := range cases {
		got, given := newDefaults(c.sources, c.given, c.bootstrapped, linux)
		if !slices.Equal(ids(got), c.want) || !slices.Equal(given, c.wantG) {
			t.Errorf("%s: got %v given %v, want %v given %v", c.name, ids(got), given, c.want, c.wantG)
		}
	}
	if got, _ := newDefaults(nil, nil, false, defaultCatalogs("freebsd")); !slices.Equal(ids(got), []string{"daemonless", "bases-freebsd"}) {
		t.Errorf("FreeBSD: %v", ids(got))
	}
}
