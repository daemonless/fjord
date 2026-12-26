package podman

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/daemonless/fjord/pkg/compose"
	"github.com/daemonless/fjord/pkg/engine"
	"github.com/daemonless/fjord/pkg/hostnet"
	"github.com/daemonless/fjord/pkg/stack"
)

// libpodContainer is the subset of the libpod /containers/json response we need.
type libpodContainer struct {
	ID       string            `json:"Id"`
	Names    []string          `json:"Names"`
	State    string            `json:"State"`
	Networks []string          `json:"Networks"`
	Labels   map[string]string `json:"Labels"`
	Created  time.Time         `json:"Created"`
	// StartedAt is when the container last started, in Unix seconds.
	StartedAt int64       `json:"StartedAt"`
	Restarts  int         `json:"Restarts"`
	Exited    bool        `json:"Exited"`
	ExitCode  int         `json:"ExitCode"`
	Status    string      `json:"Status"`
	Ports     libpodPorts `json:"Ports"`
	// ExposedPorts is "80": ["tcp"], the image's EXPOSE minus what is published.
	ExposedPorts map[string][]string `json:"ExposedPorts"`
	// reported is podman's own address per network, where podman knows it
	// (reportsAddresses), and reportedMAC the MAC on each.
	reported    map[string]string
	reportedMAC map[string]string
}

// libpodPort is one published port.
type libpodPort struct {
	HostPort      int    `json:"host_port"`
	ContainerPort int    `json:"container_port"`
	Protocol      string `json:"protocol"`
	HostIP        string `json:"host_ip"`
}

// libpodPorts holds one entry per port. podman folds consecutive ports into
// one entry with a range: "3000-3001:3000-3001" is host_port 3000, range 2.
// Reading host_port alone lost 3001, and a stack's own 3001 then counted as
// "in use by a process on the host".
type libpodPorts []libpodPort

func (ps *libpodPorts) UnmarshalJSON(b []byte) error {
	var raw []struct {
		libpodPort
		Range int `json:"range"`
	}
	if err := json.Unmarshal(b, &raw); err != nil {
		return err
	}
	out := make(libpodPorts, 0, len(raw))
	for _, r := range raw {
		for i := 0; i < max(r.Range, 1); i++ {
			p := r.libpodPort
			if p.HostPort > 0 {
				p.HostPort += i
			}
			p.ContainerPort += i
			out = append(out, p)
		}
	}
	*ps = out
	return nil
}

func exposedTCP(c libpodContainer) []int {
	var out []int
	for port, protos := range c.ExposedPorts {
		if n, err := strconv.Atoi(port); err == nil && slices.Contains(protos, "tcp") {
			out = append(out, n)
		}
	}
	slices.Sort(out)
	return out
}

// Status queries the libpod REST API over the podman unix socket for
// containers labeled with this stack's podman-compose project. The project
// name matches podman-compose's own default derivation -- dir_basename
// lowercased (see podman_compose.py norm_re / project_name handling) --
// which is safe here because stack names are already restricted to
// [a-zA-Z0-9_-] by stack.validName.
func (b *Backend) Status(ctx context.Context, s *stack.Stack) (engine.StackStatus, error) {
	containers, err := b.listStackContainers(ctx, s.Name)
	if err != nil {
		// podman_service isn't running or the socket is unreachable -- report
		// unknown rather than failing the whole stack list.
		return engine.StackStatus{State: "unknown"}, nil
	}
	restarts := compose.ServiceRestarts(s.Compose)
	return aggregateStatusWithRestarts(containers, restarts, func(c libpodContainer) (string, string) { return serviceHealth(ctx, c) }), nil
}

