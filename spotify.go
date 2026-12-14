package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"
)

// the slice of the spotify web api jukebox needs: trade the long lived
// refresh token for an access token, then ask what's playing

const (
	accountsURL = "https://accounts.spotify.com"
	apiURL      = "https://api.spotify.com/v1"
)

// playback is one answer from /me/player, boiled down
type playback struct {
	Playing bool
	// private session, spotify still reports these so hiding them is on us
	Private bool
	// "track", "episode" or "ad"
	Kind     string
	ID       string
	Title    string
	Artist   string
	URL      string
	Progress time.Duration
	Duration time.Duration
}

// play is a finished listen from /me/player/recently-played
type play struct {
	Title  string
	Artist string
	URL    string
	At     time.Time
}

// rateLimited carries how long spotify told us to stay away
type rateLimited struct{ wait time.Duration }

func (e rateLimited) Error() string { return "rate limited for " + e.wait.String() }

// apiError keeps the status so callers can tell a dead token from a blip
// without string matching
type apiError struct {
	status int
	body   string
}

func (e apiError) Error() string { return fmt.Sprintf("spotify said %d: %s", e.status, e.body) }

type spotify struct {
	http     *http.Client
	id       string
	secret   string
	accounts string
	api      string
	// called when spotify hands back a new refresh token. it rarely
	// does, but when it does the old one stops working
	onRotate func(old, fresh string)

	mu      sync.Mutex
	refresh string
	access  string
	expires time.Time
}

func newSpotify(id, secret, refresh string) *spotify {
	return &spotify{
		// one hung request shouldn't stall the loop for long, a song
		// could change twice in the time a default client waits
		http:     &http.Client{Timeout: 8 * time.Second},
		id:       id,
		secret:   secret,
		accounts: accountsURL,
		api:      apiURL,
		refresh:  refresh,
	}
}

type tokenReply struct {
	Access  string `json:"access_token"`
	Refresh string `json:"refresh_token"`
	Expires int    `json:"expires_in"`
}

// token posts one grant to the accounts service. auth and the hourly
// refresh both go through here
func (s *spotify) token(ctx context.Context, form url.Values) (tokenReply, error) {
	var t tokenReply
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, s.accounts+"/api/token", strings.NewReader(form.Encode()))
	if err != nil {
		return t, err
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.SetBasicAuth(s.id, s.secret)
	res, err := s.http.Do(req)
	if err != nil {
		return t, err
	}
	defer res.Body.Close()
	if res.StatusCode != http.StatusOK {
		return t, failure(res)
	}
	if err := json.NewDecoder(res.Body).Decode(&t); err != nil {
		return t, fmt.Errorf("token reply: %w", err)
	}
	if t.Access == "" {
		return t, errors.New("token reply had no access token")
	}
	return t, nil
}

// bearer returns a live access token, refreshing a minute early so a
// request never leaves with one that expires mid flight
func (s *spotify) bearer(ctx context.Context, force bool) (string, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if !force && s.access != "" && time.Until(s.expires) > time.Minute {
		return s.access, nil
	}
	t, err := s.token(ctx, url.Values{"grant_type": {"refresh_token"}, "refresh_token": {s.refresh}})
	if err != nil {
		return "", fmt.Errorf("refresh: %w", err)
	}
	s.access = t.Access
	s.expires = time.Now().Add(time.Duration(t.Expires) * time.Second)
	if t.Refresh != "" && t.Refresh != s.refresh {
		old := s.refresh
		s.refresh = t.Refresh
		if s.onRotate != nil {
			s.onRotate(old, t.Refresh)
		}
	}
	return s.access, nil
}

