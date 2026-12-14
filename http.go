package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math/rand/v2"
	"net"
	"net/http"
	"slices"
	"strings"
	"sync"
	"time"
)

// the side browsers talk to. /now.json for anything that just wants
// the answer, /events for pages that stay open: one connection held
// open and every change written down it the moment it's seen

const (
	// something has to cross the wire now and then or proxies decide
	// the connection is dead and hang up
	heartbeat = 25 * time.Second
	// a stuck client gets this long to take a write before it's dropped
	writeWait = 10 * time.Second
	// far more than a personal site sees, but a ceiling means a flood
	// of connections can't eat the box
	maxListeners = 512
	// and no single address gets to be the flood. a few tabs each for
	// a household behind one ip fits comfortably
	maxPerClient = 8
	// streams get hung up on after this long and the browser dials
	// straight back in. a write deadline can't catch a client that
	// stopped reading (small writes just sit in the kernel's buffer),
	// so this is what eventually frees the slot of one that went away
	// without saying so
	maxStream = 10 * time.Minute
	// no answer from spotify for this long and /healthz goes red
	staleAfter = 2 * time.Minute
)

var (
	errFull = errors.New("too many listeners")
	errHog  = errors.New("too many streams from one address")
)

// hub holds the latest snapshot and everyone waiting on the next one
type hub struct {
	mu   sync.Mutex
	last []byte
	// when spotify last answered, for /healthz
	fresh time.Time
	// each listener's channel and the address it came from
	subs map[chan []byte]string
	per  map[string]int
}

func newHub() *hub {
	h := &hub{subs: make(map[chan []byte]string), per: make(map[string]int)}
	h.last, _ = json.Marshal(snapshot{Tracks: []track{}})
	return h
}

// publish stores the snapshot and, if what's showing changed, wakes
// every listener. a moved progress position alone isn't worth a push,
// the pages can count seconds on their own
func (h *hub) publish(s snapshot, changed bool) {
	b, err := json.Marshal(s)
	if err != nil {
		return
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	h.last = b
	if s.AsOf > 0 {
		h.fresh = time.UnixMilli(s.AsOf)
	}
	if !changed {
		return
	}
	for ch := range h.subs {
		// each listener has room for exactly one pending message. if a
		// slow one hasn't picked up the last, replace it: only the
		// newest state matters, nobody needs the song they missed
		select {
		case <-ch:
		default:
		}
		ch <- b
	}
}

// subscribe hands back the current snapshot and a channel of the ones
// that follow. cancel must be called when the listener goes away
func (h *hub) subscribe(who string) (now []byte, next <-chan []byte, cancel func(), err error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if len(h.subs) >= maxListeners {
		return nil, nil, nil, errFull
	}
	if h.per[who] >= maxPerClient {
		return nil, nil, nil, errHog
	}
	ch := make(chan []byte, 1)
	h.subs[ch] = who
	h.per[who]++
	return h.last, ch, func() {
		h.mu.Lock()
		defer h.mu.Unlock()
		delete(h.subs, ch)
		if h.per[who]--; h.per[who] <= 0 {
			delete(h.per, who)
		}
	}, nil
}

func (h *hub) current() ([]byte, time.Time) {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.last, h.fresh
}

type server struct {
	hub *hub
	// sites allowed to read this from a browser, e.g. https://ohrt.dev
	origins []string
	beat    time.Duration
	life    time.Duration
}

func (s *server) handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /now.json", s.now)
	mux.HandleFunc("GET /events", s.events)
	mux.HandleFunc("GET /healthz", s.health)
	return mux
}

// cors lets the listed sites read the reply. curl and anything else
// that isn't a browser never cared about this header in the first
// place, it only decides which pages get to embed the box
func (s *server) cors(w http.ResponseWriter, r *http.Request) {
	w.Header().Add("Vary", "Origin")
	if o := r.Header.Get("Origin"); slices.Contains(s.origins, o) {
		w.Header().Set("Access-Control-Allow-Origin", o)
	}
}

