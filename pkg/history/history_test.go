package history

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestAppendAndRead(t *testing.T) {
	l := New(t.TempDir())
	t0 := time.Date(2026, 11, 23, 3, 0, 0, 0, time.UTC)
	for i, a := range []string{Install, Update, Rollback} {
		if err := l.Append(Entry{At: t0.Add(time.Duration(i) * time.Minute), Stack: "radarr", Action: a, Trigger: ByYou, Result: OK}); err != nil {
			t.Fatal(err)
		}
	}
	l.Append(Entry{At: t0.Add(90 * time.Second), Stack: "sonarr", Action: Start, Trigger: ByBoot, Result: Failed, Message: "port taken"})

	got := l.Stack("radarr", 0)
	if len(got) != 3 || got[0].Action != Rollback || got[2].Action != Install {
		t.Fatalf("radarr newest first: %+v", got)
	}
	if got := l.Stack("radarr", 1); len(got) != 1 || got[0].Action != Rollback {
		t.Fatalf("limit: %+v", got)
	}
	all := l.All(0)
	if len(all) != 4 || all[0].Action != Rollback || all[1].Stack != "sonarr" {
		t.Fatalf("all, newest first across stacks: %+v", all)
	}
}

// A deleted stack has no directory left, but its history stays readable.
func TestKeptAfterDelete(t *testing.T) {
	root := t.TempDir()
	l := New(root)
	l.Append(Entry{Stack: "immich", Action: Delete, Trigger: ByYou, Result: OK})
	if got := New(root).All(0); len(got) != 1 || got[0].Action != Delete || got[0].At.IsZero() {
		t.Fatalf("%+v", got)
	}
}

func TestTrim(t *testing.T) {
	l := New(t.TempDir())
	for i := 0; i < Keep+Keep/4+1; i++ {
		l.Append(Entry{At: time.Unix(int64(i), 0), Stack: "a", Action: Start, Result: OK})
	}
	got := l.Stack("a", 0)
	if len(got) != Keep || got[0].At.Unix() != int64(Keep+Keep/4) || got[Keep-1].At.Unix() != int64(Keep/4+1) {
		t.Fatalf("kept %d, newest %d, oldest %d", len(got), got[0].At.Unix(), got[len(got)-1].At.Unix())
	}
}

// A line cut short by a crash is skipped; the rest still reads.
func TestTornLine(t *testing.T) {
	root := t.TempDir()
	l := New(root)
	l.Append(Entry{Stack: "a", Action: Start, Result: OK})
	f, _ := os.OpenFile(filepath.Join(root, "history", "a.jsonl"), os.O_APPEND|os.O_WRONLY, 0)
	f.WriteString(`{"at":"2026-11-23T03:00:00Z","stack":"a","act`)
	f.Close()
	if got := l.Stack("a", 0); len(got) != 1 {
		t.Fatalf("%+v", got)
	}
	l.Append(Entry{Stack: "a", Action: Stop, Result: OK})
	if got := l.Stack("a", 0); len(got) != 2 {
		t.Fatalf("an append after a torn line: %+v", got)
	}
}

func TestBadName(t *testing.T) {
	l := New(t.TempDir())
	if err := l.Append(Entry{Stack: "../etc/passwd", Action: Start}); err == nil {
		t.Fatal("a path as a stack name was written")
	}
	if l.Stack("../x", 0) != nil {
		t.Fatal("read a path")
	}
}

func TestFirstLine(t *testing.T) {
	if got := FirstLine("  pull failed\nmore\n"); got != "pull failed" {
		t.Fatalf("%q", got)
	}
}