// listStackContainers returns all containers (running or not) labeled with the
// stack's podman-compose project.
func (b *Backend) listStackContainers(ctx context.Context, name string) ([]libpodContainer, error) {
	project := strings.ToLower(name)
	filters, err := json.Marshal(map[string][]string{
		"label": {"io.podman.compose.project=" + project},
	})
	if err != nil {
		return nil, err
	}
	q := url.Values{}
	q.Set("all", "true")
	q.Set("filters", string(filters))

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, "http://d/v4.0.0/libpod/containers/json?"+q.Encode(), nil)
	if err != nil {
		return nil, err
	}
	resp, err := b.http.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("libpod containers/json: unexpected status %s", resp.Status)
	}
	var containers []libpodContainer
	if err := json.NewDecoder(resp.Body).Decode(&containers); err != nil {
		return nil, fmt.Errorf("decode libpod response: %w", err)
	}
	if len(containers) > 0 && b.reportsAddresses(ctx) {
		// The libpod list names a container's networks but not its addresses;
		// the compat list carries both.
		if addrs, macs, err := b.reportedAddresses(ctx, q); err == nil {
			for i := range containers {
				containers[i].reported = addrs[containers[i].ID]
				containers[i].reportedMAC = macs[containers[i].ID]
			}
		}
	}
	return containers, nil
}

