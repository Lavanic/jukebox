package main

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func showing(title string, playing bool) snapshot {
	t := track{Title: title, Artist: "band", URL: "https://open.spotify.com/track/" + title, Playing: playing}
	if !playing {
		ms := t0.UnixMilli()
		t.At = &ms
	}
	return snapshot{Playing: playing, Tracks: []track{t}, AsOf: t0.UnixMilli()}
}

func newServer(t *testing.T) (*server, *httptest.Server) {
	t.Helper()
	s := &server{hub: newHub(), origins: []string{"https://ohrt.dev"}, beat: time.Hour, life: time.Hour}
	ts := httptest.NewServer(s.handler())
	t.Cleanup(ts.Close)
	return s, ts
}

// listeners counts open streams, waiting a moment for want since
// handlers notice a hang up on their own time
func listeners(t *testing.T, h *hub, want int) {
	t.Helper()
	deadline := time.Now().Add(3 * time.Second)
	for {
		h.mu.Lock()
		n, addrs := len(h.subs), len(h.per)
		h.mu.Unlock()
		if n == want && (want > 0 || addrs == 0) {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("%d listeners from %d addresses, want %d", n, addrs, want)
		}
		time.Sleep(5 * time.Millisecond)
	}
}

// stream opens /events and returns a func that reads the next message
func stream(t *testing.T, url string) (next func() string, hangUp func()) {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	req, _ := http.NewRequestWithContext(ctx, http.MethodGet, url+"/events", nil)
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	if ct := res.Header.Get("Content-Type"); ct != "text/event-stream" {
		t.Fatalf("content type %q", ct)
	}
	t.Cleanup(func() { cancel(); res.Body.Close() })
	lines := make(chan string, 16)
	go func() {
		sc := bufio.NewScanner(res.Body)
		for sc.Scan() {
			lines <- sc.Text()
		}
		close(lines)
	}()
	return func() string {
		t.Helper()
		timeout := time.After(3 * time.Second)
		for {
			select {
			case l, ok := <-lines:
				if !ok {
					return "closed"
				}
				if data, found := strings.CutPrefix(l, "data: "); found {
					return data
				}
				if strings.HasPrefix(l, ":") {
					return "comment"
				}
			case <-timeout:
				t.Fatal("nothing arrived on the stream")
			}
		}
	}, cancel
}

func title(t *testing.T, raw string) string {
	t.Helper()
	var s snapshot
	if err := json.Unmarshal([]byte(raw), &s); err != nil {
		t.Fatalf("%q isn't a snapshot: %v", raw, err)
	}
	if len(s.Tracks) == 0 {
		return ""
	}
	return s.Tracks[0].Title
}

func TestNowJSONBeforeAndAfterTheFirstAnswer(t *testing.T) {
	s, ts := newServer(t)
	get := func() (string, http.Header) {
		res, err := http.Get(ts.URL + "/now.json")
		if err != nil {
			t.Fatal(err)
		}
		defer res.Body.Close()
		b, _ := io.ReadAll(res.Body)
		return string(b), res.Header
	}
	// an empty list, never null: the site maps over it without checking
	if body, _ := get(); body != `{"playing":false,"tracks":[],"progress_ms":0,"duration_ms":0,"as_of":0}` {
		t.Fatalf("before any answer: %s", body)
	}
	s.hub.publish(showing("a", true), true)
	body, h := get()
	if title(t, body) != "a" || h.Get("Content-Type") != "application/json" || h.Get("Cache-Control") != "no-store" {
		t.Fatalf("got %s with %v", body, h)
	}
	if !strings.Contains(body, `"at":null`) {
		t.Fatalf("a playing track should say at:null, got %s", body)
	}
}

func TestOnlyListedSitesGetCORS(t *testing.T) {
	_, ts := newServer(t)
	for origin, want := range map[string]string{
		"https://ohrt.dev":         "https://ohrt.dev",
		"https://evil.example":     "",
		"https://ohrt.dev.evil.io": "",
		"":                         "",
	} {
		for _, path := range []string{"/now.json", "/events"} {
			ctx, cancel := context.WithCancel(context.Background())
			req, _ := http.NewRequestWithContext(ctx, http.MethodGet, ts.URL+path, nil)
			if origin != "" {
				req.Header.Set("Origin", origin)
			}
			res, err := http.DefaultClient.Do(req)
			if err != nil {
				t.Fatal(err)
			}
			if got := res.Header.Get("Access-Control-Allow-Origin"); got != want {
				t.Errorf("%s from %q: allow-origin %q, want %q", path, origin, got, want)
			}
			if res.Header.Get("Vary") != "Origin" {
				t.Errorf("%s: a cache could hand one site's reply to another without Vary", path)
			}
			cancel()
			res.Body.Close()
		}
	}
}

