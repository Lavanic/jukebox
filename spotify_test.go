package main

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"
)

// fake stands in for both spotify hosts. tests poke its fields to script
// what the next calls see
type fake struct {
	*httptest.Server
	mu       sync.Mutex
	refreshs int
	calls    int
	// how many 429s actually went out
	limited int
	// access token the api accepts, bumped on every refresh
	valid string
	// handed back alongside the next access token when set
	rotate string
	// overrides for /me/player
	status int
	header http.Header
	body   string
	recent string
}

func newFake(t *testing.T) (*fake, *spotify) {
	t.Helper()
	f := &fake{status: http.StatusOK, body: playingBody}
	mux := http.NewServeMux()
	mux.HandleFunc("POST /api/token", func(w http.ResponseWriter, r *http.Request) {
		f.mu.Lock()
		defer f.mu.Unlock()
		id, secret, _ := r.BasicAuth()
		if id != "id" || secret != "secret" || r.FormValue("refresh_token") == "dead" {
			http.Error(w, `{"error":"invalid_grant"}`, http.StatusBadRequest)
			return
		}
		f.refreshs++
		f.valid = fmt.Sprintf("access-%d", f.refreshs)
		extra := ""
		if f.rotate != "" {
			extra = fmt.Sprintf(`,"refresh_token":%q`, f.rotate)
		}
		fmt.Fprintf(w, `{"access_token":%q,"expires_in":3600%s}`, f.valid, extra)
	})
	api := func(body func() string) http.HandlerFunc {
		return func(w http.ResponseWriter, r *http.Request) {
			f.mu.Lock()
			defer f.mu.Unlock()
			f.calls++
			if f.status == http.StatusTooManyRequests {
				f.limited++
			}
			if r.Header.Get("Authorization") != "Bearer "+f.valid {
				http.Error(w, `{"error":"expired"}`, http.StatusUnauthorized)
				return
			}
			for k, v := range f.header {
				w.Header()[k] = v
			}
			w.WriteHeader(f.status)
			if f.status != http.StatusNoContent {
				fmt.Fprint(w, body())
			}
		}
	}
	mux.HandleFunc("GET /v1/me/player", api(func() string { return f.body }))
	mux.HandleFunc("GET /v1/me/player/recently-played", api(func() string { return f.recent }))
	f.Server = httptest.NewServer(mux)
	t.Cleanup(f.Close)

	s := newSpotify("id", "secret", "refresh")
	s.accounts = f.URL
	s.api = f.URL + "/v1"
	return f, s
}

func (f *fake) count() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.calls
}

func (f *fake) set(fn func()) {
	f.mu.Lock()
	defer f.mu.Unlock()
	fn()
}

const playingBody = `{
	"device": {"is_private_session": false},
	"is_playing": true,
	"progress_ms": 61000,
	"currently_playing_type": "track",
	"item": {
		"id": "abc",
		"uri": "spotify:track:abc",
		"name": "Shoot to Thrill",
		"duration_ms": 318000,
		"artists": [{"name": "AC/DC"}, {"name": "Someone Else"}],
		"external_urls": {"spotify": "https://open.spotify.com/track/abc"}
	}
}`

