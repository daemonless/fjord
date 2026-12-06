package main

import (
	"context"
	"io"
	"log"
	"slices"
	"strings"
	"sync"
	"time"

	composepkg "github.com/daemonless/fjord/pkg/compose"
	"github.com/daemonless/fjord/pkg/engine"
	"github.com/daemonless/fjord/pkg/history"
	"github.com/daemonless/fjord/pkg/stack"
)

// pendingMarks numbers each pending entry as it is recorded, so an operation
// clears only what was pending before it read the stack: a save landing
// during an update is not applied by it and stays pending. Kept in memory;
// after a restart every entry is older than any operation.
type pendingMarks struct {
	mu  sync.Mutex
	seq uint64
	at  map[string]uint64 // "stack/service" -> its latest mark
}

// now is the mark an operation takes before it reads the stack.
func (p *pendingMarks) now() uint64 {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.seq
}

func (p *pendingMarks) mark(name string, svcs []string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.at == nil {
		p.at = map[string]uint64{}
	}
	p.seq++
	for _, svc := range svcs {
		p.at[name+"/"+svc] = p.seq
	}
}

// after reports whether svc was recorded pending after mark t.
func (p *pendingMarks) after(name, svc string, t uint64) bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.at[name+"/"+svc] > t
}

// recordPending adds the services a Save changed to the stack's pending list,
// for the next start or Apply to recreate.
func (s *server) recordPending(name string, changed []string) {
	if len(changed) == 0 {
		return
	}
	s.pending.mark(name, changed)
	err := s.manager.UpdateState(name, func(st *stack.State) *stack.State {
		if st == nil {
			return nil
		}
		for _, svc := range changed {
			if !slices.Contains(st.PendingServices, svc) {
				st.PendingServices = append(st.PendingServices, svc)
			}
		}
		slices.Sort(st.PendingServices)
		return st
	})
	if err != nil {
		log.Printf("save %s: record changed services: %v", name, err)
	}
}

// pendingFor is the stack's pending list, limited to services it still has:
// one removed since is gone with the next up, not something to recreate.
func (s *server) pendingFor(st *stack.Stack) []string {
	state, err := s.manager.LoadState(st.Name)
	if err != nil || state == nil {
		return nil
	}
	have := map[string]bool{}
	if st.Director != "" {
		for _, svc := range directorServiceNamesFromYAML(st.Director) {
			have[svc] = true
		}
	} else {
		for _, svc := range composepkg.ParseServices(st.Compose, st.EnvMap()) {
			have[svc.Name] = true
		}
	}
	var out []string
	for _, svc := range state.PendingServices {
		if have[svc] {
			out = append(out, svc)
		}
	}
	return out
}

// clearPendingAfter passes stream through and takes done off the pending
// list (nil = all of it) -- those recorded before read, the mark taken before
// the operation read the stack -- once the containers carry the changes: when
// the stay-up check starts, or the stream ends, with no [error] before it. A
// failed recreate leaves them pending, so the banner keeps saying the changes
// are not applied. A failed check does not: the app has its new config, and
// the stack reads as idle from the check's start (watchable).
func (s *server) clearPendingAfter(name string, done []string, read uint64, stream io.ReadCloser) io.ReadCloser {
	watch := &errorWatch{}
	var once sync.Once
	clear := func() {
		once.Do(func() {
			err := s.manager.UpdateState(name, func(st *stack.State) *stack.State {
				if st == nil || len(st.PendingServices) == 0 {
					return nil
				}
				st.PendingServices = slices.DeleteFunc(st.PendingServices, func(svc string) bool {
					return (done == nil || slices.Contains(done, svc)) && !s.pending.after(name, svc, read)
				})
				return st
			})
			if err != nil {
				log.Printf("%s: clear applied changes: %v", name, err)
			}
		})
	}
	check := &lineWatch{prefix: engine.WatchStartPrefix, seen: clear}
	return &thenReader{r: io.TeeReader(io.TeeReader(stream, watch), check), c: stream, after: func() string {
		if !watch.seen {
			clear()
		}
		return ""
	}}
}

// lineWatch calls seen the first time a line starts with prefix, unless an
// [error] line came first. Line by line, so an [error] after the prefix in
// the same chunk does not count against it.
type lineWatch struct {
	prefix string
	seen   func()
	line   []byte // the current line so far, up to len(prefix)
	done   bool
}

func (l *lineWatch) Write(p []byte) (int, error) {
	for _, c := range p {
		if l.done {
			break
		}
		if c == '\n' {
			l.line = l.line[:0]
			continue
		}
		if len(l.line) >= len(l.prefix) {
			continue
		}
		l.line = append(l.line, c)
		switch {
		case string(l.line) == "[error]":
			l.done = true
		case string(l.line) == l.prefix:
			l.done = true
			l.seen()
		}
	}
	return len(p), nil
}

// errorWatch notices an "[error]" line in a stream, across chunk boundaries,
// and keeps the first one.
type errorWatch struct {
	tail []byte // the unfinished line so far, once an [error] is seen the line itself
	seen bool
	line string
}

