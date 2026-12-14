package main

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"time"
)

// the one-off login. spotify sends the browser back to a loopback
// address with a code, we trade the code for a refresh token and print
// it. after that the server never needs a browser again

const (
	callbackAddr = "127.0.0.1:8888"
	// has to match the redirect uri on the app's dashboard to the letter
	callbackURL = "http://" + callbackAddr + "/callback"
	// playback state is what /me/player wants, the other is for the
	// handful of recent plays fetched at startup
	scopes = "user-read-playback-state user-read-recently-played"
)

func (s *spotify) authorizeURL(state string) string {
	return s.accounts + "/authorize?" + url.Values{
		"client_id":     {s.id},
		"response_type": {"code"},
		"redirect_uri":  {callbackURL},
		"scope":         {scopes},
		"state":         {state},
	}.Encode()
}

// exchange trades the code from the callback for a refresh token
func (s *spotify) exchange(ctx context.Context, code string) (string, error) {
	t, err := s.token(ctx, url.Values{
		"grant_type":   {"authorization_code"},
		"code":         {code},
		"redirect_uri": {callbackURL},
	})
	if err != nil {
		return "", err
	}
	if t.Refresh == "" {
		return "", errors.New("spotify sent no refresh token")
	}
	return t.Refresh, nil
}

type login struct {
	token string
	err   error
}

// callback handles spotify's redirect. the state check is what stops
// some other page from feeding us a code for somebody else's account
func (s *spotify) callback(state string, done chan<- login) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		q := r.URL.Query()
		var l login
		switch {
		case q.Get("state") != state:
			http.Error(w, "that isn't the login this terminal started", http.StatusBadRequest)
			return
		case q.Get("error") != "":
			l.err = fmt.Errorf("spotify: %s", q.Get("error"))
		default:
			l.token, l.err = s.exchange(r.Context(), q.Get("code"))
		}
		if l.err != nil {
			http.Error(w, l.err.Error(), http.StatusBadGateway)
		} else {
			fmt.Fprintln(w, "jukebox is signed in, back to the terminal")
		}
		select {
		case done <- l:
		default:
			// a reloaded tab, the first answer already went through
		}
	}
}

func auth(ctx context.Context, s *spotify, out io.Writer) error {
	buf := make([]byte, 16)
	if _, err := rand.Read(buf); err != nil {
		return err
	}
	state := hex.EncodeToString(buf)

	// listen before printing the link so a taken port fails here and
	// not after the browser has already been sent off
	ln, err := net.Listen("tcp", callbackAddr)
	if err != nil {
		return err
	}
	done := make(chan login, 1)
	mux := http.NewServeMux()
	mux.Handle("GET /callback", s.callback(state, done))
	srv := &http.Server{Handler: mux, ReadHeaderTimeout: 5 * time.Second}
	go srv.Serve(ln)
	defer srv.Close()

	fmt.Fprintf(out, "open this in a browser signed in to spotify:\n\n  %s\n\nwaiting for the redirect...\n", s.authorizeURL(state))
	select {
	case l := <-done:
		if l.err != nil {
			return l.err
		}
		fmt.Fprintf(out, "\nput this in .env:\n\nSPOTIFY_REFRESH_TOKEN=%s\n", l.token)
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}
