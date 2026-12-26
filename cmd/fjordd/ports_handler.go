package main

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"sort"
	"strings"
	"time"

	composepkg "github.com/daemonless/fjord/pkg/compose"
	"github.com/daemonless/fjord/pkg/engine"
)

type publishedPortRow struct {
	Stack         string `json:"stack,omitempty"`
	AppID         string `json:"appId,omitempty"`
	Icon          string `json:"icon,omitempty"`
	IconRev       string `json:"iconRev,omitempty"`
	DisplayName   string `json:"displayName,omitempty"`
	Container     string `json:"container"`
	Service       string `json:"service,omitempty"`
	Engine        string `json:"engine"`
	Network       string `json:"network,omitempty"`
	State         string `json:"state"`
	HostIP        string `json:"hostIp"`
	HostPort      int    `json:"hostPort"`
	ContainerPort int    `json:"containerPort"`
	Protocol      string `json:"protocol"`
	HostNet       bool   `json:"hostNet,omitempty"`
	WebHTTPS      bool   `json:"webHttps,omitempty"`
	Unmanaged     bool   `json:"unmanaged,omitempty"`
}

func defaultPortNetwork(director string) string {
	if director != "" {
		return "virtualnet"
	}
	return "bridge"
}

func primaryContainerNet(addrs map[string]string, director string) string {
	for n := range addrs {
		if n != "" {
			return n
		}
	}
	return defaultPortNetwork(director)
}

func normalizeBindIP(ip string) string {
	ip = strings.TrimSpace(ip)
	if ip == "" || ip == "*" {
		return "0.0.0.0"
	}
	return ip
}

// handlePorts returns GET /api/ports: every published or host-network port
// across managed stacks (live containers, host-network services, and stopped
// stacks' configured ports) plus unmanaged engine containers.
func (s *server) handlePorts(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 10*time.Second)
	defer cancel()

	var rows []publishedPortRow
	seenContainers := map[string]bool{}
	managedProjects := map[string]bool{}

	stacks, _ := s.manager.List()
	for _, st := range stacks {
		if full, err := s.manager.Get(st.Name); err == nil {
			st = full
		}
		managedProjects[strings.ToLower(st.Name)] = true
		display := st.Name
		appID := ""
		if st.State != nil {
			if strings.TrimSpace(st.State.DisplayName) != "" {
				display = strings.TrimSpace(st.State.DisplayName)
			}
			appID = st.State.Origin.AppID
		}
		icon := st.Icon
		iconRev := st.IconRev
		engName := st.EngineName()
		if engName == "" {
			engName = s.defaultEngine()
		}
		env := st.EnvMap()
		isHTTPS := webHTTPS(st)
		be := s.backendFor(st)

		addedFromLive := false
		svcState := map[string]string{}
		svcContainer := map[string]string{}
		recordedKey := map[string]bool{}

		if status, err := be.Status(ctx, st); err == nil {
			for _, c := range status.Containers {
				if c.Name != "" {
					seenContainers[c.Name] = true
				}
				if c.Service != "" {
					svcState[c.Service] = c.State
					svcContainer[c.Service] = c.Name
				}
				if len(c.Ports) == 0 {
					continue
				}
				addedFromLive = true
				for _, p := range c.Ports {
					proto := p.Protocol
					if proto == "" {
						proto = "tcp"
					}
					recordedKey[fmt.Sprintf("%s:%d/%s", c.Service, p.HostPort, proto)] = true
					rows = append(rows, publishedPortRow{
						Stack:         st.Name,
						AppID:         appID,
						Icon:          icon,
						IconRev:       iconRev,
						DisplayName:   display,
						Container:     c.Name,
						Service:       c.Service,
						Engine:        engName,
						Network:       primaryContainerNet(c.Addresses, st.Director),
						State:         c.State,
						HostIP:        normalizeBindIP(p.HostIP),
						HostPort:      p.HostPort,
						ContainerPort: p.ContainerPort,
						Protocol:      proto,
						WebHTTPS:      isHTTPS,
					})
				}
			}
		}

		// Host-network services publish no -p mappings in podman ps, yet bind
		// directly on the host's network stack (Plex 32400, Kaneo 5173, etc.).
		for _, hp := range s.hostNetworkPorts(ctx, st, env) {
			k := fmt.Sprintf("%s:%d/%s", hp.service, hp.port, hp.proto)
			if recordedKey[k] {
				continue
			}
			recordedKey[k] = true
			state := svcState[hp.service]
			if state == "" {
				state = "stopped"
			}
			cname := svcContainer[hp.service]
			if cname == "" {
				cname = hp.container
			}
			rows = append(rows, publishedPortRow{
				Stack:         st.Name,
				AppID:         appID,
				Icon:          icon,
				IconRev:       iconRev,
				DisplayName:   display,
				Container:     cname,
				Service:       hp.service,
				Engine:        engName,
				Network:       "host",
				State:         state,
				HostIP:        "0.0.0.0",
				HostPort:      hp.port,
				ContainerPort: hp.port,
				Protocol:      hp.proto,
				HostNet:       true,
				WebHTTPS:      isHTTPS,
			})
		}

		if !addedFromLive {
			for _, svc := range composepkg.ParseServices(st.Compose, env) {
				if svc.NetworkHost {
					continue
				}
				for _, pm := range svc.Ports {
					proto := pm.Proto
					if proto == "" {
						proto = "tcp"
					}
					k := fmt.Sprintf("%s:%d/%s", svc.Name, pm.Host, proto)
					if recordedKey[k] {
						continue
					}
					rows = append(rows, publishedPortRow{
						Stack:         st.Name,
						AppID:         appID,
						Icon:          icon,
						IconRev:       iconRev,
						DisplayName:   display,
						Container:     svc.Name,
						Service:       svc.Name,
						Engine:        engName,
						Network:       defaultPortNetwork(st.Director),
						State:         "stopped",
						HostIP:        normalizeBindIP(pm.IP),
						HostPort:      pm.Host,
						ContainerPort: pm.Container,
						Protocol:      proto,
						WebHTTPS:      isHTTPS,
					})
				}
			}
		}
	}

	for engName, be := range s.backends {
		pl, ok := be.(engine.PortLister)
		if !ok {
			continue
		}
		all, err := pl.PublishedPorts(ctx)
		if err != nil {
			continue
		}
		for _, c := range all {
			if seenContainers[c.Container] || (c.Project != "" && managedProjects[strings.ToLower(c.Project)]) {
				continue
			}
			for _, p := range c.Ports {
				proto := p.Protocol
				if proto == "" {
					proto = "tcp"
				}
				rows = append(rows, publishedPortRow{
					Container:     c.Container,
					Service:       c.Service,
					Engine:        engName,
					Network:       "bridge",
					State:         c.State,
					HostIP:        normalizeBindIP(p.HostIP),
					HostPort:      p.HostPort,
					ContainerPort: p.ContainerPort,
					Protocol:      proto,
					Unmanaged:     true,
				})
			}
		}
	}

	sort.Slice(rows, func(i, j int) bool {
		if rows[i].HostPort != rows[j].HostPort {
			return rows[i].HostPort < rows[j].HostPort
		}
		if rows[i].Protocol != rows[j].Protocol {
			return rows[i].Protocol < rows[j].Protocol
		}
		if rows[i].Stack != rows[j].Stack {
			return rows[i].Stack < rows[j].Stack
		}
		return rows[i].Container < rows[j].Container
	})
	if rows == nil {
		rows = []publishedPortRow{}
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(rows)
}