func TestExcerptShortAndLong(t *testing.T) {
	if got := Excerpt(""); got != "" {
		t.Fatalf("empty excerpt = %q", got)
	}

	// Short output (<= 20 lines) is kept whole.
	var short []string
	for i := 1; i <= 12; i++ {
		short = append(short, fmt.Sprintf("line %d", i))
	}
	if got := Excerpt(strings.Join(short, "\n") + "\n"); got != strings.Join(short, "\n") {
		t.Fatalf("short excerpt mismatch:\ngot:\n%s\nwant:\n%s", got, strings.Join(short, "\n"))
	}

	// Exactly 20 lines is kept whole without omission marker.
	var exact20 []string
	for i := 1; i <= 20; i++ {
		exact20 = append(exact20, fmt.Sprintf("line %d", i))
	}
	if got := Excerpt(strings.Join(exact20, "\n")); got != strings.Join(exact20, "\n") {
		t.Fatalf("exact 20 excerpt mismatch:\n%s", got)
	}

	// Long output (> 20 lines) keeps first 10, omission marker, and last 10.
	var long []string
	for i := 1; i <= 35; i++ {
		long = append(long, fmt.Sprintf("line %d", i))
	}
	got := Excerpt(strings.Join(long, "\n"))
	gotLines := strings.Split(got, "\n")
	if len(gotLines) != 21 {
		t.Fatalf("long excerpt line count = %d, want 21:\n%s", len(gotLines), got)
	}
	if gotLines[0] != "line 1" || gotLines[9] != "line 10" {
		t.Fatalf("head mismatch: %v", gotLines[:10])
	}
	if gotLines[10] != "... (15 lines omitted) ..." {
		t.Fatalf("marker = %q, want omitted 15", gotLines[10])
	}
	if gotLines[11] != "line 26" || gotLines[20] != "line 35" {
		t.Fatalf("tail mismatch: %v", gotLines[11:])
	}

	// ANSI escapes are stripped cleanly.
	if got := Excerpt("\x1b[31m[error] boom\x1b[0m\n"); got != "[error] boom" {
		t.Fatalf("ansi excerpt = %q", got)
	}
}

func TestExcerptRedactsSecrets(t *testing.T) {
	raw := strings.Join([]string{
		"connecting to postgres://admin:s3cr3tPass@db:5432/app",
		"redis dial failed: redis://:SuperSecretRedis999@127.0.0.1:6379/0",
		"cloning https://ghp_SuperSecretToken888@github.com/org/repo.git",
		"normal endpoint http://127.0.0.1:8080/api/v1?contact=ops@example.com stays intact",
		"podman run -e DB_PASSWORD=topsecret -e API_TOKEN='tok123' -e PORT=8080 img",
		"Authorization: Bearer eyJhbGciOiJIUzI1NiJ9.payload.sig",
		"normal error: image not found",
	}, "\n")
	got := Excerpt(raw)
	for _, leaked := range []string{"s3cr3tPass", "SuperSecretRedis999", "ghp_SuperSecretToken888", "topsecret", "tok123", "eyJhbGciOiJIUzI1NiJ9"} {
		if strings.Contains(got, leaked) {
			t.Errorf("secret %q leaked into excerpt:\n%s", leaked, got)
		}
	}
	if !strings.Contains(got, "postgres://admin:[redacted]@db:5432/app") {
		t.Errorf("expected redacted postgres URL in excerpt:\n%s", got)
	}
	if !strings.Contains(got, "redis://:[redacted]@127.0.0.1:6379/0") {
		t.Errorf("expected redacted empty-username redis URL in excerpt:\n%s", got)
	}
	if !strings.Contains(got, "https://[redacted]@github.com/org/repo.git") {
		t.Errorf("expected redacted single-token URL in excerpt:\n%s", got)
	}
	if !strings.Contains(got, "http://127.0.0.1:8080/api/v1?contact=ops@example.com") {
		t.Errorf("normal host:port URL altered:\n%s", got)
	}
	ociRaw := "pulling docker://alpine@sha256:abcdef0123456789 and docker://ghcr.io/daemonless/radarr@sha512:fedcba9876543210\n"
	if ociGot := Excerpt(ociRaw); !strings.Contains(ociGot, "docker://alpine@sha256:abcdef0123456789") ||
		!strings.Contains(ociGot, "docker://ghcr.io/daemonless/radarr@sha512:fedcba9876543210") {
		t.Errorf("OCI digest ref altered:\n%s", ociGot)
	}
	if !strings.Contains(got, "PORT=8080") || !strings.Contains(got, "normal error: image not found") {
		t.Errorf("non-secret output altered:\n%s", got)
	}
}
