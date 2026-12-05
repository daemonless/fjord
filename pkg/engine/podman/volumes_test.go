package podman

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/daemonless/fjord/pkg/engine"
)

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) {
	return f(r)
}

func captureLibpodCreateVolume(t *testing.T) (*Backend, *map[string]any) {
	t.Helper()
	var captured map[string]any
	b := &Backend{
		http: &http.Client{
			Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
				body, err := io.ReadAll(r.Body)
				if err != nil {
					return nil, err
				}
				if err := json.Unmarshal(body, &captured); err != nil {
					return nil, err
				}
				respBody, _ := json.Marshal(libpodVolume{
					Name:    captured["Name"].(string),
					Driver:  captured["Driver"].(string),
					Options: toStringMap(captured["Options"]),
				})
				return &http.Response{
					StatusCode: http.StatusCreated,
					Status:     "201 Created",
					Body:       io.NopCloser(bytes.NewReader(respBody)),
					Header:     make(http.Header),
				}, nil
			}),
		},
	}
	return b, &captured
}

func toStringMap(v any) map[string]string {
	raw, _ := v.(map[string]any)
	out := make(map[string]string, len(raw))
	for k, val := range raw {
		if s, ok := val.(string); ok {
			out[k] = s
		}
	}
	return out
}

func TestCreateVolumeValidatesNFSServerAndName(t *testing.T) {
	b := &Backend{}
	ctx := context.Background()

	for _, bad := range []engine.VolumeSpec{
		{Name: "bad..name"},
		{Name: "bad/name"},
		{Name: "bad\x00name"},
		{Name: "good", Kind: "nfs", Server: "127.0.0.1,suid", Path: "/srv"},
		{Name: "good", Kind: "nfs", Server: "-o", Path: "/srv"},
		{Name: "good", Kind: "nfs", Server: "127.0.0.1:2049", Path: "/srv"},
		{Name: "good", Kind: "nfs", Server: "127.0.0.1", Path: "/srv,suid"},
		{Name: "good", Kind: "nfs", Server: "127.0.0.1", Path: "/srv/../etc"},
		{Name: "good", Kind: "nfs", Server: "127.0.0.1", Path: "srv:bad"},
	} {
		_, err := b.CreateVolume(ctx, bad)
		if !errors.Is(err, engine.ErrInvalidInput) {
			t.Errorf("CreateVolume(%+v): err = %v, want ErrInvalidInput", bad, err)
		}
	}

	for _, okServer := range []string{"192.168.1.10", "nas.lan", "fd00::1", "[fd00::1]"} {
		if err := engine.ValidateRemoteServer(okServer); err != nil {
			t.Errorf("ValidateRemoteServer(%q): unexpected error: %v", okServer, err)
		}
	}
}

func TestCreateVolumeNFSMountOptions(t *testing.T) {
	ctx := context.Background()

	cases := []struct {
		name     string
		spec     engine.VolumeSpec
		wantDev  string
		wantOpts string
	}{
		{
			name:     "ipv4",
			spec:     engine.VolumeSpec{Name: "nfs-ip", Kind: "nfs", Server: "127.0.0.1", Path: "/srv/t-nfs"},
			wantDev:  "127.0.0.1:/srv/t-nfs",
			wantOpts: "addr=127.0.0.1,rw",
		},
		{
			name:     "hostname-relative-path-ro",
			spec:     engine.VolumeSpec{Name: "nfs-host", Kind: "nfs", Server: "nas.lan", Path: "exports/media", ReadOnly: true},
			wantDev:  "nas.lan:/exports/media",
			wantOpts: "ro",
		},
		{
			name:     "ipv6-bracketed",
			spec:     engine.VolumeSpec{Name: "nfs-v6", Kind: "nfs", Server: "[fd00::1]", Path: "/srv"},
			wantDev:  "[fd00::1]:/srv",
			wantOpts: "addr=fd00::1,rw",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			b, captured := captureLibpodCreateVolume(t)
			vol, err := b.CreateVolume(ctx, tc.spec)
			if err != nil {
				t.Fatalf("CreateVolume: %v", err)
			}
			opts := toStringMap((*captured)["Options"])
			if opts["type"] != "nfs" {
				t.Fatalf("type = %q, want nfs", opts["type"])
			}
			if opts["device"] != tc.wantDev {
				t.Fatalf("device = %q, want %q", opts["device"], tc.wantDev)
			}
			if runtime.GOOS == "freebsd" {
				wantO := "rw"
				if tc.spec.ReadOnly {
					wantO = "ro"
				}
				if opts["o"] != wantO {
					t.Fatalf("o = %q, want %q", opts["o"], wantO)
				}
			} else if opts["o"] != tc.wantOpts {
				t.Fatalf("o = %q, want %q", opts["o"], tc.wantOpts)
			}
			if vol.Kind != "nfs" {
				t.Fatalf("vol.Kind = %q, want nfs", vol.Kind)
			}
			if vol.Options["device"] != tc.wantDev {
				t.Fatalf("vol.Options[device] = %q, want %q", vol.Options["device"], tc.wantDev)
			}
		})
	}
}

