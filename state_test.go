package main

import (
	"fmt"
	"math/rand/v2"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestStateSurvivesARestart(t *testing.T) {
	path := filepath.Join(t.TempDir(), "state.json")
	tp := newTape()
	tp.play(song("a", time.Minute), 0, time.Minute)
	tp.skip(time.Second)
	tp.play(song("b", 3*time.Minute), 0, 45*time.Second)

	st, err := open(path)
	if err != nil {
		t.Fatal(err)
	}
	if err := st.save(tp.player); err != nil {
		t.Fatal(err)
	}

	st, err = open(path)
	if err != nil {
		t.Fatal(err)
	}
	back := &tape{player: &player{}, now: tp.now.Add(5 * time.Second)}
	st.restore(back.player)

	// nobody watched while it was down, so b can't be called playing yet
	s := back.snapshot()
	wantTitles(t, s, "b", "a")
	if s.Playing {
		t.Fatal("says playing straight out of the file")
	}
	// spotify confirms it's still on and the box picks up where it was,
	// including the 45 seconds already heard
	b := song("b", 3*time.Minute)
	b.Progress = 51 * time.Second
	if !back.look(b) || !back.snapshot().Playing {
		t.Fatal("should be playing again after the first look")
	}
	back.skip(time.Second)
	back.play(song("c", 3*time.Minute), 0, time.Second)
	wantTitles(t, back.snapshot(), "c", "b", "a")
}

func TestRestoredSongKeepsItsOwnTimestamp(t *testing.T) {
	path := filepath.Join(t.TempDir(), "state.json")
	tp := newTape()
	tp.play(song("a", 3*time.Minute), 0, time.Minute)
	heardAt := tp.now
	st, _ := open(path)
	if err := st.save(tp.player); err != nil {
		t.Fatal(err)
	}

	// down for six hours, and something else is on when it comes back
	st, _ = open(path)
	back := &tape{player: &player{}, now: tp.now.Add(6 * time.Hour)}
	st.restore(back.player)
	back.play(song("b", 3*time.Minute), 0, time.Second)
	s := back.snapshot()
	wantTitles(t, s, "b", "a")
	if at := time.UnixMilli(*s.Tracks[1].At); !at.Equal(heardAt) {
		t.Fatalf("a is stamped %s, it was last heard at %s", at, heardAt)
	}
}

func TestMissingOrMangledStateIsAFreshStart(t *testing.T) {
	dir := t.TempDir()
	st, err := open(filepath.Join(dir, "nope.json"))
	if err != nil {
		t.Fatalf("a first run isn't an error: %v", err)
	}
	p := &player{}
	st.restore(p)
	if len(p.snapshot().Tracks) != 0 {
		t.Fatal("expected nothing")
	}

	bad := filepath.Join(dir, "bad.json")
	os.WriteFile(bad, []byte(`{"recent":[{"title":"half a fi`), 0o600)
	st, err = open(bad)
	if err == nil {
		t.Fatal("a mangled file should be reported")
	}
	st.restore(p)
	if len(p.snapshot().Tracks) != 0 {
		t.Fatal("half a file leaked into the player")
	}
	// and the next save has to replace it cleanly
	if err := st.save(p); err != nil {
		t.Fatal(err)
	}
	if _, err := open(bad); err != nil {
		t.Fatalf("still mangled after a save: %v", err)
	}
}

func TestStateFileIsPrivateAndLeavesNoTempBehind(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "state.json")
	st, _ := open(path)
	if err := st.rotated("from-env", "newer"); err != nil {
		t.Fatal(err)
	}
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if info.Mode().Perm() != 0o600 {
		t.Fatalf("mode %o, there's a token in there", info.Mode().Perm())
	}
	entries, _ := os.ReadDir(dir)
	if len(entries) != 1 {
		t.Fatalf("%d files in the state dir, want just the one", len(entries))
	}
}

