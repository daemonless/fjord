package podman

import (
	"encoding/json"
	"reflect"
	"testing"

	"github.com/daemonless/fjord/pkg/compose"
)

// Where podman reports a container's address (Linux) it is taken as is; the
// CNI state fjord reads on FreeBSD does not exist there.
func TestContainerAddressesTakesPodmansReport(t *testing.T) {
	c := libpodContainer{ID: "abc", State: "running", Networks: []string{"app_default"},
		reported: map[string]string{"app_default": "10.89.0.2"}}
	if got := containerAddresses(c); got["app_default"] != "10.89.0.2" {
		t.Errorf("addresses %v", got)
	}
	if got := containerAddress(c); got != "10.89.0.2" {
		t.Errorf("address %q", got)
	}

	multi := libpodContainer{
		ID:       "def",
		State:    "running",
		Networks: []string{"podman", "lan2"},
		reported: map[string]string{"podman": "10.88.0.4", "lan2": "192.168.86.201"},
	}
	addrs := containerAddresses(multi)
	if addrs["bridge"] != "10.88.0.4" || addrs["lan2"] != "192.168.86.201" {
		t.Errorf("expected default bridge mapped to 'bridge' alongside 'lan2', got %v", addrs)
	}
}

// podman folds consecutive ports into one entry with a range; each port is
// its own, so a stack's 3001 is known as its own.
func TestPortRangeExpands(t *testing.T) {
	var c libpodContainer
	raw := `{"Names":["handbrake_handbrake_1"],"State":"running","Ports":[` +
		`{"host_ip":"","container_port":3000,"host_port":3000,"range":2,"protocol":"tcp"},` +
		`{"container_port":53,"host_port":5353,"protocol":"udp"}]}`
	if err := json.Unmarshal([]byte(raw), &c); err != nil {
		t.Fatal(err)
	}
	want := libpodPorts{
		{HostPort: 3000, ContainerPort: 3000, Protocol: "tcp"},
		{HostPort: 3001, ContainerPort: 3001, Protocol: "tcp"},
		{HostPort: 5353, ContainerPort: 53, Protocol: "udp"},
	}
	if !reflect.DeepEqual(c.Ports, want) {
		t.Errorf("ports %+v, want %+v", c.Ports, want)
	}
	if got := aggregateStatus([]libpodContainer{c}, nil).Containers[0].Ports; len(got) != 3 || got[1].HostPort != 3001 {
		t.Errorf("status ports %+v", got)
	}
}

// whoami on a LAN address publishes nothing; its EXPOSE is the only port.
func TestExposedPortsReachStatus(t *testing.T) {
	var c libpodContainer
	raw := `{"Names":["spike-lan_web_1"],"State":"running","ExposedPorts":{"8080":["tcp"],"80":["tcp"],"53":["udp"]}}`
	if err := json.Unmarshal([]byte(raw), &c); err != nil {
		t.Fatal(err)
	}
	if got := aggregateStatus([]libpodContainer{c}, nil).Containers[0].Exposed; !reflect.DeepEqual(got, []int{80, 8080}) {
		t.Errorf("exposed %v, want [80 8080]", got)
	}
}

func TestAggregateStatusOneShotInitContainer(t *testing.T) {
	webUp := libpodContainer{
		ID:     "1",
		Names:  []string{"app_web_1"},
		State:  "running",
		Labels: map[string]string{"io.podman.compose.service": "web"},
	}
	initOK := libpodContainer{
		ID:       "2",
		Names:    []string{"app_init_1"},
		State:    "exited",
		Exited:   true,
		ExitCode: 0,
		Labels:   map[string]string{"io.podman.compose.service": "init"},
	}
	initFail := initOK
	initFail.ExitCode = 1

	restartsNo := map[string]string{"web": "unless-stopped", "init": compose.RestartNo}
	if got := aggregateStatusWithRestarts([]libpodContainer{webUp, initOK}, restartsNo, nil).State; got != "running" {
		t.Errorf("clean one-shot init + running web: state = %q, want running", got)
	}
	if got := aggregateStatusWithRestarts([]libpodContainer{webUp, initFail}, restartsNo, nil).State; got != "partial" {
		t.Errorf("failed init (exit 1) + running web: state = %q, want partial", got)
	}
	restartsAlways := map[string]string{"web": "unless-stopped", "init": "unless-stopped"}
	if got := aggregateStatusWithRestarts([]libpodContainer{webUp, initOK}, restartsAlways, nil).State; got != "partial" {
		t.Errorf("exited long-running service + running web: state = %q, want partial", got)
	}
	if got := aggregateStatusWithRestarts([]libpodContainer{initOK}, restartsNo, nil).State; got != "stopped" {
		t.Errorf("only exited init container: state = %q, want stopped", got)
	}
}
