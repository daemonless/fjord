package main

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"log"
	"regexp"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unicode"

	"github.com/daemonless/fjord/pkg/engine"
)

const (
	persistentRingBytes      = 256 * 1024
	maxShellsPerContainer    = 4
	maxPersistentShellsTotal = 24
	maxShellNameRunes        = 32
	detachedShellTTL         = 4 * time.Hour
	shellStartTimeout        = 30 * time.Second

	// WebSocket close codes in the application range (4000-4999).
	closeShellExited = 4003 // shell process inside the container exited (e.g. ^D / exit)
	closeShellClosed = 4004 // shell explicitly closed via Close shell or stack stop
)

var (
	errShellExited          = errors.New("shell session has exited")
	pendingShellWaitTimeout = 5 * time.Second
)

// shellRing is a bounded scrollback buffer that trims at UTF-8 rune boundaries
// so reattaching to a persistent shell never starts mid-character.
type shellRing struct {
	buf []byte
	max int
}

func newShellRing(max int) shellRing {
	return shellRing{max: max}
}

// termQueryRe matches terminal inquiry sequences (DSR cursor/status reports
// `\x1b[5n` / `\x1b[6n`, DA1/DA2/DA3 `\x1b[...c`, XTVERSION `\x1b[>q`, and OSC
// color queries `\x1b]10;?\x07` / `\x1b]11;?\x1b\\`) so replaying historical
// scrollback into xterm.js never triggers synthetic stdin replies like `;157R`.
var termQueryRe = regexp.MustCompile(`\x1b\[(?:\??[56]n|[>=\?]?0?c|>0?q)|\x1b\]1[012];\?(?:\x07|\x1b\\)`)

func stripTerminalQueries(p []byte) []byte {
	if bytes.IndexByte(p, 0x1b) < 0 {
		return p
	}
	return termQueryRe.ReplaceAll(p, nil)
}

func (r *shellRing) Write(p []byte) {
	p = stripTerminalQueries(p)
	if r.max <= 0 || len(p) == 0 {
		return
	}
	if len(p) >= r.max {
		start := trimUTF8Lead(p[len(p)-r.max:])
		r.buf = append(r.buf[:0], start...)
		return
	}
	if len(r.buf)+len(p) > r.max {
		drop := len(r.buf) + len(p) - r.max
		kept := trimUTF8Lead(r.buf[drop:])
		copy(r.buf, kept)
		r.buf = r.buf[:len(kept)]
	}
	r.buf = append(r.buf, p...)
}

func (r *shellRing) Bytes() []byte {
	if len(r.buf) == 0 {
		return nil
	}
	cp := make([]byte, len(r.buf))
	copy(cp, r.buf)
	return cp
}

func trimUTF8Lead(b []byte) []byte {
	// Skip up to 3 leading UTF-8 continuation bytes (10xxxxxx).
	for i := 0; i < 3 && len(b) > 0; i++ {
		if (b[0] & 0xC0) != 0x80 {
			break
		}
		b = b[1:]
	}
	return b
}

type shellSub struct {
	ch        chan []byte
	dropped   atomic.Int64
	sessionID string
	closeConn func()
}

type persistentShellInfo struct {
	ID        string    `json:"id"`
	Num       int       `json:"num"`
	Name      string    `json:"name,omitempty"`
	Container string    `json:"container"`
	CreatedAt time.Time `json:"createdAt"`
	Attached  int       `json:"attached"`
}

type persistentShell struct {
	id           string
	num          int
	stack        string
	container    string
	ownerSession string
	createdAt    time.Time
	sess         engine.ExecSession
	done         chan struct{}
	closeOnce    sync.Once
	resizeMu     sync.Mutex
	pending      bool
	ready        chan struct{}
	cancel       context.CancelFunc
	resolved     *persistentShell
	resolveErr   error

	mu          sync.Mutex
	name        string
	ring        shellRing
	subs        map[*shellSub]struct{}
	detachedAt  time.Time
	lastActive  time.Time
	cols        int
	rows        int
	exited      bool
	explicitEnd bool
	noShell     bool
}

