package main

import (
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"github.com/daemonless/fjord/pkg/manifest"
	"github.com/daemonless/fjord/pkg/stack"
)

// A file mounted on its own is not a folder to make: the stack starts. A
// missing folder is still made.
func TestProvisionBindDirsFile(t *testing.T) {
	root := t.TempDir()
	conf := filepath.Join(root, "app", "launcher")
	if err := os.MkdirAll(filepath.Dir(conf), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(conf, []byte("#!/bin/sh\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	data := filepath.Join(root, "app", "data")
	compose := "services:\n  app:\n    image: x\n    volumes:\n" +
		"      - " + conf + ":/daemonless/libexec/app:ro\n" +
		"      - " + data + ":/config\n"
	s := &server{fjordRoot: root}
	if problems := s.provisionBindDirs(&stack.Stack{Name: "app", Compose: compose}, map[string]string{"PUID": strconv.Itoa(os.Getuid()), "PGID": strconv.Itoa(os.Getgid())}); len(problems) > 0 {
		t.Fatalf("problems: %s", strings.Join(problems, "; "))
	}
	if fi, err := os.Stat(data); err != nil || !fi.IsDir() {
		t.Fatalf("data folder not made: %v", err)
	}
	if fi, err := os.Stat(conf); err != nil || fi.IsDir() {
		t.Fatalf("the file changed: %v", err)
	}
}

func TestSELinuxProvisionInstallDirsAndFolderSets(t *testing.T) {
	oldEnf, oldTyp, oldLbl := selinuxEnforcingFn, selinuxTypeFn, labelForContainersFn
	t.Cleanup(func() {
		selinuxEnforcingFn = oldEnf
		selinuxTypeFn = oldTyp
		labelForContainersFn = oldLbl
	})

	labels := map[string]string{}
	labelled := map[string]bool{}
	selinuxEnforcingFn = func() bool { return true }
	selinuxTypeFn = func(p string) string {
		if typ, ok := labels[p]; ok {
			return typ
		}
		return "var_t"
	}
	labelForContainersFn = func(p string) error {
		labelled[p] = true
		labels[p] = "container_file_t"
		return nil
	}

	root := t.TempDir()
	uid, gid := os.Getuid(), os.Getgid()
	mediaDir := filepath.Join(root, "media", "movies")
	mediaSub := filepath.Join(mediaDir, "4k")
	existingOther := filepath.Join(root, "existing-other")
	existingShared := filepath.Join(root, "existing-shared")
	for _, d := range []string{mediaDir, mediaSub, existingOther, existingShared} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}

	if err := saveSettings(root, savedSettings{
		FolderSets: []FolderSet{{ID: "movies", Name: "Movies", Folders: []string{mediaDir}}},
	}); err != nil {
		t.Fatal(err)
	}
	s := &server{fjordRoot: root}

	// Simulate handleInstall provisioning a brand-new custom path outside
	// AppData and FolderSets right before preflight runs.
	customNew := filepath.Join(root, "custom-new")
	createdDirs, err := provisionInstallDirs([]manifest.ProvisionDir{
		{Path: customNew, Uid: uid, Gid: gid, Mode: 0o755},
		{Path: existingOther, Uid: uid, Gid: gid, Mode: 0o755}, // pre-existing: must NOT be marked created
	})
	if err != nil {
		t.Fatal(err)
	}
	if !createdDirs[customNew] || createdDirs[existingOther] {
		t.Fatalf("createdDirs = %v", createdDirs)
	}

	// Before preflight labels anything, markSELinux must not flag FolderSet
	// paths, while still flagging arbitrary pre-existing host folders.
	views := []serviceView{{
		Name: "app",
		Volumes: []serviceVolume{
			{Kind: "bind", Source: mediaDir, Dest: "/movies"},
			{Kind: "bind", Source: mediaSub, Dest: "/movies-4k"},
			{Kind: "bind", Source: existingOther, Dest: "/other"},
		},
	}}
	s.markSELinux(views)
	if views[0].Volumes[0].SELinux != "" || views[0].Volumes[1].SELinux != "" {
		t.Fatalf("FolderSet mounts should not be flagged by markSELinux: %+v", views[0].Volumes)
	}
	if views[0].Volumes[2].SELinux != "var_t" {
		t.Fatalf("expected existing-other flagged with var_t, got %+v", views[0].Volumes[2])
	}

	env := map[string]string{"PUID": strconv.Itoa(uid), "PGID": strconv.Itoa(gid)}
	okCompose := "services:\n  app:\n    image: x\n    volumes:\n" +
		"      - " + customNew + ":/data1\n" +
		"      - " + mediaDir + ":/movies\n" +
		"      - " + mediaSub + ":/movies-4k\n" +
		"      - " + existingShared + ":/shared:z\n"
	if problems := s.provisionBindDirsCreated(&stack.Stack{Name: "app", Compose: okCompose}, env, createdDirs); len(problems) > 0 {
		t.Fatalf("unexpected SELinux preflight problems: %s", strings.Join(problems, "; "))
	}
	for _, want := range []string{customNew, mediaDir, mediaSub} {
		if !labelled[want] {
			t.Errorf("expected %s to be labelled for containers", want)
		}
	}
	if labelled[existingShared] {
		t.Errorf("mount with :z must be left for podman to relabel")
	}

	// Pre-existing host folder outside AppData and FolderSets without :z/:Z is refused.
	badCompose := "services:\n  app:\n    image: x\n    volumes:\n" +
		"      - " + existingOther + ":/other\n"
	problems := s.provisionBindDirsCreated(&stack.Stack{Name: "app", Compose: badCompose}, env, createdDirs)
	if len(problems) != 1 || !strings.Contains(problems[0], "Add :z") {
		t.Fatalf("expected SELinux refusal for %s, got %v", existingOther, problems)
	}
}