func TestStreamSendsCurrentStateThenChanges(t *testing.T) {
	s, ts := newServer(t)
	s.hub.publish(showing("a", true), true)
	next, _ := stream(t, ts.URL)
	if got := title(t, next()); got != "a" {
		t.Fatalf("first message was %q, want what's playing right now", got)
	}
	// a moved position alone shouldn't wake anyone
	s.hub.publish(showing("a", true), false)
	s.hub.publish(showing("b", true), true)
	if got := title(t, next()); got != "b" {
		t.Fatalf("got %q, want b", got)
	}
}

func TestEveryListenerHearsAChange(t *testing.T) {
	s, ts := newServer(t)
	var nexts []func() string
	for range maxPerClient {
		next, _ := stream(t, ts.URL)
		next()
		nexts = append(nexts, next)
	}
	s.hub.publish(showing("b", true), true)
	for i, next := range nexts {
		if got := title(t, next()); got != "b" {
			t.Fatalf("listener %d got %q", i, got)
		}
	}
}

func TestSlowListenerGetsTheNewestNotABacklog(t *testing.T) {
	h := newHub()
	_, next, cancel, err := h.subscribe("1.2.3.4")
	if err != nil {
		t.Fatal(err)
	}
	defer cancel()
	// nobody is reading. none of these may block, and only the last matters
	for _, name := range []string{"a", "b", "c", "d"} {
		h.publish(showing(name, true), true)
	}
	if got := title(t, string(<-next)); got != "d" {
		t.Fatalf("got %q, want d", got)
	}
	select {
	case b := <-next:
		t.Fatalf("a backlog built up: %s", b)
	default:
	}
}

func TestGoneListenersAreForgotten(t *testing.T) {
	s, ts := newServer(t)
	next, hangUp := stream(t, ts.URL)
	next()
	listeners(t, s.hub, 1)
	hangUp()
	listeners(t, s.hub, 0)
}

func TestStreamsEndAfterTheirLifetime(t *testing.T) {
	s := &server{hub: newHub(), beat: time.Hour, life: 30 * time.Millisecond}
	ts := httptest.NewServer(s.handler())
	t.Cleanup(ts.Close)
	next, _ := stream(t, ts.URL)
	next()
	// the client never hangs up here, the server has to
	if got := next(); got != "closed" {
		t.Fatalf("got %q, want the stream ended from our side", got)
	}
	listeners(t, s.hub, 0)
}

func TestOneAddressCannotTakeEverySlot(t *testing.T) {
	_, ts := newServer(t)
	open := func(from string) int {
		ctx, cancel := context.WithCancel(context.Background())
		t.Cleanup(cancel)
		req, _ := http.NewRequestWithContext(ctx, http.MethodGet, ts.URL+"/events", nil)
		if from != "" {
			req.Header.Set("X-Forwarded-For", from)
		}
		res, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { res.Body.Close() })
		return res.StatusCode
	}
	for i := range maxPerClient {
		if got := open("9.9.9.9"); got != http.StatusOK {
			t.Fatalf("stream %d from one address: %d", i+1, got)
		}
	}
	if got := open("9.9.9.9"); got != http.StatusServiceUnavailable {
		t.Fatalf("one over the limit got %d", got)
	}
	// claiming to be someone else in front of what caddy appends is no
	// way around it, only the last entry counts
	if got := open("7.7.7.7, 9.9.9.9"); got != http.StatusServiceUnavailable {
		t.Fatalf("a forged first hop got %d", got)
	}
	if got := open("8.8.8.8"); got != http.StatusOK {
		t.Fatalf("a different address got %d, it shouldn't pay for the first one", got)
	}
}