type persistentShellHub struct {
	mu        sync.Mutex
	byID      map[string]*persistentShell
	startOnce sync.Once
	stopOnce  sync.Once
	stopCh    chan struct{}
}

var pShells = &persistentShellHub{
	byID:   map[string]*persistentShell{},
	stopCh: make(chan struct{}),
}

func startPersistentShellReaper() {
	pShells.startOnce.Do(func() {
		go pShells.reapLoop()
	})
}

func newShellID() string {
	var b [6]byte
	_, _ = rand.Read(b[:])
	return hex.EncodeToString(b[:])
}

func (h *persistentShellHub) reapLoop() {
	t := time.NewTicker(time.Minute)
	defer t.Stop()
	for {
		select {
		case <-h.stopCh:
			return
		case <-t.C:
			h.reapExpired(time.Now(), detachedShellTTL)
		}
	}
}

func (h *persistentShellHub) reapExpired(now time.Time, ttl time.Duration) {
	var expired []*persistentShell
	h.mu.Lock()
	for id, ps := range h.byID {
		if ps.pending {
			continue
		}
		ps.mu.Lock()
		idle := len(ps.subs) == 0 && !ps.detachedAt.IsZero() && now.Sub(ps.detachedAt) > ttl
		ps.mu.Unlock()
		if idle {
			delete(h.byID, id)
			expired = append(expired, ps)
		}
	}
	h.mu.Unlock()
	for _, ps := range expired {
		log.Printf("exec %s/%s: reaping idle detached persistent shell %s (idle > %s)", ps.stack, ps.container, ps.id, ttl)
		ps.terminate(true)
	}
}

func (h *persistentShellHub) list(stackName, container string) []persistentShellInfo {
	h.mu.Lock()
	var list []*persistentShell
	for _, ps := range h.byID {
		if !ps.pending && ps.stack == stackName && (container == "" || ps.container == container) {
			list = append(list, ps)
		}
	}
	h.mu.Unlock()

	out := make([]persistentShellInfo, 0, len(list))
	for _, ps := range list {
		ps.mu.Lock()
		if !ps.exited {
			out = append(out, persistentShellInfo{
				ID:        ps.id,
				Num:       ps.num,
				Name:      ps.name,
				Container: ps.container,
				CreatedAt: ps.createdAt,
				Attached:  len(ps.subs),
			})
		}
		ps.mu.Unlock()
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].Container != out[j].Container {
			return out[i].Container < out[j].Container
		}
		return out[i].Num < out[j].Num
	})
	return out
}

// waitPendingShells cancels all in-flight pending shell handshakes and waits
// for each placeholder's ready channel to close (meaning openFn has either
// finished and installed ps or aborted and closed sess), bounded by timeout.
func waitPendingShells(pending []*persistentShell, timeout time.Duration) {
	if len(pending) == 0 {
		return
	}
	for _, p := range pending {
		if p.cancel != nil {
			p.cancel()
		}
	}
	timer := time.NewTimer(timeout)
	defer timer.Stop()
	for _, p := range pending {
		if p.ready == nil {
			continue
		}
		select {
		case <-p.ready:
		case <-timer.C:
			return
		}
	}
}

// attachPending waits for a pending placeholder to finish opening and returns
// the installed shell if it is still alive.
func attachPending(p *persistentShell) (*persistentShell, bool, error) {
	if p.ready != nil {
		<-p.ready
	}
	if resolved := p.resolved; resolved != nil {
		resolved.mu.Lock()
		alive := !resolved.exited
		resolved.mu.Unlock()
		if alive {
			return resolved, true, nil
		}
		return nil, false, errShellExited
	}
	if p.resolveErr != nil {
		return nil, false, p.resolveErr
	}
	return nil, false, errShellExited
}