// reportedAddresses is podman's address and MAC for each container on each
// network, by container ID, from the compat API's list.
func (b *Backend) reportedAddresses(ctx context.Context, q url.Values) (addrs, macs map[string]map[string]string, err error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, "http://d/v4.0.0/containers/json?"+q.Encode(), nil)
	if err != nil {
		return nil, nil, err
	}
	resp, err := b.http.Do(req)
	if err != nil {
		return nil, nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, nil, fmt.Errorf("containers/json: unexpected status %s", resp.Status)
	}
	var list []struct {
		ID              string `json:"Id"`
		NetworkSettings struct {
			Networks map[string]struct {
				IPAddress  string `json:"IPAddress"`
				MacAddress string `json:"MacAddress"`
			} `json:"Networks"`
		} `json:"NetworkSettings"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&list); err != nil {
		return nil, nil, err
	}
	addrs, macs = map[string]map[string]string{}, map[string]map[string]string{}
	put := func(m map[string]map[string]string, id, n, v string) {
		if v == "" {
			return
		}
		if m[id] == nil {
			m[id] = map[string]string{}
		}
		m[id][n] = v
	}
	for _, c := range list {
		for n, v := range c.NetworkSettings.Networks {
			put(addrs, c.ID, n, v.IPAddress)
			put(macs, c.ID, n, v.MacAddress)
		}
	}
	return addrs, macs, nil
}

// UsedPorts maps "port/proto" -> container name for every container's
// published host ports (running or created -- a created container will grab
// its ports on start, so it counts as a conflict too).
func (b *Backend) UsedPorts(ctx context.Context) (map[string]string, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, "http://d/v4.0.0/libpod/containers/json?all=true", nil)
	if err != nil {
		return nil, err
	}
	resp, err := b.http.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("libpod containers/json: unexpected status %s", resp.Status)
	}
	var containers []libpodContainer
	if err := json.NewDecoder(resp.Body).Decode(&containers); err != nil {
		return nil, err
	}
	out := map[string]string{}
	for _, c := range containers {
		// Only containers that actually hold the host port: running (bound now) or
		// created (about to bind on start). Exited/stopped/dead containers have
		// released their ports -- counting them yields false "port in use"
		// conflicts from stale/orphan containers (e.g. one that exited long ago).
		if c.State != "running" && c.State != "created" && c.State != "configured" {
			continue
		}
		name := ""
		if len(c.Names) > 0 {
			name = strings.TrimPrefix(c.Names[0], "/")
		}
		for _, p := range c.Ports {
			if p.HostPort > 0 {
				proto := p.Protocol
				if proto == "" {
					proto = "tcp"
				}
				out[fmt.Sprintf("%d/%s", p.HostPort, proto)] = name
			}
		}
	}
	return out, nil
}

// PublishedPorts returns every running or created container's published host
// ports on the Podman runtime, including standalone containers outside fjord.
func (b *Backend) PublishedPorts(ctx context.Context) ([]engine.PublishedContainerPorts, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, "http://d/v4.0.0/libpod/containers/json?all=true", nil)
	if err != nil {
		return nil, err
	}
	resp, err := b.http.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("libpod containers/json: unexpected status %s", resp.Status)
	}
	var containers []libpodContainer
	if err := json.NewDecoder(resp.Body).Decode(&containers); err != nil {
		return nil, err
	}
	var out []engine.PublishedContainerPorts
	for _, c := range containers {
		if c.State != "running" && c.State != "created" && c.State != "configured" {
			continue
		}
		var ports []engine.Port
		for _, p := range c.Ports {
			if p.HostPort > 0 {
				proto := p.Protocol
				if proto == "" {
					proto = "tcp"
				}
				ports = append(ports, engine.Port{
					HostIP:        p.HostIP,
					HostPort:      p.HostPort,
					ContainerPort: p.ContainerPort,
					Protocol:      proto,
				})
			}
		}
		if len(ports) == 0 {
			continue
		}
		name := ""
		if len(c.Names) > 0 {
			name = strings.TrimPrefix(c.Names[0], "/")
		}
		proj := c.Labels["io.podman.compose.project"]
		if proj == "" {
			proj = c.Labels["com.docker.compose.project"]
		}
		out = append(out, engine.PublishedContainerPorts{
			Container: name,
			Project:   proj,
			Service:   composeService(c.Labels),
			State:     c.State,
			Ports:     ports,
		})
	}
	return out, nil
}

// composeService is the compose service a container runs. Older podman-compose
// labels it io.podman.compose.service; 1.3.0 (Debian 13) writes only
// com.docker.compose.service, and reading the first alone left every service
// whose container_name differs from its name without a container.
func composeService(labels map[string]string) string {
	if s := labels["io.podman.compose.service"]; s != "" {
		return s
	}
	return labels["com.docker.compose.service"]
}

// containerNames extracts the (de-slashed) names from a container list.
func containerNames(cs []libpodContainer) []string {
	var names []string
	for _, c := range cs {
		if len(c.Names) > 0 {
			names = append(names, strings.TrimPrefix(c.Names[0], "/"))
		}
	}
	return names
}

// aggregateStatus folds the containers into one stack state. health judges
// each running container (see serviceHealth); a container that is up but not
// serving makes the stack "partial", the same reading appjail gives a jail
// whose app is not answering.
func aggregateStatus(containers []libpodContainer, health func(libpodContainer) (state, detail string)) engine.StackStatus {
	return aggregateStatusWithRestarts(containers, nil, health)
}

func aggregateStatusWithRestarts(containers []libpodContainer, restarts map[string]string, health func(libpodContainer) (state, detail string)) engine.StackStatus {
	out := engine.StackStatus{Containers: make([]engine.ContainerStatus, 0, len(containers))}
	if len(containers) == 0 {
		out.State = "stopped"
		return out
	}

	running, up, cleanInit := 0, 0, 0
	for _, c := range containers {
		name := ""
		if len(c.Names) > 0 {
			name = strings.TrimPrefix(c.Names[0], "/")
		}
		var ports []engine.Port
		for _, p := range c.Ports {
			if p.HostPort > 0 {
				ports = append(ports, engine.Port{HostIP: p.HostIP, HostPort: p.HostPort, ContainerPort: p.ContainerPort, Protocol: p.Protocol})
			}
		}
		cs := engine.ContainerStatus{Name: name, ID: c.ID, Service: composeService(c.Labels), State: c.State, Ports: ports, Exposed: exposedTCP(c),
			Restarts: c.Restarts, ExitCode: c.ExitCode,
			Address: containerAddress(c), Addresses: containerAddresses(c), MACs: c.reportedMAC}
		if cs.State == "running" {
			up++
			if health != nil {
				cs.State, cs.Detail = health(c)
			}
		} else if cs.Detail == "" && c.Exited && c.ExitCode != 0 {
			if c.Restarts > 0 {
				cs.Detail = fmt.Sprintf("exited with code %d after %d restart%s -- see Logs",
					c.ExitCode, c.Restarts, map[bool]string{true: "", false: "s"}[c.Restarts == 1])
			} else {
				cs.Detail = fmt.Sprintf("exited with code %d -- see Logs", c.ExitCode)
			}
		}
		// Attached but address-less: the CNI plugin failed and podman started
		// the container anyway, so it is "running" with no interface at all.
		// Without this the UI just shows a blank address, which reads as a
		// broken address lookup rather than a network that answered nothing.
		if cs.State == "running" && cs.Detail == "" && len(c.Networks) > 0 {
			// Per network, not just the first: a container on two reported the
			// reason for whichever came first, so a missing LAN lease was
			// blamed on the private segment that was working fine.
			var missing []string
			for _, n := range c.Networks {
				if cs.Addresses[n] == "" {
					missing = append(missing, n)
				}
			}
			if len(missing) == len(c.Networks) {
				cs.Detail = hostnet.NoAddressReason(missing[0])
			} else if len(missing) > 0 {
				cs.Detail = hostnet.NoAddressReason(missing[0]) +
					" (its other " + map[bool]string{true: "network is", false: "networks are"}[len(c.Networks)-len(missing) == 1] +
					" fine)"
			}
		}
		out.Containers = append(out.Containers, cs)
		if cs.State == "running" {
			running++
		} else if c.Exited && c.ExitCode == 0 && cs.Detail == "" &&
			(restarts[cs.Service] == compose.RestartNo || (cs.Service == "" && restarts[cs.Name] == compose.RestartNo)) {
			cleanInit++
		}
	}

	switch {
	case running > 0 && running+cleanInit == len(containers):
		out.State = "running"
	case up == 0:
		out.State = "stopped"
	default:
		out.State = "partial" // something is up but not (yet) serving
	}
	return out
}

// containerAddress reports the address a container holds on an attachable
// network, or "" when it has none.
//
// It is read from CNI's IPAM state rather than from podman: on FreeBSD podman
// does not parse a third-party plugin's conflist, so its own view of an epair
// network carries no address at all. The compose only records one when the
// user pinned it, which leaves every auto-assigned stack with no address to
// report -- and nothing to build a working link from.
// containerAddresses is every address the container holds, by network.
//
// A DHCP network keeps no IPAM state on the host -- the lease lives in the
// jail -- so it is asked separately rather than being skipped, which is what
// left a container on lan+private reporting only the private one.
func containerAddresses(c libpodContainer) map[string]string {
	if c.ID == "" || len(c.Networks) == 0 {
		return nil
	}
	out := map[string]string{}
	needLease := false
	for _, n := range c.Networks {
		if addr := c.reported[n]; addr != "" {
			out[n] = addr
			continue
		}
		if addr := hostnet.AddressOf(n, c.ID); addr != "" {
			out[n] = addr
			continue
		}
		needLease = true
	}
	if needLease && c.State == "running" {
		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		// The jail lists its addresses and says nothing about which interface
		// each came from, so each is matched to the network whose segment
		// contains it. Taking the first one attributed the private address to
		// the LAN and built a link nothing could open.
		// What the plugin reported for each network first: it says which
		// network an address came from, which the jail's own list does not.
		for _, n := range c.Networks {
			if _, known := out[n]; !known {
				if a := hostnet.ResultAddressOf(n, c.ID); a != "" {
					out[n] = a
				}
			}
		}
		hostnet.MatchAddresses(hostnet.JailAddresses(ctx, c.ID), c.Networks, out, hostnet.DefinedSubnet)
	}
	if out[defaultBridge] != "" && out[compose.Bridge] == "" {
		out[compose.Bridge] = out[defaultBridge]
	}
	return out
}

func containerAddress(c libpodContainer) string {
	if c.ID == "" {
		return ""
	}
	for _, n := range c.Networks {
		if addr := c.reported[n]; addr != "" {
			return addr
		}
		if addr := hostnet.AddressOf(n, c.ID); addr != "" {
			return addr
		}
	}
	if c.State != "running" || len(c.Networks) == 0 {
		return ""
	}
	// A DHCP network keeps no IPAM state on the host -- the lease lives in the
	// jail. podman names the jail after the container ID.
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	return hostnet.JailAddress(ctx, c.ID)
}

// inAnyOther reports whether addr belongs to one of the container's OTHER
// networks by subnet, so elimination never hands a network an address that
// demonstrably came from a different one.
