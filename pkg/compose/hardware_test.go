package compose

import (
	"strings"
	"testing"
)

func TestSetServiceGPURoundTrip(t *testing.T) {
	base := `services:
  birdnet-go:
    image: ghcr.io/daemonless/birdnet-go:latest
    environment:
      PUID: "1000"
      PGID: "1000"
`
	on, err := SetServiceGPU(
		base,
		nil,
		true,
		[]string{"/dev/dri/renderD128", "/dev/drm/128", "/dev/dri/card0"},
		[]int{44},
		map[string]string{"BIRDNET_OPENVINO_GPU": "true"},
	)
	if err != nil {
		t.Fatalf("enable GPU: %v", err)
	}
	for _, want := range []string{
		FreeBSDGPUCDIDevice,
		`group_add:`,
		`"44"`,
		`VIDEO_GID: "44"`,
		`BIRDNET_OPENVINO_GPU: "true"`,
	} {
		if !strings.Contains(on, want) {
			t.Errorf("enabled compose missing %q:\n%s", want, on)
		}
	}
	if strings.Contains(on, "renderD128") || strings.Contains(on, "/dev/drm/128") {
		t.Errorf("FreeBSD Podman must use CDI device %q, not raw host paths:\n%s", FreeBSDGPUCDIDevice, on)
	}
	if strings.Contains(on, "card0") {
		t.Errorf("must never expose card0:\n%s", on)
	}

	// Linux (no /dev/drm/*): passes /dev/dri/renderD128 directly.
	linuxOn, err := SetServiceGPU(base, nil, true, []string{"/dev/dri/renderD128"}, []int{992}, nil)
	if err != nil {
		t.Fatalf("enable Linux GPU: %v", err)
	}
	if !strings.Contains(linuxOn, "/dev/dri/renderD128:/dev/dri/renderD128") {
		t.Errorf("Linux compose missing renderD128:\n%s", linuxOn)
	}

	// Idempotent second call.
	on2, err := SetServiceGPU(
		on,
		nil,
		true,
		[]string{"/dev/dri/renderD128", "/dev/drm/128"},
		[]int{44},
		map[string]string{"BIRDNET_OPENVINO_GPU": "true"},
	)
	if err != nil {
		t.Fatalf("idempotent enable GPU: %v", err)
	}
	if on2 != on {
		t.Errorf("expected idempotent output:\nfirst:\n%s\nsecond:\n%s", on, on2)
	}

	// Clean round-trip toggle off.
	off, err := SetServiceGPU(
		on,
		nil,
		false,
		[]string{"/dev/dri/renderD128", "/dev/drm/128"},
		[]int{44},
		map[string]string{"BIRDNET_OPENVINO_GPU": "true"},
	)
	if err != nil {
		t.Fatalf("disable GPU: %v", err)
	}
	for _, gone := range []string{"devices:", "group_add:", FreeBSDGPUCDIDevice, "renderD128", "/dev/drm/128", "VIDEO_GID", "BIRDNET_OPENVINO_GPU"} {
		if strings.Contains(off, gone) {
			t.Errorf("disabled compose still contains %q:\n%s", gone, off)
		}
	}
	if !strings.Contains(off, `PUID: "1000"`) {
		t.Errorf("disabled compose dropped unrelated env:\n%s", off)
	}
}

func TestSetServiceGPUDisableCleansVideoGIDWithoutHostProbe(t *testing.T) {
	// Map environment format: host has no GPU probe GIDs (gids=nil), so
	// VIDEO_GID ("992") must still be stripped from group_add while keeping
	// unrelated groups ("100").
	mapYAML := `services:
  jellyfin:
    image: ghcr.io/example/jellyfin:latest
    devices:
      - /dev/dri/renderD128:/dev/dri/renderD128
    group_add:
      - "100"
      - "992"
    environment:
      PUID: "1000"
      VIDEO_GID: "992"
`
	offMap, err := SetServiceGPU(mapYAML, nil, false, nil, nil, nil)
	if err != nil {
		t.Fatalf("disable map env GPU: %v", err)
	}
	if strings.Contains(offMap, "992") || strings.Contains(offMap, "VIDEO_GID") || strings.Contains(offMap, "renderD128") {
		t.Errorf("expected Linux GID 992, VIDEO_GID, and renderD128 removed:\n%s", offMap)
	}
	if !strings.Contains(offMap, `"100"`) || !strings.Contains(offMap, `PUID: "1000"`) {
		t.Errorf("expected unrelated group_add 100 and PUID kept:\n%s", offMap)
	}

	// List environment format (KEY=VAL).
	listYAML := `services:
  jellyfin:
    image: ghcr.io/example/jellyfin:latest
    devices:
      - /dev/dri/renderD128:/dev/dri/renderD128
    group_add:
      - "992"
    environment:
      - PUID=1000
      - VIDEO_GID=992
`
	offList, err := SetServiceGPU(listYAML, nil, false, nil, nil, nil)
	if err != nil {
		t.Fatalf("disable list env GPU: %v", err)
	}
	for _, gone := range []string{"992", "VIDEO_GID", "group_add:", "devices:"} {
		if strings.Contains(offList, gone) {
			t.Errorf("list env disable still contains %q:\n%s", gone, offList)
		}
	}
	if !strings.Contains(offList, "PUID=1000") {
		t.Errorf("list env disable dropped PUID:\n%s", offList)
	}
}

func TestHasServiceGPU(t *testing.T) {
	cases := []struct {
		name string
		yaml string
		want bool
	}{
		{"empty", "", false},
		{"no devices", "services:\n  app:\n    image: alpine\n", false},
		{"unrelated device", "services:\n  app:\n    devices:\n      - /dev/net/tun:/dev/net/tun\n", false},
		{"render node", "services:\n  app:\n    devices:\n      - /dev/dri/renderD128:/dev/dri/renderD128\n", true},
		{"dri dir", "services:\n  app:\n    devices:\n      - /dev/dri:/dev/dri\n", true},
		{"freebsd drm node", "services:\n  app:\n    devices:\n      - /dev/drm/128:/dev/drm/128\n", true},
		{"freebsd cdi gpu", "services:\n  app:\n    devices:\n      - " + FreeBSDGPUCDIDevice + "\n", true},
		{"long syntax", "services:\n  app:\n    devices:\n      - source: /dev/dri/renderD128\n        target: /dev/dri/renderD128\n", true},
	}
	for _, tc := range cases {
		if got := HasServiceGPU(tc.yaml); got != tc.want {
			t.Errorf("%s: HasServiceGPU = %v, want %v", tc.name, got, tc.want)
		}
	}
}