func TestHandEditedStateCannotCrashTheBoot(t *testing.T) {
	path := filepath.Join(t.TempDir(), "state.json")
	// a finished play with no time, a row count past what the box
	// holds, and a song marked playing with no record of when
	os.WriteFile(path, []byte(`{"cur":{"Playing":true,"Kind":"track","ID":"x","Title":"x","Duration":180000000000},"heard":90000000000,
		"recent":[{"title":"a","at":null},{"title":"b","at":5,"playing":true},{"title":"c","at":4},{"title":"d","at":3},{"title":"e","at":2}]}`), 0o600)
	st, err := open(path)
	if err != nil {
		t.Fatal(err)
	}
	p := &player{}
	st.restore(p)
	sane := func(when string) {
		t.Helper()
		s := p.snapshot()
		if len(s.Tracks) > keep || s.Playing {
			t.Fatalf("%s: %+v", when, s)
		}
		for _, row := range s.Tracks {
			if row.At == nil || row.Playing {
				t.Fatalf("%s: a row with no time made it through: %+v", when, row)
			}
		}
	}
	sane("straight out of the file")
	wantTitles(t, p.snapshot(), "b", "c", "d")
	p.seed(plays("y", "z"))
	sane("after catching up from spotify")
}

func TestSavedStateIsACopy(t *testing.T) {
	path := filepath.Join(t.TempDir(), "state.json")
	tp := newTape()
	for _, id := range []string{"a", "b", "c", "d"} {
		tp.play(song(id, time.Minute), 0, time.Minute)
		tp.skip(time.Second)
	}
	st, _ := open(path)
	if err := st.save(tp.player); err != nil {
		t.Fatal(err)
	}
	// the player moves on, then something unrelated rewrites the file
	tp.play(song("e", time.Minute), 0, time.Minute)
	tp.skip(time.Second)
	tp.play(song("f", time.Minute), 0, time.Second)
	st.rotated("from-env", "newer")

	st, _ = open(path)
	back := &player{}
	st.restore(back)
	wantTitles(t, back.snapshot(), "d", "c", "b")
}

func TestSaveFailureIsReported(t *testing.T) {
	st, _ := open(filepath.Join(t.TempDir(), "no", "such", "dir", "state.json"))
	if err := st.save(&player{}); err == nil {
		t.Fatal("writing into a directory that isn't there should fail loudly")
	}

	// the write works but the swap can't: the path is taken by a directory
	dir := t.TempDir()
	path := filepath.Join(dir, "state.json")
	os.Mkdir(path, 0o700)
	os.WriteFile(filepath.Join(path, "keep"), nil, 0o600)
	st = &store{path: path}
	if err := st.save(&player{}); err == nil {
		t.Fatal("swapping a file over a directory should fail")
	}
	if entries, _ := os.ReadDir(dir); len(entries) != 1 {
		t.Fatalf("a failed save left its temp file behind: %v", entries)
	}
}

func TestOversizedStateFileIsNotRead(t *testing.T) {
	path := filepath.Join(t.TempDir(), "state.json")
	f, _ := os.Create(path)
	f.Truncate(50 << 20)
	f.Close()
	st, err := open(path)
	if err == nil {
		t.Fatal("50MB of something isn't a state file")
	}
	p := &player{}
	st.restore(p)
	if len(p.snapshot().Tracks) != 0 {
		t.Fatal("expected a fresh start")
	}
}

func TestRotatedTokenWinsUntilAuthIsRunAgain(t *testing.T) {
	path := filepath.Join(t.TempDir(), "state.json")
	st, _ := open(path)
	if got := st.token("from-env"); got != "from-env" {
		t.Fatalf("with nothing saved got %q", got)
	}
	// spotify rotates twice over the months
	st.rotated("from-env", "second")
	st.rotated("second", "third")

	st, _ = open(path)
	if got := st.token("from-env"); got != "third" {
		t.Fatalf("after a restart got %q, the one in .env is dead by now", got)
	}
	// then auth is run again and .env gets a brand new one
	if got := st.token("reissued"); got != "reissued" {
		t.Fatalf("got %q, a fresh login should beat anything saved", got)
	}
	st.rotated("reissued", "fourth")
	st, _ = open(path)
	if got := st.token("reissued"); got != "fourth" {
		t.Fatalf("got %q", got)
	}
}