// client is the address a request really came from. caddy sits in
// front and appends the address it saw to X-Forwarded-For, so the last
// entry is the only one the sender couldn't have made up
func client(r *http.Request) string {
	if fwd := r.Header.Get("X-Forwarded-For"); fwd != "" {
		return strings.TrimSpace(fwd[strings.LastIndexByte(fwd, ',')+1:])
	}
	host, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		return r.RemoteAddr
	}
	return host
}

func (s *server) now(w http.ResponseWriter, r *http.Request) {
	s.cors(w, r)
	b, _ := s.hub.current()
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	w.Write(b)
}

func (s *server) events(w http.ResponseWriter, r *http.Request) {
	// the mux lets HEAD through on a GET route. writes to a HEAD reply
	// vanish without an error, so the loop below would never find out
	// nobody is there and the seat would stay taken
	if r.Method != http.MethodGet {
		w.Header().Set("Allow", http.MethodGet)
		http.Error(w, "GET only", http.StatusMethodNotAllowed)
		return
	}
	s.cors(w, r)
	now, next, cancel, err := s.hub.subscribe(client(r))
	if err != nil {
		// a browser gives up on a stream that's refused outright, so
		// this doesn't invite a stampede of retries. the page falls
		// back to asking /now.json now and then
		http.Error(w, err.Error()+", try /now.json", http.StatusServiceUnavailable)
		return
	}
	defer cancel()

	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-store")
	rc := http.NewResponseController(w)
	send := func(format string, args ...any) error {
		rc.SetWriteDeadline(time.Now().Add(writeWait))
		if _, err := fmt.Fprintf(w, format, args...); err != nil {
			return err
		}
		return rc.Flush()
	}

	// retry tells the browser how soon to reconnect if this drops. the
	// current state goes out right away so a fresh page never sits
	// empty waiting for the next song
	if send("retry: 3000\ndata: %s\n\n", now) != nil {
		return
	}
	beat := time.NewTicker(s.beat)
	defer beat.Stop()
	// not everyone at the same instant, or a restart would have every
	// open page reconnecting in the same second ten minutes later
	end := time.NewTimer(s.life + rand.N(s.life/10+1))
	defer end.Stop()
	for {
		select {
		case <-r.Context().Done():
			return
		case <-end.C:
			return
		case b := <-next:
			if send("data: %s\n\n", b) != nil {
				return
			}
		case <-beat.C:
			// a comment line, clients ignore it
			if send(": still here\n\n") != nil {
				return
			}
		}
	}
}

// health is for an uptime monitor. being up isn't the same as being
// right, so it also fails when spotify hasn't answered in a while
func (s *server) health(w http.ResponseWriter, r *http.Request) {
	_, fresh := s.hub.current()
	age := time.Since(fresh)
	if fresh.IsZero() || age > staleAfter {
		http.Error(w, "no answer from spotify lately", http.StatusServiceUnavailable)
		return
	}
	fmt.Fprintf(w, "ok, spotify answered %s ago\n", age.Round(time.Millisecond))
}

// serve runs until ctx ends, then closes every open stream and returns
func (s *server) serve(ctx context.Context, ln net.Listener) error {
	// streams hang off this context so shutdown can end them. plain
	// Shutdown would wait on them forever, they never finish on their own
	streams, hangUp := context.WithCancel(context.Background())
	defer hangUp()
	srv := &http.Server{
		Handler:           s.handler(),
		ReadHeaderTimeout: 5 * time.Second,
		// the three routes take no body and no big headers, so there's
		// no reason to hold much of either for anyone
		MaxHeaderBytes: 16 << 10,
		// caddy keeps a few connections open to reuse, this is for
		// the ones it forgot about
		IdleTimeout: 2 * time.Minute,
		BaseContext: func(net.Listener) context.Context { return streams },
	}
	failed := make(chan error, 1)
	go func() { failed <- srv.Serve(ln) }()
	select {
	case err := <-failed:
		return err
	case <-ctx.Done():
	}
	hangUp()
	grace, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if srv.Shutdown(grace) != nil {
		// somebody is stuck mid write and won't let go. that's their
		// problem, not a reason to report a failed shutdown
		srv.Close()
	}
	return nil
}
