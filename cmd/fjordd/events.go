package main

import (
	"encoding/json"
	"fmt"
	"github.com/daemonless/fjord/pkg/engine"
	"net/http"
	"sort"
	"strings"
	"sync"
	"time"
)

// eventHub is a minimal SSE pub/sub: each subscriber gets a buffered channel,
// and publish fans a message out to all of them. A slow subscriber is dropped
// (skipped) rather than allowed to block the publisher. One server-side status
// loop (runEventLoop) feeds every connected browser, replacing per-tab polling.
type eventHub struct {
	mu   sync.Mutex
	subs map[chan []byte]string
}

func newEventHub() *eventHub {
	return &eventHub{subs: map[chan []byte]string{}}
}

func (h *eventHub) subscribe() chan []byte {
	return h.subscribeSession("")
}

func (h *eventHub) subscribeSession(sessionID string) chan []byte {
	ch := make(chan []byte, 16)
	h.mu.Lock()
	h.subs[ch] = sessionID
	h.mu.Unlock()
	return ch
}

func (h *eventHub) closeSessions(sessionIDs []string) {
	if h == nil || len(sessionIDs) == 0 {
		return
	}
	revoked := make(map[string]bool, len(sessionIDs))
	for _, id := range sessionIDs {
		if id != "" {
			revoked[id] = true
		}
	}
	if len(revoked) == 0 {
		return
	}
	h.mu.Lock()
	for ch, sid := range h.subs {
		if sid != "" && revoked[sid] {
			delete(h.subs, ch)
			close(ch)
		}
	}
	h.mu.Unlock()
}

func (h *eventHub) unsubscribe(ch chan []byte) {
	h.mu.Lock()
	if _, ok := h.subs[ch]; ok {
		delete(h.subs, ch)
		close(ch)
	}
	h.mu.Unlock()
}

func (h *eventHub) count() int {
	h.mu.Lock()
	defer h.mu.Unlock()
	return len(h.subs)
}

func (h *eventHub) publish(b []byte) {
	h.mu.Lock()
	defer h.mu.Unlock()
	for ch := range h.subs {
		select {
		case ch <- b:
		default: // slow consumer: drop this message rather than stall the hub
		}
	}
}

