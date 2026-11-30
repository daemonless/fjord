package main

import (
	"context"
	"fmt"
	"io"
	"net"
	"runtime"
	"sort"
	"strings"

	composepkg "github.com/daemonless/fjord/pkg/compose"
	"github.com/daemonless/fjord/pkg/engine"
	"github.com/daemonless/fjord/pkg/hostnet"
	"github.com/daemonless/fjord/pkg/stack"
)

// keepAddresses pins, in the compose, the address each service holds right
// now on a fjord pool network, and returns what it pinned.
//
// Called before an update, after anything that starts a stack, and at
// fjordd start for stacks already running. host-local hands out the next
// address after the last one it gave, not the lowest free, so a recreated
// container moves: tautulli went .200 -> .201 on an update and every
// bookmark broke. And its reservations live in /var/run, which a reboot
// empties: every pool address was handed out again from the bottom of the
// range (pooled .232 -> .230). Pinning the address a service already has is
// the only thing that survives a recreate, a stop, and a reboot.
//
// On a DHCP network the MAC is pinned instead: the lease follows the MAC,
// and an unpinned epair's MAC comes from its unit number, so it changed
// whenever another container took that number first (.122 -> .120 on
// netlab). Pinning the address there would bypass the router's lease.
//
// Left alone: whatever the operator already pinned, static networks (nothing
// allocates), and a stack's private segment (its services find each other
// by name).
func (s *server) keepAddresses(ctx context.Context, st *stack.Stack) (kept, skipped []string) {
	be := s.backendFor(st)
	if caps := be.Capabilities(); !caps.PinServices || caps.KeepsAddresses || st.Compose == "" {
		return nil, nil
	}
	status, err := be.Status(ctx, st)
	if err != nil {
		return nil, nil
	}
	private := map[string]bool{}
	if list, err := s.manager.List(); err == nil {
		for _, other := range list {
			private[privateNetworkName(other.Name)] = true
			private[s.stackPrivateNetwork(other.Name)] = true
			private[legacyPrivateNetworkName(other.Name)] = true
		}
	}
	held := map[string]map[string]string{} // service -> network -> address
	ids := map[string]string{}             // service -> container
	macs := map[string]map[string]string{} // service -> network -> MAC, where reported
	for _, c := range status.Containers {
		if c.Service != "" && c.MACs != nil {
			macs[c.Service] = c.MACs
		}
		if c.Service != "" && c.Addresses != nil {
			held[c.Service] = c.Addresses
		}
		if c.Service != "" {
			ids[c.Service] = c.ID
		}
	}
	// What other stacks have, worked out once and only if something is to be
	// pinned: an address another stack has is never pinned here (see
	// takenAddresses), it is reported.
	var taken map[string]addrHolder
	// Pinned into the compose as it is on disk now, not st's copy: st was
	// loaded when the action started, and an install's stream runs on through
	// its stay-up watch. Saving that copy at the end undid a Save made
	// meanwhile -- host networking set during the watch came back as the old
	// networks with this MAC pinned (netlab, type test).
	pin := func(compose string) string {
		kept, skipped = nil, nil
		per := composepkg.ServiceAttachments(compose)
		svcs := make([]string, 0, len(per))
		for svc := range per {
			svcs = append(svcs, svc)
		}
		sort.Strings(svcs)
		for _, svc := range svcs {
			for _, a := range per[svc] {
				if private[a.Network] {
					continue
				}
				n, ok := hostnet.Get(a.Network)
				if !ok || n.Static {
					continue
				}
				if n.DHCP {
					if a.MAC != "" {
						continue
					}
					mac := macs[svc][a.Network] // podman's report (Linux)
					if mac == "" {
						mac = hostnet.MACOf(a.Network, ids[svc]) // CNI's state (FreeBSD)
					}
					if mac == "" {
						continue
					}
					out, err := composepkg.PinMAC(compose, svc, a.Network, mac)
					if err != nil || out == compose {
						continue
					}
					compose = out
					kept = append(kept, fmt.Sprintf("kept %s's MAC %s on %s, %s", svc, mac, a.Network, macLeaseNote))
					continue
				}
				if a.IP != "" {
					continue
				}
				ip := held[svc][a.Network]
				if parsed := net.ParseIP(ip); parsed == nil || parsed.To4() == nil {
					continue
				}
				if taken == nil {
					taken = s.takenAddresses(ctx, st.Name)
				}
				if h, ok := taken[a.Network+"|"+ip]; ok {
					skipped = append(skipped, clashText(svc, ip, a.Network, h, fixOnStackPage))
					continue
				}
				out, err := composepkg.PinAddress(compose, svc, a.Network, ip)
				if err != nil || out == compose {
					continue
				}
				compose = out
				kept = append(kept, fmt.Sprintf("kept %s on %s (%s)", svc, ip, a.Network))
			}
		}
		return compose
	}
	saved, err := s.manager.Update(st.Name, func(fresh *stack.Stack) error {
		fresh.Compose = pin(fresh.Compose)
		return nil
	})
	if err != nil {
		return []string{"could not keep addresses: " + err.Error()}, skipped
	}
	st.Compose = saved.Compose
	if len(kept) == 0 {
		return nil, skipped
	}
	return kept, skipped
}

