package appjail

import (
	"context"
	"testing"
)

func TestParseJLS(t *testing.T) {
	out := "jid name\n12 app_web\n19 app_db\n"
	got := parseJLS(out)
	if len(got) != 2 || got["app_web"] != "12" || got["app_db"] != "19" {
		t.Fatalf("parseJLS(headered) = %v", got)
	}

	headerless := "42 solo\n"
	got2 := parseJLS(headerless)
	if len(got2) != 1 || got2["solo"] != "42" {
		t.Fatalf("parseJLS(headerless) = %v", got2)
	}

	if empty := parseJLS("jid name\n"); len(empty) != 0 {
		t.Fatalf("parseJLS(empty) = %v, want empty", empty)
	}
}

func TestJailRunningUsesBatchMap(t *testing.T) {
	batch := map[string]string{"radarr": "7"}
	if jid, up := jailRunning(context.Background(), "radarr", batch, true); !up || jid != "7" {
		t.Fatalf("expected radarr up with jid 7, got up=%v jid=%q", up, jid)
	}
	if jid, up := jailRunning(context.Background(), "sonarr", batch, true); up || jid != "" {
		t.Fatalf("expected sonarr down, got up=%v jid=%q", up, jid)
	}
}
