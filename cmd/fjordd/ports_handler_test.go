package main

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/daemonless/fjord/pkg/engine"
	"github.com/daemonless/fjord/pkg/stack"
)

type portsMockBackend struct {
	engine.Backend
	statuses  map[string]engine.StackStatus
	published []engine.PublishedContainerPorts
}

func (b *portsMockBackend) Status(_ context.Context, st *stack.Stack) (engine.StackStatus, error) {
	if s, ok := b.statuses[st.Name]; ok {
		return s, nil
	}
	return engine.StackStatus{State: "stopped"}, nil
}

func (b *portsMockBackend) PublishedPorts(context.Context) ([]engine.PublishedContainerPorts, error) {
	return b.published, nil
}

func TestHandlePorts(t *testing.T) {
	mgr := stack.NewManager(t.TempDir())

	// Running bridge stack with explicit host IP and wildcard bind.
	if err := mgr.Save(&stack.Stack{
		Name: "web",
		Compose: `services:
  web:
    image: ghcr.io/example/web:latest
    ports:
      - "80:80"
      - "127.0.0.1:8443:443"
`,
	}); err != nil {
		t.Fatal(err)
	}
	_ = mgr.SaveState("web", &stack.State{DisplayName: "Web App", Engine: "podman"})

	// Stopped stack with bracketed IPv6 loopback and UDP mapping.
	if err := mgr.Save(&stack.Stack{
		Name: "dns",
		Compose: `services:
  dns:
    image: ghcr.io/example/dns:latest
    ports:
      - "[::1]:5353:53/udp"
      - "192.168.1.10:53:53/tcp"
`,
	}); err != nil {
		t.Fatal(err)
	}
	_ = mgr.SaveState("dns", &stack.State{DisplayName: "DNS Server", Engine: "podman"})

	// Host-network stack with x-fjord web_port hint.
	if err := mgr.Save(&stack.Stack{
		Name: "media",
		Compose: `services:
  media:
    image: ghcr.io/example/media:latest
    network_mode: host
x-fjord:
  web_port: "32400"
`,
	}); err != nil {
		t.Fatal(err)
	}
	_ = mgr.SaveState("media", &stack.State{DisplayName: "Media", Engine: "podman"})

	be := &portsMockBackend{
		Backend: engine.Unavailable("mock"),
		statuses: map[string]engine.StackStatus{
			"web": {
				State: "running",
				Containers: []engine.ContainerStatus{
					{
						Name:      "web_web_1",
						Service:   "web",
						State:     "running",
						Addresses: map[string]string{"bridge": "10.89.0.2"},
						Ports: []engine.Port{
							{HostPort: 80, ContainerPort: 80, Protocol: "tcp", HostIP: ""},
							{HostPort: 8443, ContainerPort: 443, Protocol: "tcp", HostIP: "127.0.0.1"},
						},
					},
				},
			},
			"media": {
				State: "running",
				Containers: []engine.ContainerStatus{
					{Name: "media_media_1", Service: "media", State: "running"},
				},
			},
		},
		published: []engine.PublishedContainerPorts{
			// Managed container already covered above must not be duplicated.
			{
				Container: "web_web_1",
				Project:   "web",
				Service:   "web",
				State:     "running",
				Ports:     []engine.Port{{HostPort: 80, ContainerPort: 80, Protocol: "tcp"}},
			},
			// Unmanaged standalone container should appear.
			{
				Container: "standalone-proxy",
				State:     "running",
				Ports:     []engine.Port{{HostPort: 8088, ContainerPort: 8080, Protocol: "tcp", HostIP: "127.0.0.1"}},
			},
		},
	}

	s := &server{
		manager:   mgr,
		backends:  map[string]engine.Backend{"podman": be},
		defEngine: "podman",
	}

	rec := httptest.NewRecorder()
	s.handlePorts(rec, httptest.NewRequest(http.MethodPost, "/api/ports", nil))
	if rec.Code != http.StatusMethodNotAllowed {
		t.Fatalf("POST /api/ports = %d, want 405", rec.Code)
	}

	rec = httptest.NewRecorder()
	s.handlePorts(rec, httptest.NewRequest(http.MethodGet, "/api/ports", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /api/ports = %d: %s", rec.Code, rec.Body.String())
	}

	var rows []publishedPortRow
	if err := json.Unmarshal(rec.Body.Bytes(), &rows); err != nil {
		t.Fatalf("decode response: %v", err)
	}
	if len(rows) != 6 {
		t.Fatalf("got %d rows, want 6: %+v", len(rows), rows)
	}

	// Verify ascending sort order by port and exact fields on each entry.
	if rows[0].HostPort != 53 || rows[0].HostIP != "192.168.1.10" || rows[0].State != "stopped" || rows[0].Stack != "dns" {
		t.Errorf("row[0] = %+v, want stopped dns 192.168.1.10:53/tcp", rows[0])
	}
	if rows[1].HostPort != 80 || rows[1].HostIP != "0.0.0.0" || rows[1].State != "running" || rows[1].Stack != "web" || rows[1].Network != "bridge" {
		t.Errorf("row[1] = %+v, want running web 0.0.0.0:80/tcp on bridge", rows[1])
	}
	if rows[2].HostPort != 5353 || rows[2].HostIP != "::1" || rows[2].Protocol != "udp" {
		t.Errorf("row[2] = %+v, want stopped dns ::1:5353/udp", rows[2])
	}
	if rows[3].HostPort != 8088 || rows[3].ContainerPort != 8080 || !rows[3].Unmanaged || rows[3].Container != "standalone-proxy" {
		t.Errorf("row[3] = %+v, want unmanaged standalone-proxy 127.0.0.1:8088->8080/tcp", rows[3])
	}
	if rows[4].HostPort != 8443 || rows[4].ContainerPort != 443 || rows[4].HostIP != "127.0.0.1" {
		t.Errorf("row[4] = %+v, want running web 127.0.0.1:8443->443/tcp", rows[4])
	}
	if rows[5].HostPort != 32400 || !rows[5].HostNet || rows[5].Network != "host" || rows[5].State != "running" {
		t.Errorf("row[5] = %+v, want running media host-net 32400/tcp", rows[5])
	}
}
