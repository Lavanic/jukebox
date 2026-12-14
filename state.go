package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"slices"
	"sync"
	"time"
)

// what survives a restart: the song that was on, the recent list, and
// the refresh token if spotify ever swapped it for a new one

type saved struct {
	Cur    *playback     `json:"cur,omitempty"`
	Heard  time.Duration `json:"heard"`
	Last   time.Time     `json:"last"`
	Recent []track       `json:"recent"`
	// a refresh token spotify issued after the one in .env, and the
	// .env one it replaced. if .env has changed since, somebody ran
	// auth again and theirs is the one to trust
	Refresh  string `json:"refresh,omitempty"`
	Replaced string `json:"replaced,omitempty"`
}

type store struct {
	path string
	mu   sync.Mutex
	last saved
}

// open reads the file if there is one. a missing or mangled file is a
// fresh start, not a reason to refuse to boot
func open(path string) (*store, error) {
	st := &store{path: path}
	info, err := os.Stat(path)
	if errors.Is(err, fs.ErrNotExist) {
		return st, nil
	}
	if err != nil {
		return st, err
	}
	// three songs and a token come to under a kilobyte. anything huge
	// isn't ours and isn't worth reading into memory to find that out
	if info.Size() > 1<<20 {
		return st, fmt.Errorf("%d bytes is far too big to be a state file", info.Size())
	}
	b, err := os.ReadFile(path)
	if err != nil {
		return st, err
	}
	if err := json.Unmarshal(b, &st.last); err != nil {
		st.last = saved{}
		return st, err
	}
	return st, nil
}

// token picks which refresh token to start with
func (st *store) token(env string) string {
	if st.last.Refresh != "" && st.last.Replaced == env {
		return st.last.Refresh
	}
	return env
}

// rotated remembers a refresh token spotify just handed out. the old
// one is dead from here on, so this goes to disk before anything else
func (st *store) rotated(old, fresh string) error {
	st.mu.Lock()
	defer st.mu.Unlock()
	// several rotations in a row still trace back to the one in .env
	if st.last.Refresh != old || st.last.Replaced == "" {
		st.last.Replaced = old
	}
	st.last.Refresh = fresh
	return st.write()
}

func (st *store) save(p *player) error {
	st.mu.Lock()
	defer st.mu.Unlock()
	// copies, the player keeps changing its own after this returns
	st.last.Cur = nil
	if p.cur != nil {
		c := *p.cur
		st.last.Cur = &c
	}
	st.last.Heard, st.last.Last, st.last.Recent = p.heard, p.last, slices.Clone(p.recent)
	return st.write()
}

// write swaps the file in whole. writing in place would leave half a
// file behind if the box lost power mid write
func (st *store) write() error {
	b, err := json.Marshal(st.last)
	if err != nil {
		return err
	}
	tmp := st.path + ".tmp"
	// 0600, there can be a refresh token in here
	f, err := os.OpenFile(tmp, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, 0o600)
	if err != nil {
		return err
	}
	if _, err = f.Write(b); err == nil {
		err = f.Sync()
	}
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	if err == nil {
		err = os.Rename(tmp, st.path)
	}
	if err != nil {
		os.Remove(tmp)
	}
	return err
}

// restore puts a player back where the last run left off
func (st *store) restore(p *player) {
	p.heard, p.last = st.last.Heard, st.last.Last
	if st.last.Cur != nil {
		c := *st.last.Cur
		// it was playing when we went down, but nobody was watching
		// since. the first look at spotify will say if it still is
		c.Playing = false
		p.cur = &c
	}
	for _, t := range st.last.Recent {
		// a finished play always has a time. one without came from a
		// hand edited or older file and would sort as garbage
		if t.At != nil && len(p.recent) < keep {
			t.Playing = false
			p.recent = append(p.recent, t)
		}
	}
}
