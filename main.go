// wai-usage: a wai extension (line-delimited JSON-RPC 2.0 on stdio) with one bottom-bar item that
// shows the active AI plan's usage windows (Claude Code or Gemini / Antigravity).
package main

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"os"
	"sync"
	"time"
)

// maxNap: the scheduler looks at the wall clock at least this often. Go's monotonic clock stops
// while the Mac sleeps, so a fetch due meanwhile happens at most a minute after it wakes.
const maxNap = time.Minute

type message struct {
	ID     json.RawMessage `json:"id,omitempty"`
	Method string          `json:"method,omitempty"`
	Params json.RawMessage `json:"params,omitempty"`
}

type server struct {
	wmu sync.Mutex // serialises writes
	out io.Writer

	url    string
	client *http.Client
	token  tokenSource
	agy    agyRunner
	loc    *time.Location
	zone   string

	ctx       context.Context
	stop      context.CancelFunc
	wake      chan struct{} // wakes scheduler on click or active-provider change
	scheduler sync.WaitGroup

	mu      sync.Mutex // guards the rest
	active  provider
	views   map[provider]view
	retries map[provider]time.Duration
	busy    bool // a fetch is running or about to
}

func newServer(out io.Writer, url string, c *http.Client, tok tokenSource) *server {
	ctx, stop := context.WithCancel(context.Background())
	return &server{
		out: out, url: url, client: c, token: tok, loc: time.Local, zone: zoneName(),
		ctx: ctx, stop: stop, wake: make(chan struct{}, 1),
		views:   make(map[provider]view),
		retries: make(map[provider]time.Duration),
	}
}

func (s *server) write(v any) {
	s.wmu.Lock()
	defer s.wmu.Unlock()
	b, _ := json.Marshal(v)
	fmt.Fprintf(s.out, "%s\n", b)
}

func (s *server) signal() {
	select {
	case s.wake <- struct{}{}:
	default:
	}
}

func (s *server) activeViewLocked() view {
	p := s.active
	if p == "" {
		return view{}
	}
	v := s.views[p]
	v.provider = p
	return v
}

func (s *server) publish() {
	s.wmu.Lock()
	defer s.wmu.Unlock()
	s.mu.Lock()
	params := s.activeViewLocked().update(time.Now().Round(0), s.loc, s.zone)
	s.mu.Unlock()
	b, _ := json.Marshal(node{"jsonrpc": "2.0", "method": "item/update", "params": params})
	fmt.Fprintf(s.out, "%s\n", b)
}

func (s *server) fetchProvider(p provider) ([]window, error) {
	switch p {
	case providerGemini:
		return fetchGemini(s.ctx, s.agy)
	default:
		tok, err := s.token(s.ctx)
		if err != nil {
			return nil, err
		}
		return fetch(s.ctx, s.client, s.url, tok)
	}
}

func (s *server) recordLocked(p provider, ws []window, err error, now time.Time) {
	s.retries[p] = 0
	if err == nil {
		s.views[p] = view{provider: p, windows: ws, updated: now}
		return
	}
	v := s.views[p]
	v.provider = p
	v.failed, v.err = now, err
	s.views[p] = v
	var rl rateLimited
	if errors.As(err, &rl) {
		s.retries[p] = rl.retry
	}
}