func TestSavingPlaysKeepsTheToken(t *testing.T) {
	path := filepath.Join(t.TempDir(), "state.json")
	st, _ := open(path)
	st.rotated("from-env", "newer")
	tp := newTape()
	tp.play(song("a", time.Minute), 0, time.Minute)
	if err := st.save(tp.player); err != nil {
		t.Fatal(err)
	}
	st, _ = open(path)
	if got := st.token("from-env"); got != "newer" {
		t.Fatalf("a track change wiped the rotated token, got %q", got)
	}
}

// a few thousand made up evenings of listening, checked after every
// look for the things that must hold no matter what gets played how
func TestRandomListeningNeverBreaksTheBox(t *testing.T) {
	for seed := range uint64(2000) {
		rng := rand.New(rand.NewPCG(seed, 1))
		tp := newTape()
		var cur *playback
		heard := map[string]time.Duration{}
		length := map[string]time.Duration{}
		next := 0
		for step := range 120 {
			gap := time.Duration(250+rng.IntN(2000)) * time.Millisecond
			if rng.IntN(25) == 0 {
				// an outage, nobody looked for a while
				gap = time.Duration(rng.IntN(600)) * time.Second
			}
			tp.now = tp.now.Add(gap)
			if cur != nil && cur.Playing {
				cur.Progress += gap
				heard[cur.Title] += min(gap, maxGap)
			}
			// what spotify answers this time. usually the song as it
			// stands, now and then something that mustn't be shown
			answer := func() *playback { c := *cur; return &c }
			switch roll := rng.IntN(100); {
			case cur == nil || roll < 12 || cur.Playing && cur.Progress >= cur.Duration:
				next++
				cur = song(fmt.Sprint("s", next), time.Duration(5+rng.IntN(600))*time.Second)
				length[cur.Title] = cur.Duration
				cur.Playing = rng.IntN(5) > 0
			case roll < 20:
				cur.Playing = !cur.Playing
			case roll < 24:
				cur.Progress = time.Duration(rng.Int64N(int64(cur.Duration)))
			case roll < 28:
				answer = func() *playback { return nil }
			case roll < 31:
				answer = func() *playback { return &playback{Playing: true, Kind: "episode"} }
			case roll < 34:
				answer = func() *playback { c := *cur; c.Private = true; return &c }
			}
			pb := answer()
			if tp.cur == nil && pb != nil && pb.Playing && pb.Kind == "track" && !pb.Private {
				// a song first seen already underway gets credit for
				// the part before anyone was watching
				heard[pb.Title] = max(heard[pb.Title], pb.Progress)
			}
			if rng.IntN(40) == 0 {
				// through a restart
				path := filepath.Join(t.TempDir(), "state.json")
				st, _ := open(path)
				if err := st.save(tp.player); err != nil {
					t.Fatal(err)
				}
				st, _ = open(path)
				tp.player = &player{}
				st.restore(tp.player)
			}
			tp.look(pb)

			s := tp.snapshot()
			fail := func(why string) {
				t.Helper()
				t.Fatalf("seed %d step %d: %s\n%+v", seed, step, why, s)
			}
			if len(s.Tracks) > keep {
				fail("more rows than the box holds")
			}
			last := tp.now.UnixMilli() + 1
			for i, row := range s.Tracks {
				switch {
				case row.Playing && (i != 0 || row.At != nil || !s.Playing):
					fail("a playing row has to be the first, with no time")
				case !row.Playing && row.At == nil:
					fail("a finished row has no time")
				case !row.Playing && *row.At > last:
					fail("rows out of order, or stamped in the future")
				// the rule spelled out rather than borrowed from the
				// code, or changing it there would move the goalposts here
				case !row.Playing && heard[row.Title] < min(30*time.Second, length[row.Title]/2):
					fail(row.Title + " is listed as played but was barely heard")
				}
				if row.At != nil {
					last = *row.At
				}
			}
			if s.Playing && (pb == nil || pb.Private || pb.Kind != "track" || !pb.Playing) {
				fail("says playing when spotify's answer was nothing, hidden or paused")
			}
			if s.Playing != (len(s.Tracks) > 0 && s.Tracks[0].Playing) {
				fail("playing flag disagrees with the first row")
			}
			if !s.Playing && (s.Progress != 0 || s.Duration != 0) {
				fail("progress reported with nothing playing")
			}
		}
	}
}