func (e *errorWatch) Write(p []byte) (int, error) {
	if e.line != "" {
		return len(p), nil
	}
	buf := append(e.tail, p...)
	if !e.seen {
		if i := strings.Index(string(buf), "[error]"); i >= 0 {
			e.seen = true
			buf = buf[i:]
		} else if len(buf) > 8 {
			buf = buf[len(buf)-8:]
		}
	}
	if e.seen {
		if nl := strings.IndexByte(string(buf), '\n'); nl >= 0 {
			e.line = strings.TrimSpace(strings.TrimPrefix(string(buf[:nl]), "[error]"))
			buf = nil
		} else if len(buf) > 512 {
			e.line = strings.TrimSpace(strings.TrimPrefix(string(buf[:512]), "[error]"))
			buf = nil
		}
	}
	e.tail = append([]byte(nil), buf...)
	return len(p), nil
}

// Message is the first [error] line seen, without its tag; "" when none.
func (e *errorWatch) Message() string {
	if e.line != "" {
		return e.line
	}
	if e.seen {
		return strings.TrimSpace(strings.TrimPrefix(string(e.tail), "[error]"))
	}
	return ""
}

// recordOutcome passes stream through and, once it ends, writes the outcome
// on the stack: an [error] becomes LastFailure (and a log line), a clean end
// clears one. The stream is what the page shows; this is what stays once
// the page is gone.
//
// note, when not nil, also becomes the action's History entry.
func (s *server) recordOutcome(name, action string, note *histNote, stream io.ReadCloser) io.ReadCloser {
	watch := &errorWatch{}
	kept := outputs.current(name, action)
	var r io.Reader = io.TeeReader(io.TeeReader(stream, watch), kept)
	var ex *history.ExcerptWriter
	if note != nil && (note.action == history.Update || note.action == history.Rollback) {
		ex = history.NewExcerptWriter()
		r = io.TeeReader(r, ex)
	}
	return &thenReader{r: r, c: stream, after: func() string {
		kept.finish()
		if watch.seen && ex != nil && note != nil {
			note.excerpt = ex.String()
		}
		s.settleOutcome(name, action, note, watch.seen, watch.Message())
		return ""
	}}
}

// settleOutcome records how an action ended: the stack's failure banner set
// or cleared, and its History entry.
func (s *server) settleOutcome(name, action string, note *histNote, failed bool, msg string) {
	if failed {
		msg = redactTextSecrets(history.FirstLine(msg), s.stackEnv(name))
		log.Printf("%s %s failed: %s", action, name, msg)
	}
	var failedUpdateState *stack.State
	err := s.manager.UpdateState(name, func(st *stack.State) *stack.State {
		if st == nil {
			return nil
		}
		changed := false
		if failed {
			st.LastFailure = &stack.Failure{Action: action, At: time.Now(), Message: msg}
			changed = true
			if action == "update" {
				cp := *st
				failedUpdateState = &cp
			}
		} else {
			if st.LastFailure != nil {
				st.LastFailure = nil
				changed = true
			}
			if action == "update" {
				if st.ClearFailureNotice(stack.NoticeAutoUpdate) != nil {
					changed = true
				}
				if st.ClearFailureNotice(stack.NoticeAutoUpdateNoSnapshot) != nil {
					changed = true
				}
				if (note == nil || note.action == history.Update) && len(st.AutoHold) > 0 {
					if note == nil || len(note.services) == 0 {
						st.AutoHold = nil
						changed = true
					} else {
						for _, svc := range note.services {
							if _, ok := st.AutoHold[svc]; ok {
								delete(st.AutoHold, svc)
								changed = true
							}
						}
					}
					if st.AutoRollback != nil && len(st.AutoHold) == 0 {
						st.AutoRollback = nil
						changed = true
					}
				}
			}
		}
		if !changed {
			return nil
		}
		return st
	})
	if err != nil {
		log.Printf("%s %s: record outcome: %v", action, name, err)
	}
	if failed && action == "update" {
		pinCtx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
		s.pinUpdateSnapshotOnFailure(pinCtx, name, failedUpdateState)
		cancel()
	}
	s.writeHistory(name, note, failed, msg)
}

// thenStream reads first to its end, then starts next and reads that: the two
// run one after the other, never together.
func thenStream(first io.ReadCloser, next func() (io.ReadCloser, error)) io.ReadCloser {
	return &seqReader{cur: first, next: next}
}

type seqReader struct {
	cur  io.ReadCloser
	next func() (io.ReadCloser, error)
}

func (q *seqReader) Read(p []byte) (int, error) {
	n, err := q.cur.Read(p)
	if err == io.EOF && q.next != nil {
		q.cur.Close()
		nxt, nerr := q.next()
		q.next = nil
		if nerr != nil {
			q.cur = io.NopCloser(strings.NewReader("\n[error] " + nerr.Error() + "\n"))
		} else {
			q.cur = nxt
		}
		if n > 0 {
			return n, nil
		}
		return q.Read(p)
	}
	return n, err
}

func (q *seqReader) Close() error { return q.cur.Close() }