// get does one api call and decodes the body into v. a 204 leaves v
// alone and reports false
func (s *spotify) get(ctx context.Context, path string, v any) (bool, error) {
	for attempt := 0; ; attempt++ {
		tok, err := s.bearer(ctx, attempt > 0)
		if err != nil {
			return false, err
		}
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, s.api+path, nil)
		if err != nil {
			return false, err
		}
		req.Header.Set("Authorization", "Bearer "+tok)
		res, err := s.http.Do(req)
		if err != nil {
			return false, err
		}
		// tokens can die before their hour is up (password change,
		// access revoked and granted again), so one fresh token and one
		// more try before calling it an error
		if res.StatusCode == http.StatusUnauthorized && attempt == 0 {
			res.Body.Close()
			continue
		}
		defer res.Body.Close()
		switch res.StatusCode {
		case http.StatusOK:
			return true, json.NewDecoder(res.Body).Decode(v)
		case http.StatusNoContent:
			return false, nil
		default:
			return false, failure(res)
		}
	}
}

func failure(res *http.Response) error {
	if res.StatusCode == http.StatusTooManyRequests {
		// spotify sends whole seconds. no header means it didn't say,
		// so guess low and let the loop's own slowdown do the rest.
		// capped at a day: it does hand out hours, but a number big
		// enough to overflow a duration would come out as no wait at all
		secs, err := strconv.Atoi(res.Header.Get("Retry-After"))
		if err != nil || secs < 1 {
			secs = 5
		}
		return rateLimited{time.Duration(min(secs, 86400)) * time.Second}
	}
	body, _ := io.ReadAll(io.LimitReader(res.Body, 512))
	return apiError{res.StatusCode, strings.TrimSpace(string(body))}
}

type item struct {
	ID       string `json:"id"`
	URI      string `json:"uri"`
	Name     string `json:"name"`
	Duration int64  `json:"duration_ms"`
	Artists  []struct {
		Name string `json:"name"`
	} `json:"artists"`
	Links struct {
		Spotify string `json:"spotify"`
	} `json:"external_urls"`
}

func (i item) artist() string {
	names := make([]string, len(i.Artists))
	for n, a := range i.Artists {
		names[n] = a.Name
	}
	return strings.Join(names, ", ")
}

// link is where clicking the song goes. local files have no page on
// spotify, a search for them is the closest thing
func (i item) link() string {
	if i.Links.Spotify != "" {
		return i.Links.Spotify
	}
	return "https://open.spotify.com/search/" + url.PathEscape(strings.TrimSpace(i.Name+" "+i.artist()))
}

// now asks what the account is playing. nil means nothing: no device
// is active, or spotify has nothing queued
func (s *spotify) now(ctx context.Context) (*playback, error) {
	var r struct {
		Device struct {
			Private bool `json:"is_private_session"`
		} `json:"device"`
		Playing  bool   `json:"is_playing"`
		Progress int64  `json:"progress_ms"`
		Kind     string `json:"currently_playing_type"`
		Item     *item  `json:"item"`
	}
	// /me/player over /me/player/currently-playing because only this
	// one says whether the session is private
	ok, err := s.get(ctx, "/me/player", &r)
	if err != nil || !ok {
		return nil, err
	}
	pb := &playback{Playing: r.Playing, Private: r.Device.Private, Kind: r.Kind, Progress: ms(r.Progress)}
	if r.Item != nil {
		pb.ID = r.Item.ID
		// local files come back with a null id but always have a uri
		if pb.ID == "" {
			pb.ID = r.Item.URI
		}
		pb.Title = r.Item.Name
		pb.Artist = r.Item.artist()
		pb.URL = r.Item.link()
		pb.Duration = ms(r.Item.Duration)
	}
	return pb, nil
}

// recent returns the last n finished plays, newest first
func (s *spotify) recent(ctx context.Context, n int) ([]play, error) {
	var r struct {
		Items []struct {
			Track item      `json:"track"`
			At    time.Time `json:"played_at"`
		} `json:"items"`
	}
	if _, err := s.get(ctx, "/me/player/recently-played?limit="+strconv.Itoa(n), &r); err != nil {
		return nil, err
	}
	plays := make([]play, 0, len(r.Items))
	for _, it := range r.Items {
		plays = append(plays, play{it.Track.Name, it.Track.artist(), it.Track.link(), it.At})
	}
	return plays, nil
}

func ms(n int64) time.Duration { return time.Duration(n) * time.Millisecond }