// acquire finds an existing persistent shell (by id, or the first active shell
// on stack/container when forceNew is false) or spawns a new one via openFn.
func (h *persistentShellHub) acquire(stackName, container, wantID string, forceNew bool, initialName, ownerSession string, openFn func(ctx context.Context) (engine.ExecSession, error)) (*persistentShell, bool, error) {
	h.mu.Lock()
	if wantID != "" && !forceNew {
		if ps, ok := h.byID[wantID]; ok && ps.stack == stackName && ps.container == container {
			if ps.pending {
				h.mu.Unlock()
				return attachPending(ps)
			}
			ps.mu.Lock()
			alive := !ps.exited
			ps.mu.Unlock()
			if alive {
				h.mu.Unlock()
				return ps, true, nil
			}
		}
		h.mu.Unlock()
		return nil, false, errShellExited
	}
	if !forceNew {
		var best *persistentShell
		var pendingBest *persistentShell
		for _, ps := range h.byID {
			if ps.stack != stackName || ps.container != container {
				continue
			}
			if ps.pending {
				if pendingBest == nil || ps.num < pendingBest.num {
					pendingBest = ps
				}
				continue
			}
			ps.mu.Lock()
			alive := !ps.exited
			ps.mu.Unlock()
			if alive && (best == nil || ps.num < best.num) {
				best = ps
			}
		}
		if best != nil {
			h.mu.Unlock()
			return best, true, nil
		}
		if pendingBest != nil {
			h.mu.Unlock()
			return attachPending(pendingBest)
		}
	}

	// Enforce per-container and global limits and reserve the slot before spawning.
	perCtr := 0
	usedNums := map[int]bool{}
	for _, ps := range h.byID {
		if ps.stack == stackName && ps.container == container {
			perCtr++
			usedNums[ps.num] = true
		}
	}
	if perCtr >= maxShellsPerContainer {
		h.mu.Unlock()
		return nil, false, fmt.Errorf("maximum of %d persistent shells already open for %s; close one first", maxShellsPerContainer, container)
	}
	if len(h.byID) >= maxPersistentShellsTotal {
		h.mu.Unlock()
		return nil, false, fmt.Errorf("maximum of %d persistent shells already open on this host; close an unused shell first", maxPersistentShellsTotal)
	}
	num := 1
	for usedNums[num] {
		num++
	}
	cleanName := ""
	if forceNew {
		cleanName = cleanShellName(initialName)
	}
	id := newShellID()
	openCtx, cancel := context.WithCancel(context.Background())
	placeholder := &persistentShell{
		id:           id,
		num:          num,
		name:         cleanName,
		stack:        stackName,
		container:    container,
		ownerSession: ownerSession,
		pending:      true,
		ready:        make(chan struct{}),
		cancel:       cancel,
	}
	h.byID[id] = placeholder
	h.mu.Unlock()

	readyClosed := false
	finishReady := func() {
		if !readyClosed {
			readyClosed = true
			close(placeholder.ready)
		}
	}
	defer func() {
		cancel()
		finishReady()
	}()

	sess, err := openFn(openCtx)
	if err != nil {
		h.mu.Lock()
		if h.byID[id] == placeholder {
			delete(h.byID, id)
		}
		placeholder.resolveErr = err
		finishReady()
		h.mu.Unlock()
		return nil, false, err
	}

	now := time.Now()
	ps := &persistentShell{
		id:           id,
		num:          num,
		name:         cleanName,
		stack:        stackName,
		container:    container,
		ownerSession: ownerSession,
		createdAt:    now,
		sess:         sess,
		done:         make(chan struct{}),
		ring:         newShellRing(persistentRingBytes),
		subs:         map[*shellSub]struct{}{},
		detachedAt:   now,
		lastActive:   now,
	}

	h.mu.Lock()
	if h.byID[id] != placeholder {
		h.mu.Unlock()
		_ = sess.Close()
		placeholder.resolveErr = fmt.Errorf("shell session canceled before attach")
		finishReady()
		return nil, false, placeholder.resolveErr
	}
	h.byID[ps.id] = ps
	placeholder.resolved = ps
	finishReady()
	h.mu.Unlock()

	go ps.readLoop(h)
	return ps, false, nil
}

func cleanShellName(raw string) string {
	var b strings.Builder
	count := 0
	for _, r := range strings.TrimSpace(raw) {
		if unicode.IsControl(r) {
			continue
		}
		b.WriteRune(r)
		count++
		if count >= maxShellNameRunes {
			break
		}
	}
	return strings.TrimSpace(b.String())
}

