package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"sort"
	"strconv"
	"strings"

	composepkg "github.com/daemonless/fjord/pkg/compose"
	"github.com/daemonless/fjord/pkg/doctor"
	"github.com/daemonless/fjord/pkg/stack"
)

const (
	freebsdGPUCDIVersion = "0.6.0"
	freebsdGPUCDIKind    = "fjord.daemonless.io/gpu"
	freebsdGPUCDIName    = "all"
)

var (
	freebsdGPUCDISpecPath = "/var/run/cdi/fjord-gpu.json"
	renderNodeNameRe      = regexp.MustCompile(`^renderD[0-9]+$`)
	drmNodeNumberRe       = regexp.MustCompile(`^[0-9]+$`)
)

type cdiSpec struct {
	CDIVersion string      `json:"cdiVersion"`
	Kind       string      `json:"kind"`
	Devices    []cdiDevice `json:"devices"`
}

type cdiDevice struct {
	Name           string            `json:"name"`
	ContainerEdits cdiContainerEdits `json:"containerEdits"`
}

type cdiContainerEdits struct {
	Mounts []cdiMount `json:"mounts,omitempty"`
}

type cdiMount struct {
	HostPath      string   `json:"hostPath"`
	ContainerPath string   `json:"containerPath"`
	Type          string   `json:"type"`
	Options       []string `json:"options,omitempty"`
}

// buildFreeBSDGPUCDISpec constructs the OCI CDI specification that exposes
// only DRM render nodes (/dev/dri/renderD* and backing /dev/drm/<N> with
// mode 0660 group <video>) per container via ocijail's devfs rule= mount
// options, without modifying host /etc/devfs.rules or exposing card* nodes.
func buildFreeBSDGPUCDISpec(info doctor.GPUInfo) ([]byte, bool) {
	if !info.Available {
		return nil, false
	}
	renderSeen := map[string]bool{}
	drmSeen := map[string]bool{}
	var renders, drms []string
	for _, raw := range info.Devices {
		p := strings.TrimSpace(raw)
		if strings.HasPrefix(p, "/dev/dri/") {
			name := strings.TrimPrefix(p, "/dev/dri/")
			if renderNodeNameRe.MatchString(name) && !renderSeen[name] {
				renderSeen[name] = true
				renders = append(renders, name)
			}
		} else if strings.HasPrefix(p, "/dev/drm/") {
			num := strings.TrimPrefix(p, "/dev/drm/")
			if drmNodeNumberRe.MatchString(num) && !drmSeen[num] {
				drmSeen[num] = true
				drms = append(drms, num)
			}
		}
	}
	if len(renders) == 0 || len(drms) == 0 {
		return nil, false
	}
	sort.Strings(renders)
	sort.Strings(drms)

	gid := 44
	for _, g := range info.GIDs {
		if g > 0 {
			gid = g
			break
		}
	}
	gidStr := strconv.Itoa(gid)

	opts := make([]string, 0, 3+len(renders)+len(drms))
	opts = append(opts, "ruleset=4", "rule=path dri unhide mode 0755")
	for _, r := range renders {
		opts = append(opts, "rule=path dri/"+r+" unhide")
	}
	opts = append(opts, "rule=path drm unhide mode 0755")
	for _, d := range drms {
		opts = append(opts, "rule=path drm/"+d+" unhide mode 0660 group "+gidStr)
	}

	spec := cdiSpec{
		CDIVersion: freebsdGPUCDIVersion,
		Kind:       freebsdGPUCDIKind,
		Devices: []cdiDevice{
			{
				Name: freebsdGPUCDIName,
				ContainerEdits: cdiContainerEdits{
					Mounts: []cdiMount{
						{
							HostPath:      "devfs",
							ContainerPath: "/dev",
							Type:          "devfs",
							Options:       opts,
						},
					},
				},
			},
		},
	}
	b, err := json.MarshalIndent(spec, "", "  ")
	if err != nil {
		return nil, false
	}
	return append(b, '\n'), true
}

// syncFreeBSDGPUCDI writes or removes the FreeBSD Podman CDI GPU spec at
// path based on info. It skips rewriting when the existing file is already
// identical, and removes any stale spec when no GPU render nodes are present.
func syncFreeBSDGPUCDI(path string, info doctor.GPUInfo) error {
	want, ok := buildFreeBSDGPUCDISpec(info)
	if !ok {
		if err := os.Remove(path); err != nil && !os.IsNotExist(err) {
			return fmt.Errorf("remove stale GPU CDI spec: %w", err)
		}
		return nil
	}
	if cur, err := os.ReadFile(path); err == nil && bytes.Equal(cur, want) {
		return nil
	}
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return fmt.Errorf("create CDI directory %s: %w", dir, err)
	}
	tmp, err := os.CreateTemp(dir, ".fjord-gpu-*.json.tmp")
	if err != nil {
		return fmt.Errorf("create temp GPU CDI spec: %w", err)
	}
	tmpPath := tmp.Name()
	cleanup := true
	defer func() {
		if cleanup {
			_ = os.Remove(tmpPath)
		}
	}()
	if _, err := tmp.Write(want); err != nil {
		_ = tmp.Close()
		return fmt.Errorf("write GPU CDI spec: %w", err)
	}
	if err := tmp.Chmod(0o644); err != nil {
		_ = tmp.Close()
		return fmt.Errorf("chmod GPU CDI spec: %w", err)
	}
	if err := tmp.Close(); err != nil {
		return fmt.Errorf("close GPU CDI spec: %w", err)
	}
	if err := os.Rename(tmpPath, path); err != nil {
		return fmt.Errorf("install GPU CDI spec: %w", err)
	}
	cleanup = false
	return nil
}

func (s *server) ensureFreeBSDGPUCDI(info doctor.GPUInfo, eng string) error {
	hostOS := runtime.GOOS
	if s != nil {
		hostOS = s.effectiveOS()
	}
	if hostOS != "freebsd" {
		return nil
	}
	if eng != "" && eng != "podman" {
		return nil
	}
	return syncFreeBSDGPUCDI(freebsdGPUCDISpecPath, info)
}

func (s *server) prepareStackGPU(st *stack.Stack) {
	if st == nil || s == nil {
		return
	}
	if s.effectiveOS() != "freebsd" || s.stackEngine(st) != "podman" {
		return
	}
	if !composepkg.HasServiceGPU(st.Compose) {
		return
	}
	if err := s.ensureFreeBSDGPUCDI(detectGPUFn(), "podman"); err != nil {
		log.Printf("gpu cdi sync for %s: %v", st.Name, err)
	}
}
