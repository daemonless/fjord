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
		"/dev/drm/128:/dev/drm/128",
		`group_add:`,
		`"44"`,
		`VIDEO_GID: "44"`,
		`BIRDNET_OPENVINO_GPU: "true"`,
	} {
		if !strings.Contains(on, want) {
			t.Errorf("enabled compose missing %q:\n%s", want, on)
		}
	}
	if strings.Contains(on, "renderD128") {
		t.Errorf("FreeBSD Podman must pass backing /dev/drm/<N>, not symlink renderD128:\n%s", on)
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
	for _, gone := range []string{"devices:", "group_add:", "renderD128", "/dev/drm/128", "VIDEO_GID", "BIRDNET_OPENVINO_GPU"} {
		if strings.Contains(off, gone) {
			t.Errorf("disabled compose still contains %q:\n%s", gone, off)
		}
	}
	if !strings.Contains(off, `PUID: "1000"`) {
		t.Errorf("disabled compose dropped unrelated env:\n%s", off)
	}
}