func (ps *persistentShell) getName() string {
	ps.mu.Lock()
	defer ps.mu.Unlock()
	return ps.name
}

func (h *persistentShellHub) renameByID(stackName, id, rawName string) (persistentShellInfo, bool) {
	h.mu.Lock()
	ps, ok := h.byID[id]
	if !ok || ps.pending || (stackName != "" && ps.stack != stackName) {
		h.mu.Unlock()
		return persistentShellInfo{}, false
	}
	h.mu.Unlock()

	clean := cleanShellName(rawName)
	ps.mu.Lock()
	defer ps.mu.Unlock()
	if ps.exited {
		return persistentShellInfo{}, false
	}
	ps.name = clean
	return persistentShellInfo{
		ID:        ps.id,
		Num:       ps.num,
		Name:      ps.name,
		Container: ps.container,
		CreatedAt: ps.createdAt,
		Attached:  len(ps.subs),
	}, true
}

func (h *persistentShellHub) closeByID(stackName, id string) bool {
	h.mu.Lock()
	ps, ok := h.byID[id]
	if !ok || (stackName != "" && ps.stack != stackName) {
		h.mu.Unlock()
		return false
	}
	delete(h.byID, id)
	pending := ps.pending
	h.mu.Unlock()
	if pending {
		waitPendingShells([]*persistentShell{ps}, pendingShellWaitTimeout)
	} else {
		ps.terminate(true)
	}
	return true
}

func (h *persistentShellHub) closeForStack(stackName string) {
	if stackName == "" {
		return
	}
	h.mu.Lock()
	var targets []*persistentShell
	var pendingTargets []*persistentShell
	for id, ps := range h.byID {
		if ps.stack == stackName {
			delete(h.byID, id)
			if ps.pending {
				pendingTargets = append(pendingTargets, ps)
			} else {
				targets = append(targets, ps)
			}
		}
	}
	h.mu.Unlock()
	for _, p := range pendingTargets {
		if p.cancel != nil {
			p.cancel()
		}
	}
	var wg sync.WaitGroup
	for _, ps := range targets {
		wg.Add(1)
		go func(p *persistentShell) {
			defer wg.Done()
			p.terminate(true)
		}(ps)
	}
	if len(pendingTargets) > 0 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			waitPendingShells(pendingTargets, pendingShellWaitTimeout)
		}()
	}
	wg.Wait()
}

func (h *persistentShellHub) closeForSessions(sessionIDs []string) {
	revoked := map[string]bool{}
	for _, id := range sessionIDs {
		if id != "" {
			revoked[id] = true
		}
	}
	if len(revoked) == 0 {
		return
	}
	h.mu.Lock()
	var killShells []*persistentShell
	var pendingTargets []*persistentShell
	var inspectShells []*persistentShell
	for id, ps := range h.byID {
		if ps.ownerSession != "" && revoked[ps.ownerSession] {
			delete(h.byID, id)
			if ps.pending {
				pendingTargets = append(pendingTargets, ps)
			} else {
				killShells = append(killShells, ps)
			}
		} else if !ps.pending {
			inspectShells = append(inspectShells, ps)
		}
	}
	h.mu.Unlock()

	for _, ps := range killShells {
		go ps.terminate(true)
	}
	for _, ps := range inspectShells {
		ps.disconnectSessions(revoked)
	}
	waitPendingShells(pendingTargets, pendingShellWaitTimeout)
}

func (h *persistentShellHub) closeAll() []*persistentShell {
	h.mu.Lock()
	all := make([]*persistentShell, 0, len(h.byID))
	var pendingTargets []*persistentShell
	for id, ps := range h.byID {
		delete(h.byID, id)
		if ps.pending {
			pendingTargets = append(pendingTargets, ps)
		} else {
			all = append(all, ps)
		}
	}
	h.mu.Unlock()
	waitPendingShells(pendingTargets, pendingShellWaitTimeout)
	return all
}

