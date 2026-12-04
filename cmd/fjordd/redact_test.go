package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/daemonless/fjord/pkg/engine"
	"github.com/daemonless/fjord/pkg/history"
	"github.com/daemonless/fjord/pkg/stack"
)

func TestRedactSecrets(t *testing.T) {
	in := "# app\nWEB_PORT=8080\nTAG=1.2\nADMIN_PASSWORD=hunter2hunter2\nexport API_TOKEN=abc\nWG_PRIVATE_KEY = xyz\nPUID=1000\n"
	want := "# app\nWEB_PORT=8080\nTAG=1.2\nADMIN_PASSWORD=\nAPI_TOKEN=\nWG_PRIVATE_KEY=\nPUID=1000\n"
	if got := redactSecrets(in); got != want {
		t.Errorf("redactSecrets:\n%q\nwant\n%q", got, want)
	}
}

func TestRedactSecretsURLVariants(t *testing.T) {
	env := strings.Join([]string{
		"DATABASE_URL=postgres://admin:HunterPass123@db:5432/app",
		"REDIS_URL=redis://:SuperSecretRedis999@127.0.0.1:6379/0",
		"REPO_URL=https://ghp_SuperSecretToken888@github.com/org/repo.git",
		"IMAGE_DIGEST=docker://alpine@sha256:abcdef0123456789",
		"IMAGE_SHA512=docker://ghcr.io/daemonless/radarr@sha512:fedcba9876543210",
		"PUBLIC_URL=http://127.0.0.1:8080/api/v1?contact=ops@example.com",
	}, "\n") + "\n"
	got := redactSecrets(env)
	for _, want := range []string{
		"DATABASE_URL=postgres://admin:@db:5432/app",
		"REDIS_URL=redis://:@127.0.0.1:6379/0",
		"REPO_URL=https://@github.com/org/repo.git",
		"IMAGE_DIGEST=docker://alpine@sha256:abcdef0123456789",
		"IMAGE_SHA512=docker://ghcr.io/daemonless/radarr@sha512:fedcba9876543210",
		"PUBLIC_URL=http://127.0.0.1:8080/api/v1?contact=ops@example.com",
	} {
		if !strings.Contains(got, want) {
			t.Errorf("missing %q in redactSecrets output:\n%s", want, got)
		}
	}
	scrubbed := redactTextSecrets("pulling docker://alpine@sha256:abcdef0123456789 leaked HunterPass123 SuperSecretRedis999 ghp_SuperSecretToken888", env)
	if !strings.Contains(scrubbed, "docker://alpine@sha256:abcdef0123456789") {
		t.Errorf("redactTextSecrets mangled OCI digest ref: %s", scrubbed)
	}
	for _, secret := range []string{"HunterPass123", "SuperSecretRedis999", "ghp_SuperSecretToken888"} {
		if strings.Contains(scrubbed, secret) {
			t.Errorf("redactTextSecrets leaked %q: %s", secret, scrubbed)
		}
	}
}

func TestStateFailuresNoticesAndAutoRollbackScrubEnvSecrets(t *testing.T) {
	root := t.TempDir()
	mgr := stack.NewManager(filepath.Join(root, "stacks"))
	compose := "services:\n  web:\n    image: repo/web:latest\n"
	env := "DB_PASSWORD=MyUltraSecretDbPass777\nREDIS_URL=redis://:SuperSecretRedis999@127.0.0.1:6379\n"
	if err := mgr.Save(&stack.Stack{Name: "secapp", Compose: compose, Env: env}); err != nil {
		t.Fatal(err)
	}
	if err := mgr.SaveState("secapp", &stack.State{SchemaVersion: 1, Engine: "podman", DesiredState: "running"}); err != nil {
		t.Fatal(err)
	}
	var recreated []string
	s := &server{
		manager:   mgr,
		fjordRoot: root,
		hist:      history.New(root),
		backends:  map[string]engine.Backend{"podman": recreatingEngine{engine.Unavailable("podman"), &recreated, true}},
	}
	raw := "auth failed with MyUltraSecretDbPass777 on redis://:SuperSecretRedis999@127.0.0.1:6379 and https://ghp_TokenLeak111@github.com/org/repo"
	s.settleOutcome("secapp", "update", newNote(history.Update, history.ByYou), true, raw)
	s.recordFailureNotice("secapp", stack.NoticeAutoUpdate, raw, time.Now())
	stState, _ := mgr.LoadState("secapp")
	act := autoAction{Stack: "secapp", Services: []string{"web"}, Retags: []autoRetag{{"web", "2.0"}}}
	back, backWhy := s.autoRollback(act, compose, env, stState)
	_ = mgr.UpdateState("secapp", func(cur *stack.State) *stack.State {
		cur.AutoRollback = &stack.AutoRollback{At: time.Now(), Why: redactTextSecrets(raw, env), Back: back, BackWhy: redactTextSecrets(backWhy+" MyUltraSecretDbPass777", env)}
		return cur
	})
	stateBytes, err := os.ReadFile(filepath.Join(root, "stacks", "secapp", "state.json"))
	if err != nil {
		t.Fatal(err)
	}
	for _, secret := range []string{"MyUltraSecretDbPass777", "SuperSecretRedis999", "ghp_TokenLeak111"} {
		if strings.Contains(string(stateBytes), secret) {
			t.Errorf("state.json leaked secret %q:\n%s", secret, string(stateBytes))
		}
	}
}