// handleEvents streams server events to one browser over SSE. The client opens
// a single EventSource and gets stack state-changes pushed as they happen; the
// baseline comes from its initial /api/stacks fetch, so this carries only
// deltas. GET only (guardMutations lets reads through).
func (s *server) handleEvents(w http.ResponseWriter, r *http.Request) {
	flusher, ok := w.(http.Flusher)
	if !ok {
		http.Error(w, "streaming unsupported", http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-cache")
	w.Header().Set("Connection", "keep-alive")

	sid := authSessionFromContext(r.Context())
	ch := s.events.subscribeSession(sid)
	defer s.events.unsubscribe(ch)
	if sid != "" && s.auth != nil && !s.auth.hasSession(sid) {
		return
	}

	fmt.Fprint(w, ": connected\n\n")
	flusher.Flush()

	// A comment ping keeps the connection (and any intermediary proxy) open
	// through idle periods.
	ping := time.NewTicker(25 * time.Second)
	defer ping.Stop()

	for {
		select {
		case <-r.Context().Done():
			return
		case b, ok := <-ch:
			if !ok {
				return
			}
			fmt.Fprintf(w, "data: %s\n\n", b)
			flusher.Flush()
		case <-ping.C:
			if sid != "" && s.auth != nil && !s.auth.hasSession(sid) {
				return
			}
			fmt.Fprint(w, ": ping\n\n")
			flusher.Flush()
		}
	}
}

// runEventLoop watches stack status while at least one client is connected and
// publishes only the stacks whose state changed. This moves polling from every
// browser tab to a single server-side loop; it idles cheaply (no engine calls)
// when nobody is watching. Runs for the life of the process.
func (s *server) runEventLoop() {
	last := map[string]string{} // stack name -> last published state
	idle := 0                   // polls skipped while nobody watches
	for {
		time.Sleep(1500 * time.Millisecond)
		idle++
		watched := s.events.count() > 0
		if !watched && idle < 20 {
			// Nobody watching: skip the (shell-out) status calls between
			// 30 s background passes. Every 30 s the loop still checks each
			// stack's health, runs recovery if needed, and keeps names synced.
			continue
		}
		backgroundTick := idle >= 20
		if backgroundTick {
			idle = 0
			s.triggerSelfHTTPSSync()
		}
		stacks, err := s.manager.List()
		if err != nil {
			continue
		}
		now := time.Now()
		seen := map[string]bool{}
		for _, st := range stacks {
			full, err := s.manager.Get(st.Name)
			if err != nil {
				continue
			}
			seen[full.Name] = true
			// Through liveStatus: a busy engine gives the last state, marked
			// stale, where a timeout here used to publish "unknown" and then
			// the real state again.
			status := s.live.get(s.backendFor(full), full, statusWait)
			s.health.observeContainers(full.Name, &status, now)
			if backgroundTick {
				s.observeStackHealth(full, status, now)
			}
			state := status.State
			// Where Open goes changes without the state changing: a DHCP
			// lease lands after "running". Sent with the status, or the page
			// kept the empty link it saw mid-recreate and opened 10.89.x.
			link := linkHost(stackServices(full, status), ownAddress)
			// The published ports, container health, and live container
			// addresses (including internal bridge IPs) are part of the key:
			// a port changed in .env, a container that transitions from
			// starting to crashed, or a reverse-proxy container receiving a
			// new bridge IP must trigger a push and target/proxy refresh.
			key := fmt.Sprintf("%s|%s|%t|%s|%s|%s", state, link, !status.StaleSince.IsZero(), publishedPorts(status), containerHealthKey(status), containerAddrsKey(status))
			if last[full.Name] == key {
				if backgroundTick && state == "running" && (s.providerUnpinned(full) || hasUnverifiedTargets(full.Name)) {
					s.syncTargets(full, status)
				}
				continue
			}
			// On the first look too: fjordd was down, or nobody watched,
			// while the app moved. syncStack writes only when a name no
			// longer matches, so a quiet start costs one read.
			if state == "running" {
				s.syncTargets(full, status)
			}
			if !watched {
				last[full.Name] = key
				continue // nothing to publish to
			}
			last[full.Name] = key
			if b, err := json.Marshal(map[string]any{
				"type":     "stack",
				"name":     full.Name,
				"state":    state,
				"status":   status,
				"linkHost": link,
			}); err == nil {
				s.events.publish(b)
			}
		}
		// A stack that vanished (deleted): tell clients and forget it.
		for name := range last {
			if !seen[name] {
				delete(last, name)
				s.live.forget(name)
				s.health.reset(name)
				if b, err := json.Marshal(map[string]any{"type": "stack-removed", "name": name}); err == nil {
					s.events.publish(b)
				}
			}
		}
	}
}

// publishStackSnapshot pushes the fresh post-action status of name to open SSE
// watchers right before busy clears, so pages never briefly see an idle stack
// still carrying its pre-action "stopped" status.
func (s *server) publishStackSnapshot(name string) {
	if s == nil || s.events == nil || s.events.count() == 0 || s.manager == nil || s.live == nil {
		return
	}
	full, err := s.manager.Get(name)
	if err != nil {
		return
	}
	s.live.forget(name)
	status := s.live.get(s.backendFor(full), full, statusWait)
	if s.health != nil {
		s.health.observeContainers(full.Name, &status, time.Now())
	}
	link := linkHost(stackServices(full, status), ownAddress)
	if b, err := json.Marshal(map[string]any{
		"type":     "stack",
		"name":     full.Name,
		"state":    status.State,
		"status":   status,
		"linkHost": link,
	}); err == nil {
		s.events.publish(b)
	}
}

// containerHealthKey summarizes each container's state, restart count, and
// detail so a change within "partial" or "running" is published to watchers.
func containerHealthKey(status engine.StackStatus) string {
	var parts []string
	for _, c := range status.Containers {
		parts = append(parts, fmt.Sprintf("%s:%s:%d:%s", c.Name, c.State, c.Restarts, c.Detail))
	}
	sort.Strings(parts)
	return strings.Join(parts, ",")
}

// containerAddrsKey summarizes each container's live addresses (including
// internal bridge IPs) so an IP change on a bridge-networked container such
// as a reverse proxy triggers a target and trusted-proxy refresh.
func containerAddrsKey(status engine.StackStatus) string {
	var parts []string
	for _, c := range status.Containers {
		var addrs []string
		if c.Address != "" {
			addrs = append(addrs, "addr="+c.Address)
		}
		for netName, ip := range c.Addresses {
			if ip != "" {
				addrs = append(addrs, netName+"="+ip)
			}
		}
		if len(addrs) == 0 {
			continue
		}
		sort.Strings(addrs)
		parts = append(parts, c.Name+":"+strings.Join(addrs, "+"))
	}
	sort.Strings(parts)
	return strings.Join(parts, ",")
}

// publishedPorts is every host port a stack's containers publish, sorted,
// so a change of port is a change of state for the watchers.
func publishedPorts(status engine.StackStatus) string {
	var ports []string
	for _, c := range status.Containers {
		for _, p := range c.Ports {
			ports = append(ports, fmt.Sprintf("%d:%d", p.HostPort, p.ContainerPort))
		}
	}
	sort.Strings(ports)
	return strings.Join(ports, ",")
}