func (ps *persistentShell) readLoop(h *persistentShellHub) {
	var total int64
	var head []byte
	buf := make([]byte, 8192)
	for {
		n, err := ps.sess.Read(buf)
		if n > 0 {
			total += int64(n)
			if len(head) < noShellHead {
				head = append(head, buf[:min(n, noShellHead-len(head))]...)
			}
			chunk := make([]byte, n)
			copy(chunk, buf[:n])

			ps.mu.Lock()
			ps.ring.Write(chunk)
			ps.lastActive = time.Now()
			for sub := range ps.subs {
				select {
				case sub.ch <- chunk:
				default:
					sub.dropped.Add(int64(n))
				}
			}
			ps.mu.Unlock()
		}
		if err != nil {
			log.Printf("exec %s/%s (%s): persistent session ended after %d bytes: %v", ps.stack, ps.container, ps.id, total, err)
			ns := noShellOutput(head, total, time.Since(ps.createdAt))

			h.mu.Lock()
			if cur := h.byID[ps.id]; cur == ps {
				delete(h.byID, ps.id)
			}
			h.mu.Unlock()

			ps.mu.Lock()
			ps.exited = true
			ps.noShell = ns
			subs := make([]*shellSub, 0, len(ps.subs))
			for sub := range ps.subs {
				delete(ps.subs, sub)
				subs = append(subs, sub)
			}
			ps.mu.Unlock()

			for _, sub := range subs {
				close(sub.ch)
			}
			ps.closeOnce.Do(func() {
				_ = ps.sess.Close()
				close(ps.done)
			})
			return
		}
	}
}

func (ps *persistentShell) subscribe(sessionID string, closeConn func()) (replay []byte, sub *shellSub, ok bool) {
	ps.mu.Lock()
	defer ps.mu.Unlock()
	if ps.exited {
		return nil, nil, false
	}
	sub = &shellSub{
		ch:        make(chan []byte, 256),
		sessionID: sessionID,
		closeConn: closeConn,
	}
	ps.subs[sub] = struct{}{}
	ps.detachedAt = time.Time{}
	return ps.ring.Bytes(), sub, true
}

func (ps *persistentShell) unsubscribe(sub *shellSub) {
	ps.mu.Lock()
	if _, exists := ps.subs[sub]; exists {
		delete(ps.subs, sub)
		close(sub.ch)
		if len(ps.subs) == 0 {
			ps.detachedAt = time.Now()
		}
	}
	ps.mu.Unlock()
}

func (ps *persistentShell) disconnectSessions(revoked map[string]bool) {
	ps.mu.Lock()
	var closers []func()
	for sub := range ps.subs {
		if sub.sessionID != "" && revoked[sub.sessionID] && sub.closeConn != nil {
			closers = append(closers, sub.closeConn)
		}
	}
	ps.mu.Unlock()
	for _, fn := range closers {
		fn()
	}
}

func (ps *persistentShell) writeInput(p []byte) error {
	ps.mu.Lock()
	ps.lastActive = time.Now()
	ps.mu.Unlock()
	_, err := ps.sess.Write(p)
	return err
}

func (ps *persistentShell) resize(cols, rows int, nudge bool) {
	if cols <= 0 || rows <= 0 {
		return
	}
	ps.resizeMu.Lock()
	defer ps.resizeMu.Unlock()
	ps.mu.Lock()
	same := ps.cols == cols && ps.rows == rows
	ps.cols = cols
	ps.rows = rows
	ps.mu.Unlock()
	if nudge && same && cols > 2 {
		_ = ps.sess.Resize(cols-1, rows)
	}
	_ = ps.sess.Resize(cols, rows)
}

func (ps *persistentShell) terminate(explicit bool) {
	ps.mu.Lock()
	if explicit {
		ps.explicitEnd = true
	}
	ps.exited = true
	subs := make([]*shellSub, 0, len(ps.subs))
	for sub := range ps.subs {
		delete(ps.subs, sub)
		subs = append(subs, sub)
	}
	ps.mu.Unlock()

	for _, sub := range subs {
		close(sub.ch)
	}
	ps.closeOnce.Do(func() {
		_ = ps.sess.Close()
		close(ps.done)
	})
}

func (ps *persistentShell) exitStatus() (explicit, noShell bool) {
	ps.mu.Lock()
	defer ps.mu.Unlock()
	return ps.explicitEnd, ps.noShell
}