// fetch runs one round, with the busy slot already taken.
func (s *server) fetch() {
	s.mu.Lock()
	target := s.active
	s.mu.Unlock()

	if target == "" {
		// Startup before any event/session_focused: probe Claude first, then fall back to Gemini
		// if Claude has no login or failed while Gemini is available.
		cws, cerr := s.fetchProvider(providerClaude)
		if s.ctx.Err() != nil {
			return
		}
		now := time.Now().Round(0)
		if cerr == nil {
			s.mu.Lock()
			s.recordLocked(providerClaude, cws, nil, now)
			if s.active == "" {
				s.active = providerClaude
			}
			s.busy = false
			s.mu.Unlock()
			s.publish()
			return
		}
		s.mu.Lock()
		focusedClaude := s.active == providerClaude
		if focusedClaude {
			s.recordLocked(providerClaude, nil, cerr, now)
			s.busy = false
		}
		s.mu.Unlock()
		if focusedClaude {
			log.Printf("wai-usage: claude fetch failed: %v", cerr)
			s.publish()
			return
		}
		gws, gerr := s.fetchProvider(providerGemini)
		if s.ctx.Err() != nil {
			return
		}
		now = time.Now().Round(0)
		s.mu.Lock()
		if gerr == nil {
			s.recordLocked(providerGemini, gws, nil, now)
			if s.active == "" {
				s.active = providerGemini
			}
		} else {
			// Neither worked: keep Claude's error unless Claude had no login and Gemini had a concrete error.
			if errors.Is(cerr, errNoLogin) && !errors.Is(gerr, errNoAgy) {
				s.recordLocked(providerGemini, nil, gerr, now)
				if s.active == "" {
					s.active = providerGemini
				}
			} else {
				s.recordLocked(providerClaude, nil, cerr, now)
				if s.active == "" {
					s.active = providerClaude
				}
			}
		}
		s.busy = false
		s.mu.Unlock()
		if gerr != nil {
			log.Printf("wai-usage: fetch failed: claude: %v; gemini: %v", cerr, gerr)
		}
		s.publish()
		return
	}

	ws, err := s.fetchProvider(target)
	if s.ctx.Err() != nil {
		return
	}
	now := time.Now().Round(0)
	s.mu.Lock()
	s.recordLocked(target, ws, err, now)
	s.busy = false
	s.mu.Unlock()
	if err != nil {
		log.Printf("wai-usage: %s fetch failed: %v", target, err) // built by fetch/token/gemini: no token, no body
	}
	s.publish()
}

// schedule fetches when next says, sleeping at most maxNap between looks at the wall clock.
// ponytail: one wakeup a minute; a host "system woke" event would avoid it.
func (s *server) schedule() {
	for s.ctx.Err() == nil {
		s.mu.Lock()
		wait := time.Duration(0)
		if !s.busy {
			p := s.active
			var v view
			var retry time.Duration
			if p != "" {
				v, retry = s.views[p], s.retries[p]
			}
			due := next(v, retry, time.Now())
			if wait = due.Sub(time.Now().Round(0)); wait <= 0 {
				s.busy = true
			}
		}
		fetchNow := s.busy
		s.mu.Unlock()
		if fetchNow {
			select { // a wakeup that took the slot before this round is served by it
			case <-s.wake:
			default:
			}
			s.fetch()
			continue
		}
		timer := time.NewTimer(min(wait, maxNap))
		select {
		case <-s.wake:
			timer.Stop()
		case <-timer.C:
		case <-s.ctx.Done():
			timer.Stop()
		}
	}
}

func providerForAgent(agent string) provider {
	switch agent {
	case "claude":
		return providerClaude
	case "antigravity":
		return providerGemini
	default:
		return ""
	}
}

func (s *server) handle(m message) {
	switch m.Method {
	case "initialize":
		s.write(node{"jsonrpc": "2.0", "id": m.ID, "result": node{}})
		s.publish() // loading, before the first fetch
		s.scheduler.Add(1)
		go func() {
			defer s.scheduler.Done()
			s.schedule()
		}()
	case "item/action":
		s.write(node{"jsonrpc": "2.0", "id": m.ID, "result": nil})
		s.mu.Lock()
		if !s.busy {
			s.busy = true
			s.signal()
		}
		s.mu.Unlock()
	case "event/session_focused":
		var p struct {
			Agent *string `json:"agent"`
		}
		if json.Unmarshal(m.Params, &p) != nil || p.Agent == nil {
			return
		}
		nextProv := providerForAgent(*p.Agent)
		if nextProv == "" {
			return
		}
		s.mu.Lock()
		changed := s.active != nextProv
		if changed {
			s.active = nextProv
			s.signal()
		}
		s.mu.Unlock()
		if changed {
			s.publish()
		}
	default:
		if m.ID != nil {
			s.write(node{"jsonrpc": "2.0", "id": m.ID, "error": node{"code": -32601, "message": "Method not found"}})
		}
	}
}

// serve reads until EOF, then cancels a running fetch and waits for it.
func serve(s *server, in io.Reader) {
	defer s.scheduler.Wait()
	defer s.stop()
	r := bufio.NewReaderSize(in, 1<<20)
	for {
		line, err := r.ReadBytes('\n')
		var m message
		if len(line) > 0 && json.Unmarshal(line, &m) == nil && m.Method != "" {
			s.handle(m)
		}
		if err != nil {
			return
		}
	}
}

func main() {
	log.SetFlags(0)
	c := &http.Client{Timeout: 15 * time.Second}
	s := newServer(os.Stdout, "https://api.anthropic.com"+usagePath, c, claudeToken)
	s.agy = runAgyUsage
	serve(s, os.Stdin)
}
