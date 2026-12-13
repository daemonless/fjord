package main

import (
	"testing"
	"time"
)

func TestActionTimeoutParsing(t *testing.T) {
	t.Setenv("FJORD_ACTION_TIMEOUT", "")
	if got := actionTimeout(); got != 2*time.Hour {
		t.Fatalf("default actionTimeout = %v, want 2h", got)
	}

	cases := []struct {
		raw  string
		want time.Duration
	}{
		{"4h", 4 * time.Hour},
		{"90m", 90 * time.Minute},
		{"28800", 8 * time.Hour},
		{" 3600 ", time.Hour},
		{"0", 2 * time.Hour},
		{"-10m", 2 * time.Hour},
		{"not-a-duration", 2 * time.Hour},
	}
	for _, tc := range cases {
		t.Setenv("FJORD_ACTION_TIMEOUT", tc.raw)
		if got := actionTimeout(); got != tc.want {
			t.Errorf("FJORD_ACTION_TIMEOUT=%q: got %v, want %v", tc.raw, got, tc.want)
		}
	}
}