func TestStreamRefusesPastTheCeiling(t *testing.T) {
	s, ts := newServer(t)
	for i := range maxListeners {
		if _, _, _, err := s.hub.subscribe(fmt.Sprint("10.0.", i/256, ".", i%256)); err != nil {
			t.Fatal(err)
		}
	}
	res, err := http.Get(ts.URL + "/events")
	if err != nil {
		t.Fatal(err)
	}
	res.Body.Close()
	if res.StatusCode != http.StatusServiceUnavailable {
		t.Fatalf("status %d", res.StatusCode)
	}
}

func TestQuietStreamStillSendsHeartbeats(t *testing.T) {
	s := &server{hub: newHub(), beat: 20 * time.Millisecond, life: time.Hour}
	ts := httptest.NewServer(s.handler())
	t.Cleanup(ts.Close)
	next, _ := stream(t, ts.URL)
	next()
	if got := next(); got != "comment" {
		t.Fatalf("got %q, want a heartbeat", got)
	}
}

func TestHealthFollowsSpotify(t *testing.T) {
	s, ts := newServer(t)
	status := func() int {
		res, err := http.Get(ts.URL + "/healthz")
		if err != nil {
			t.Fatal(err)
		}
		res.Body.Close()
		return res.StatusCode
	}
	if got := status(); got != http.StatusServiceUnavailable {
		t.Fatalf("before any answer: %d", got)
	}
	// a snapshot from before spotify ever answered (plays restored from
	// disk at startup) says nothing about spotify being reachable
	restored := showing("a", false)
	restored.AsOf = 0
	s.hub.publish(restored, true)
	if got := status(); got != http.StatusServiceUnavailable {
		t.Fatalf("after a publish with no answer behind it: %d", got)
	}
	answered := showing("a", true)
	answered.AsOf = time.Now().UnixMilli()
	s.hub.publish(answered, false)
	if got := status(); got != http.StatusOK {
		t.Fatalf("after an answer: %d", got)
	}
	// publishing again later with the same old answer (the song being
	// demoted mid outage) mustn't make it look fresh
	answered.AsOf = time.Now().Add(-staleAfter - time.Second).UnixMilli()
	s.hub.publish(answered, true)
	if got := status(); got != http.StatusServiceUnavailable {
		t.Fatalf("after going quiet: %d", got)
	}
}

func TestHEADOnTheStreamTakesNoSeat(t *testing.T) {
	s, ts := newServer(t)
	for range 3 {
		res, err := http.Head(ts.URL + "/events")
		if err != nil {
			t.Fatal(err)
		}
		res.Body.Close()
		if res.StatusCode != http.StatusMethodNotAllowed {
			t.Fatalf("HEAD /events: %d", res.StatusCode)
		}
	}
	listeners(t, s.hub, 0)
	// and the connection it came in on is still good for the next request
	client := &http.Client{Timeout: 2 * time.Second}
	res, err := client.Get(ts.URL + "/now.json")
	if err != nil {
		t.Fatalf("a request after the HEAD hung: %v", err)
	}
	res.Body.Close()
	// the plain routes still answer HEAD the normal way
	if res, err = http.Head(ts.URL + "/now.json"); err != nil || res.StatusCode != http.StatusOK {
		t.Fatalf("HEAD /now.json: %v %v", res, err)
	}
}

func TestOnlyGETIsServed(t *testing.T) {
	_, ts := newServer(t)
	for _, path := range []string{"/now.json", "/events", "/healthz"} {
		res, err := http.Post(ts.URL+path, "text/plain", nil)
		if err != nil {
			t.Fatal(err)
		}
		res.Body.Close()
		if res.StatusCode != http.StatusMethodNotAllowed {
			t.Errorf("POST %s: %d", path, res.StatusCode)
		}
	}
	res, err := http.Get(ts.URL + "/.env")
	if err != nil {
		t.Fatal(err)
	}
	res.Body.Close()
	if res.StatusCode != http.StatusNotFound {
		t.Errorf("GET /.env: %d", res.StatusCode)
	}
}

func TestServeHangsUpOpenStreamsOnShutdown(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	s := &server{hub: newHub(), beat: time.Hour, life: time.Hour}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- s.serve(ctx, ln) }()

	next, _ := stream(t, "http://"+ln.Addr().String())
	next()

	cancel()
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("serve returned %v", err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("an open stream kept the server from shutting down")
	}
	if got := next(); got != "closed" {
		t.Fatalf("stream got %q after shutdown, want it closed", got)
	}
}