func TestNowDecodesATrack(t *testing.T) {
	_, s := newFake(t)
	pb, err := s.now(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	want := playback{
		Playing: true, Kind: "track", ID: "abc", Title: "Shoot to Thrill", Artist: "AC/DC, Someone Else",
		URL: "https://open.spotify.com/track/abc", Progress: 61 * time.Second, Duration: 318 * time.Second,
	}
	if *pb != want {
		t.Fatalf("got %+v\nwant %+v", *pb, want)
	}
}

func TestNowWithNothingPlaying(t *testing.T) {
	f, s := newFake(t)
	f.set(func() { f.status = http.StatusNoContent })
	pb, err := s.now(context.Background())
	if pb != nil || err != nil {
		t.Fatalf("got %+v, %v", pb, err)
	}
}

func TestNowFlagsPrivateSessionsAndEpisodes(t *testing.T) {
	f, s := newFake(t)
	f.set(func() {
		f.body = `{"device":{"is_private_session":true},"is_playing":true,"currently_playing_type":"episode","item":null}`
	})
	pb, err := s.now(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if !pb.Private || pb.Kind != "episode" || pb.ID != "" {
		t.Fatalf("got %+v", *pb)
	}
}

func TestLocalFilesGetAnIDAndASearchLink(t *testing.T) {
	f, s := newFake(t)
	f.set(func() {
		f.body = `{"is_playing":true,"currently_playing_type":"track","item":{"id":null,"uri":"spotify:local:x","name":"Demo 3","artists":[{"name":"My Band"}],"external_urls":{}}}`
	})
	pb, err := s.now(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if pb.ID != "spotify:local:x" || pb.URL != "https://open.spotify.com/search/Demo%203%20My%20Band" {
		t.Fatalf("got id %q url %q", pb.ID, pb.URL)
	}
}

func TestOneTokenServesManyCalls(t *testing.T) {
	f, s := newFake(t)
	for range 5 {
		if _, err := s.now(context.Background()); err != nil {
			t.Fatal(err)
		}
	}
	if f.refreshs != 1 || f.calls != 5 {
		t.Fatalf("%d refreshes for %d calls", f.refreshs, f.calls)
	}
}

func TestExpiredTokenIsRefreshedEarly(t *testing.T) {
	f, s := newFake(t)
	if _, err := s.now(context.Background()); err != nil {
		t.Fatal(err)
	}
	s.expires = time.Now().Add(30 * time.Second)
	if _, err := s.now(context.Background()); err != nil {
		t.Fatal(err)
	}
	if f.refreshs != 2 {
		t.Fatalf("%d refreshes, want 2", f.refreshs)
	}
}

func TestRevokedAccessTokenGetsOneRetry(t *testing.T) {
	f, s := newFake(t)
	if _, err := s.now(context.Background()); err != nil {
		t.Fatal(err)
	}
	// spotify drops the token early, ours still looks fresh
	f.set(func() { f.valid = "something else" })
	pb, err := s.now(context.Background())
	if err != nil || pb == nil {
		t.Fatalf("got %+v, %v", pb, err)
	}
	if f.refreshs != 2 {
		t.Fatalf("%d refreshes, want 2", f.refreshs)
	}
}

func TestDeadRefreshTokenIsAnAPIError(t *testing.T) {
	_, s := newFake(t)
	s.refresh = "dead"
	_, err := s.now(context.Background())
	var ae apiError
	if !errors.As(err, &ae) || ae.status != http.StatusBadRequest {
		t.Fatalf("got %v", err)
	}
}

func TestRotatedRefreshTokenIsKeptAndReported(t *testing.T) {
	f, s := newFake(t)
	f.set(func() { f.rotate = "fresh" })
	var was, got string
	s.onRotate = func(old, fresh string) { was, got = old, fresh }
	if _, err := s.now(context.Background()); err != nil {
		t.Fatal(err)
	}
	if was != "refresh" || got != "fresh" || s.refresh != "fresh" {
		t.Fatalf("hook got %q then %q, client holds %q", was, got, s.refresh)
	}
}

func TestRateLimitCarriesTheWait(t *testing.T) {
	f, s := newFake(t)
	f.set(func() {
		f.status = http.StatusTooManyRequests
		f.header = http.Header{"Retry-After": {"17"}}
	})
	_, err := s.now(context.Background())
	var rl rateLimited
	if !errors.As(err, &rl) || rl.wait != 17*time.Second {
		t.Fatalf("got %v", err)
	}
	// anything that isn't a sane number of seconds still has to come
	// back as a real wait. zero or negative would turn the retry loop
	// into a hot one right when spotify wants us gone
	for header, want := range map[string]time.Duration{
		"":                     5 * time.Second,
		"0":                    5 * time.Second,
		"-3":                   5 * time.Second,
		"soon":                 5 * time.Second,
		"86400":                24 * time.Hour,
		"9223372037":           24 * time.Hour,
		"99999999999999999999": 5 * time.Second,
	} {
		f.set(func() { f.header = http.Header{"Retry-After": {header}} })
		_, err = s.now(context.Background())
		if !errors.As(err, &rl) || rl.wait != want {
			t.Fatalf("Retry-After %q: got %v, want a wait of %s", header, err, want)
		}
	}
}

func TestServerErrorsKeepTheirStatus(t *testing.T) {
	f, s := newFake(t)
	f.set(func() { f.status = http.StatusBadGateway; f.body = "upstream fell over" })
	_, err := s.now(context.Background())
	var ae apiError
	if !errors.As(err, &ae) || ae.status != http.StatusBadGateway || ae.body != "upstream fell over" {
		t.Fatalf("got %v", err)
	}
}

func TestRecentIsNewestFirst(t *testing.T) {
	f, s := newFake(t)
	f.set(func() {
		f.recent = `{"items":[
			{"played_at":"2026-12-14T08:03:02.933Z","track":{"id":"1","name":"April Fools","artists":[{"name":"Rufus Wainwright"}],"external_urls":{"spotify":"https://open.spotify.com/track/1"}}},
			{"played_at":"2026-12-14T08:00:28.363Z","track":{"id":"2","name":"Tom Sawyer","artists":[{"name":"Rush"}],"external_urls":{"spotify":"https://open.spotify.com/track/2"}}}
		]}`
	})
	plays, err := s.recent(context.Background(), 3)
	if err != nil {
		t.Fatal(err)
	}
	if len(plays) != 2 || plays[0].Title != "April Fools" || plays[1].Artist != "Rush" || !plays[0].At.After(plays[1].At) {
		t.Fatalf("got %+v", plays)
	}
}