func TestCreateVolumeSMBGuestAndAuthOptions(t *testing.T) {
	ctx := context.Background()
	origCredDir := SMBCredDir
	SMBCredDir = t.TempDir()
	t.Cleanup(func() { SMBCredDir = origCredDir })

	if runtime.GOOS == "freebsd" {
		origNsmb := nsmbConf
		nsmbConf = filepath.Join(t.TempDir(), "nsmb.conf")
		t.Cleanup(func() { nsmbConf = origNsmb })
		origCrypt := smbutilCrypt
		smbutilCrypt = func(pw string) (string, error) { return "$$1" + pw, nil }
		t.Cleanup(func() { smbutilCrypt = origCrypt })
	}

	// Missing password for non-guest user returns ErrInvalidInput.
	b, _ := captureLibpodCreateVolume(t)
	_, err := b.CreateVolume(ctx, engine.VolumeSpec{
		Name:   "smb-nopass",
		Kind:   "smb",
		Server: "127.0.0.1",
		Path:   "share",
		User:   "alice",
	})
	if !errors.Is(err, engine.ErrInvalidInput) {
		t.Fatalf("missing password err = %v, want ErrInvalidInput", err)
	}

	// Guest share with blank user/password uses guest mount option on Linux.
	b, captured := captureLibpodCreateVolume(t)
	vol, err := b.CreateVolume(ctx, engine.VolumeSpec{
		Name:   "smb-guest",
		Kind:   "smb",
		Server: "127.0.0.1",
		Path:   "/public/",
	})
	if err != nil {
		t.Fatalf("guest CreateVolume: %v", err)
	}
	opts := toStringMap((*captured)["Options"])
	if runtime.GOOS != "freebsd" {
		if opts["type"] != "cifs" {
			t.Fatalf("type = %q, want cifs", opts["type"])
		}
		if opts["device"] != "//127.0.0.1/public" {
			t.Fatalf("device = %q, want //127.0.0.1/public", opts["device"])
		}
		if opts["o"] != "guest,uid=1000,gid=1000,iocharset=utf8,rw" {
			t.Fatalf("o = %q, want guest,uid=1000,gid=1000,iocharset=utf8,rw", opts["o"])
		}
	}
	if vol.Kind != "smb" {
		t.Fatalf("vol.Kind = %q, want smb", vol.Kind)
	}

	// Authenticated SMB user writes credentials file and passes credentials= on Linux.
	b, captured = captureLibpodCreateVolume(t)
	vol, err = b.CreateVolume(ctx, engine.VolumeSpec{
		Name:     "smb-auth",
		Kind:     "smb",
		Server:   "127.0.0.1",
		Path:     "private",
		User:     "alice",
		Password: "secret",
		ReadOnly: true,
	})
	if err != nil {
		t.Fatalf("auth CreateVolume: %v", err)
	}
	opts = toStringMap((*captured)["Options"])
	if runtime.GOOS != "freebsd" {
		wantCred := smbCredFile("127.0.0.1", "alice")
		if !strings.Contains(opts["o"], "credentials="+wantCred+",") || !strings.HasSuffix(opts["o"], ",ro") {
			t.Fatalf("o = %q, want credentials=%s,...,ro", opts["o"], wantCred)
		}
	}
	if vol.Kind != "smb" {
		t.Fatalf("vol.Kind = %q, want smb", vol.Kind)
	}
}