// keptNote is the Output preamble for keepAddresses.
func keptNote(kept, skipped []string) string {
	note := clashNote(skipped)
	if len(kept) == 0 {
		return note
	}
	return note + "[fjord] " + strings.Join(kept, "\n[fjord] ") +
		" -- pinned in the compose so it keeps this address\n"
}

// keepAfter streams out, then pins the addresses the stack came up with and
// appends what it pinned. Runs as soon as the stay-up check starts (the
// containers are already up and hold their addresses), or at EOF when there
// is no stay-up check, so downstream naming sees the pinned compose right
// away instead of waiting out the full check window.
func (s *server) keepAfter(ctx context.Context, st *stack.Stack, out io.ReadCloser) io.ReadCloser {
	r := &watchThenReader{
		r:    out,
		c:    out,
		once: func() string { return keptNote(s.keepAddresses(ctx, st)) },
	}
	r.check = &lineWatch{prefix: engine.WatchStartPrefix, seen: r.trigger}
	return r
}

// watchThenReader runs once when WatchStartPrefix appears in r (or at EOF if
// no watch starts) and injects its non-empty output right after that chunk.
type watchThenReader struct {
	r       io.Reader
	c       io.Closer
	once    func() string
	check   *lineWatch
	done    bool
	pending io.Reader
}

func (w *watchThenReader) trigger() {
	if w.done {
		return
	}
	w.done = true
	if note := w.once(); note != "" {
		w.pending = strings.NewReader(note)
	}
}

func (w *watchThenReader) Read(p []byte) (int, error) {
	if w.pending != nil {
		n, err := w.pending.Read(p)
		if err == io.EOF {
			w.pending = nil
			if n > 0 {
				return n, nil
			}
		} else {
			return n, err
		}
	}
	n, err := w.r.Read(p)
	if n > 0 {
		_, _ = w.check.Write(p[:n])
	}
	if err == io.EOF {
		w.trigger()
		if w.pending != nil {
			if n > 0 {
				return n, nil
			}
			return w.Read(p)
		}
	}
	return n, err
}

func (w *watchThenReader) Close() error { return w.c.Close() }

// thenReader reads r, then whatever after returns, once.
type thenReader struct {
	r     io.Reader
	c     io.Closer
	after func() string
	tail  io.Reader
}

func (t *thenReader) Read(p []byte) (int, error) {
	if t.tail != nil {
		return t.tail.Read(p)
	}
	n, err := t.r.Read(p)
	if err == io.EOF {
		t.tail = strings.NewReader(t.after())
		if n > 0 {
			return n, nil
		}
		return t.tail.Read(p)
	}
	return n, err
}

func (t *thenReader) Close() error { return t.c.Close() }

// macLeaseNote is what a pinned MAC does for a DHCP lease. On Linux netavark
// names each container to the DHCP server by its own id (option 61), which a
// recreate changes: the server hands out a new address unless it holds a
// reservation for the MAC (netlab-linux: .183 -> .184 with the MAC kept).
var macLeaseNote = map[bool]string{
	true:  "which its DHCP lease follows",
	false: "so a reservation for it on your DHCP server keeps its address (podman names each container to the server by its own id)",
}[runtime.GOOS != "linux"]
