package main

import (
	"context"
	"fmt"
	"sort"
	"strings"

	composepkg "github.com/daemonless/fjord/pkg/compose"
	"github.com/daemonless/fjord/pkg/stack"
)

// addrHolder is who else has an address on a network.
type addrHolder struct {
	Stack, Service string
	Pinned         bool // written in its compose; else only held right now
	Running        bool // the other stack has a running container holding or pinning this address
}

// takenAddresses is every address another stack has, keyed network|address:
// the ones pinned in its compose, running or not, and the ones its running
// containers hold without a pin.
//
// Both kinds matter. Auto-assignment and auto-pinning avoid every taken address
// (running or stopped) so a DHCP lease never lands on a stopped stack's pin,
// while explicit Save/Up only hard-blocks on Running holders and warns when a
// stopped stack shares the address (so migrating an IP from a stopped stack to
// its replacement works smoothly).
func (s *server) takenAddresses(ctx context.Context, self string) map[string]addrHolder {
	taken := map[string]addrHolder{}
	list, err := s.manager.List()
	if err != nil {
		return taken
	}
	for _, o := range list {
		if o.Name == self {
			continue
		}
		full, err := s.manager.Get(o.Name)
		if err != nil {
			continue
		}
		status, statusErr := s.backendFor(full).Status(ctx, full)
		stackRunning := false
		if statusErr == nil {
			for _, c := range status.Containers {
				if strings.EqualFold(c.State, "running") {
					stackRunning = true
					break
				}
			}
		} else if full.State != nil && full.State.DesiredState == "running" {
			stackRunning = true
		}
		for svc, atts := range composepkg.ServiceAttachments(full.Compose) {
			for _, a := range atts {
				for _, ip := range []string{a.IP, a.IP6} {
					if ip != "" {
						taken[a.Network+"|"+ip] = addrHolder{o.Name, svc, true, stackRunning}
					}
				}
			}
		}
		if statusErr != nil {
			continue
		}
		for _, c := range status.Containers {
			cRunning := strings.EqualFold(c.State, "running")
			for network, ip := range c.Addresses {
				if ip == "" {
					continue
				}
				key := network + "|" + ip
				if h, pinned := taken[key]; pinned {
					if cRunning {
						h.Running = true
						taken[key] = h
					}
					continue
				}
				if cRunning {
					taken[key] = addrHolder{o.Name, c.Service, false, true}
				}
			}
		}
	}
	return taken
}

// clashes lists, in words, each address a stack pins that another RUNNING stack
// holds. Stopped stacks sharing a pinned IP do not hard-block Save or Start so
// migrating an IP from a stopped fallback stack works; use splitClashes when
// callers want non-blocking warnings for stopped stacks too.
const (
	fixOnStackPage = "in the Services tab"
	fixInWizard    = "under Networking"
)

func clashes(st *stack.Stack, taken map[string]addrHolder, where string) []string {
	blocking, _ := splitClashes(st, taken, where)
	return blocking
}

func splitClashes(st *stack.Stack, taken map[string]addrHolder, where string) (blocking, warnings []string) {
	for svc, atts := range composepkg.ServiceAttachments(st.Compose) {
		for _, a := range atts {
			for _, ip := range []string{a.IP, a.IP6} {
				if h, ok := taken[a.Network+"|"+ip]; ok && ip != "" {
					if h.Running {
						blocking = append(blocking, clashText(svc, ip, a.Network, h, where))
					} else {
						warnings = append(warnings, stoppedClashText(ip, a.Network, h))
					}
				}
			}
		}
	}
	sort.Strings(blocking)
	sort.Strings(warnings)
	return blocking, warnings
}

func stoppedClashText(ip, network string, h addrHolder) string {
	who := h.Stack
	if h.Service != "" && h.Service != h.Stack {
		who += " (" + h.Service + ")"
	}
	return fmt.Sprintf("%s on %s is also assigned to stopped stack %s; starting both at once will conflict.", ip, network, who)
}

func clashText(svc, ip, network string, h addrHolder, where string) string {
	whose := "is " + h.Stack + "'s address"
	if !h.Pinned {
		whose = "is in use by " + h.Stack
	}
	if h.Service != "" && h.Service != h.Stack {
		whose += " (" + h.Service + ")"
	}
	return fmt.Sprintf("%s on %s %s -- give %s another address %s", ip, network, whose, svc, where)
}

// clashNote is the Output preamble for addresses keepAddresses would not pin.
func clashNote(skipped []string) string {
	if len(skipped) == 0 {
		return ""
	}
	return "[fjord] not pinned, the address is taken: " + strings.Join(skipped, "\n[fjord] not pinned, the address is taken: ") + "\n"
}
