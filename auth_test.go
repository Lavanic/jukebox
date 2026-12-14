package main

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
)

// accounts fakes the code-for-token half of the accounts service
func accounts(t *testing.T) *spotify {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.FormValue("grant_type") != "authorization_code" || r.FormValue("redirect_uri") != callbackURL {
			http.Error(w, `{"error":"invalid_request"}`, http.StatusBadRequest)
			return
		}
		switch r.FormValue("code") {
		case "good":
			fmt.Fprint(w, `{"access_token":"a","refresh_token":"minted","expires_in":3600}`)
		case "stingy":
			fmt.Fprint(w, `{"access_token":"a","expires_in":3600}`)
		default:
			http.Error(w, `{"error":"invalid_grant"}`, http.StatusBadRequest)
		}
	}))
	t.Cleanup(srv.Close)
	s := newSpotify("id", "secret", "")
	s.accounts = srv.URL
	return s
}

func hit(s *spotify, query string) (*httptest.ResponseRecorder, chan login) {
	done := make(chan login, 1)
	rec := httptest.NewRecorder()
	s.callback("expected", done)(rec, httptest.NewRequest(http.MethodGet, "/callback?"+query, nil))
	return rec, done
}

func TestAuthorizeURLAsksForWhatTheServerUses(t *testing.T) {
	s := newSpotify("id", "secret", "")
	u, err := url.Parse(s.authorizeURL("xyz"))
	if err != nil {
		t.Fatal(err)
	}
	q := u.Query()
	if u.Host != "accounts.spotify.com" || q.Get("client_id") != "id" || q.Get("state") != "xyz" ||
		q.Get("redirect_uri") != "http://127.0.0.1:8888/callback" || !strings.Contains(q.Get("scope"), "user-read-playback-state") {
		t.Fatalf("got %s", u)
	}
}

func TestCallbackTradesTheCode(t *testing.T) {
	rec, done := hit(accounts(t), "state=expected&code=good")
	l := <-done
	if l.err != nil || l.token != "minted" || rec.Code != http.StatusOK {
		t.Fatalf("got %+v, status %d", l, rec.Code)
	}
}

func TestCallbackIgnoresAStrangersState(t *testing.T) {
	rec, done := hit(accounts(t), "state=forged&code=good")
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("status %d", rec.Code)
	}
	select {
	case l := <-done:
		t.Fatalf("a forged callback ended the login: %+v", l)
	default:
	}
}

func TestCallbackReportsFailures(t *testing.T) {
	for name, query := range map[string]string{
		"denied on the consent screen": "state=expected&error=access_denied",
		"code spotify won't take":      "state=expected&code=stale",
		"reply with no refresh token":  "state=expected&code=stingy",
	} {
		t.Run(name, func(t *testing.T) {
			rec, done := hit(accounts(t), query)
			if l := <-done; l.err == nil || rec.Code != http.StatusBadGateway {
				t.Fatalf("got %+v, status %d", l, rec.Code)
			}
		})
	}
}
