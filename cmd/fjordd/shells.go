package main

import (
	"log"
	"sync"
	"time"

	"github.com/daemonless/fjord/pkg/engine"
)

// openShells are the terminal sessions this fjordd has open, so it can close
// them on the way out.
//
// Closing is what ends the shell's process: dropping the stream alone leaves
// it running, and podman then refuses to remove the container ("active exec
// sessions") -- an update of it fails. fjordd used to die on SIGTERM without
// running any of that, so every restart stranded whatever terminals were
// open. jupiter had seerr shells 23 hours old, from restarts that day.
type trackedShell struct {
	stackName string
	sessionID string
	closeConn func()
}

var openShells = struct {
	sync.Mutex
	m map[engine.ExecSession]trackedShell
}{m: map[engine.ExecSession]trackedShell{}}

func trackShell(s engine.ExecSession) (untrack func()) {
	return trackStackShellSession(s, "", "", nil)
}

func trackShellSession(s engine.ExecSession, sessionID string, closeConn func()) (untrack func()) {
	return trackStackShellSession(s, "", sessionID, closeConn)
}

func trackStackShellSession(s engine.ExecSession, stackName, sessionID string, closeConn func()) (untrack func()) {
	openShells.Lock()
	openShells.m[s] = trackedShell{stackName: stackName, sessionID: sessionID, closeConn: closeConn}
	openShells.Unlock()
	return func() {
		openShells.Lock()
		delete(openShells.m, s)
		openShells.Unlock()
	}
}

// closeShellsForStack closes every persistent and ephemeral terminal open in
// stackName so container stop, recreate, restore, or delete is never blocked by
// an active exec session or busy mount.
func closeShellsForStack(stackName string) {
	if stackName == "" {
		return
	}
	pShells.closeForStack(stackName)

	type target struct {
		sess      engine.ExecSession
		closeConn func()
	}
	openShells.Lock()
	var targets []target
	for s, meta := range openShells.m {
		if meta.stackName == stackName {
			targets = append(targets, target{sess: s, closeConn: meta.closeConn})
		}
	}
	openShells.Unlock()
	var wg sync.WaitGroup
	for _, t := range targets {
		wg.Add(1)
		go func(tg target) {
			defer wg.Done()
			if tg.closeConn != nil {
				tg.closeConn()
			}
			_ = tg.sess.Close()
		}(t)
	}
	wg.Wait()
}

// closeShellsForSessions closes both the WebSocket and the underlying exec
// session for every open terminal owned by one of sessionIDs.
func closeShellsForSessions(sessionIDs []string) {
	if len(sessionIDs) == 0 {
		return
	}
	pShells.closeForSessions(sessionIDs)
	revoked := make(map[string]bool, len(sessionIDs))
	for _, id := range sessionIDs {
		if id != "" {
			revoked[id] = true
		}
	}
	if len(revoked) == 0 {
		return
	}
	type target struct {
		sess      engine.ExecSession
		closeConn func()
	}
	openShells.Lock()
	var targets []target
	for s, meta := range openShells.m {
		if meta.sessionID != "" && revoked[meta.sessionID] {
			targets = append(targets, target{sess: s, closeConn: meta.closeConn})
		}
	}
	openShells.Unlock()
	for _, t := range targets {
		go func() {
			if t.closeConn != nil {
				t.closeConn()
			}
			_ = t.sess.Close()
		}()
	}
}

// closeShells closes every open terminal, waiting at most wait: a wedged
// engine must not keep fjordd from stopping.
func closeShells(wait time.Duration) {
	pList := pShells.closeAll()
	openShells.Lock()
	shells := make([]engine.ExecSession, 0, len(openShells.m))
	for s := range openShells.m {
		shells = append(shells, s)
	}
	openShells.Unlock()
	total := len(shells) + len(pList)
	if total == 0 {
		return
	}
	log.Printf("closing %d open terminal(s)", total)
	done := make(chan struct{})
	go func() {
		var wg sync.WaitGroup
		for _, ps := range pList {
			wg.Add(1)
			go func(p *persistentShell) { defer wg.Done(); p.terminate(true) }(ps)
		}
		for _, s := range shells {
			wg.Add(1)
			go func() { defer wg.Done(); s.Close() }()
		}
		wg.Wait()
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(wait):
		log.Printf("terminals still closing after %s; stopping anyway", wait)
	}
}
