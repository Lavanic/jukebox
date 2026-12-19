package main

import (
	"context"
	"io"
	"log"
	"net/http"
	"os"
	"slices"
	"sync"
	"testing"
	"time"
)

var t0 = time.Date(2026, 12, 14, 20, 0, 0, 0, time.UTC)

// the loop logs every song change, which is noise in test output
func TestMain(m *testing.M) {
	log.SetOutput(io.Discard)
	os.Exit(m.Run())
}

func song(id string, length time.Duration) *playback {
	return &playback{Playing: true, Kind: "track", ID: id, Title: id, Artist: "band", URL: "https://open.spotify.com/track/" + id, Duration: length}
}

// tape drives a player the way the poll loop would: one look a second
type tape struct {
	*player
	now     time.Time
	changes int
}

func newTape() *tape { return &tape{player: &player{}, now: t0} }

func (tp *tape) look(pb *playback) bool {
	changed := tp.observe(tp.now, pb)
	if changed {
		tp.changes++
	}
	return changed
}

// play listens to a song from pos for d, a second at a time
func (tp *tape) play(s *playback, pos, d time.Duration) {
	for el := time.Duration(0); el <= d; el += time.Second {
		c := *s
		c.Progress = pos + el
		tp.look(&c)
		if el < d {
			tp.now = tp.now.Add(time.Second)
		}
	}
}

func (tp *tape) skip(d time.Duration) { tp.now = tp.now.Add(d) }

func titles(s snapshot) []string {
	out := make([]string, len(s.Tracks))
	for i, t := range s.Tracks {
		out[i] = t.Title
	}
	return out
}

func wantTitles(t *testing.T, s snapshot, want ...string) {
	t.Helper()
	if got := titles(s); !slices.Equal(got, want) {
		t.Fatalf("showing %v, want %v", got, want)
	}
}

func TestFirstSongShowsAsPlaying(t *testing.T) {
	tp := newTape()
	if !tp.look(song("a", 3*time.Minute)) {
		t.Fatal("a song starting should be a change")
	}
	s := tp.snapshot()
	wantTitles(t, s, "a")
	if !s.Playing || !s.Tracks[0].Playing || s.Tracks[0].At != nil || s.Duration != 180000 {
		t.Fatalf("got %+v", s)
	}
}

func TestOnlyTheStartOfASongIsAChange(t *testing.T) {
	tp := newTape()
	tp.play(song("a", 3*time.Minute), 0, time.Minute)
	if tp.changes != 1 {
		t.Fatalf("%d changes over a minute of one song, want 1", tp.changes)
	}
}

func TestFinishedSongMovesDown(t *testing.T) {
	tp := newTape()
	tp.play(song("a", 3*time.Minute), 0, 3*time.Minute)
	ended := tp.now
	tp.skip(time.Second)
	tp.play(song("b", 3*time.Minute), 0, 10*time.Second)
	s := tp.snapshot()
	wantTitles(t, s, "b", "a")
	if s.Tracks[1].Playing || s.Tracks[1].At == nil {
		t.Fatalf("finished song should carry a time: %+v", s.Tracks[1])
	}
	// stamped when it was last heard, give or take the one poll between
	if at := time.UnixMilli(*s.Tracks[1].At); at.Sub(ended).Abs() > 2*time.Second {
		t.Fatalf("stamped %s, it ended at %s", at, ended)
	}
}

func TestSongAlreadyUnderwayAtStartupCounts(t *testing.T) {
	tp := newTape()
	// first thing ever seen is a song two minutes in, skipped right after
	tp.play(song("a", 3*time.Minute), 2*time.Minute, 3*time.Second)
	tp.skip(time.Second)
	tp.play(song("b", 3*time.Minute), 0, time.Second)
	wantTitles(t, tp.snapshot(), "b", "a")
	// that only goes for the first one, b was watched from its start
	tp.skip(time.Second)
	tp.play(song("c", 3*time.Minute), 2*time.Minute, time.Second)
	wantTitles(t, tp.snapshot(), "c", "a")
}

func TestPausedSongFoundAtStartupIsNotAPlay(t *testing.T) {
	tp := newTape()
	// could have been sitting there paused since yesterday for all we know
	paused := song("a", 3*time.Minute)
	paused.Playing, paused.Progress = false, 2*time.Minute
	tp.look(paused)
	wantTitles(t, tp.snapshot())
}

func TestEveryShownPlayHasARealTimestamp(t *testing.T) {
	tp := newTape()
	// one look at a song well underway, then spotify goes quiet
	a := song("a", 3*time.Minute)
	a.Progress = 2 * time.Minute
	tp.look(a)
	tp.lost()
	s := tp.snapshot()
	wantTitles(t, s, "a")
	if at := time.UnixMilli(*s.Tracks[0].At); !at.Equal(t0) {
		t.Fatalf("stamped %s, it was seen playing at %s", at, t0)
	}
}

func TestLastHeardIsNotStampedByALateAnswer(t *testing.T) {
	tp := newTape()
	tp.play(song("a", 3*time.Minute), 0, time.Minute)
	heardAt := tp.now
	// nothing for an hour, then spotify says nothing is on
	tp.skip(time.Hour)
	tp.look(nil)
	s := tp.snapshot()
	wantTitles(t, s, "a")
	if at := time.UnixMilli(*s.Tracks[0].At); at.Sub(heardAt) > maxGap {
		t.Fatalf("stamped %s, an hour after it was last known to be on (%s)", at, heardAt)
	}
}

func TestABlankBetweenSongsIsNotAStop(t *testing.T) {
	tp := newTape()
	tp.play(song("a", time.Minute), 0, time.Minute)
	before := tp.changes
	blank := &playback{Playing: true, Kind: "track"}
	tp.skip(time.Second)
	if tp.look(blank) || !tp.snapshot().Playing {
		t.Fatal("one look with no item yet shouldn't blink the box off")
	}
	tp.skip(time.Second)
	tp.play(song("b", time.Minute), 0, time.Second)
	wantTitles(t, tp.snapshot(), "b", "a")
	if tp.changes != before+1 {
		t.Fatalf("%d changes across one song change", tp.changes-before)
	}
	// but it can't stay blank forever and still be called playing
	for range 5 {
		tp.skip(time.Second)
		tp.look(blank)
	}
	if tp.snapshot().Playing {
		t.Fatal("still says playing after five looks of nothing")
	}
}

func TestSkippedSongsLeaveNoTrace(t *testing.T) {
	tp := newTape()
	tp.play(song("a", 3*time.Minute), 0, time.Minute)
	tp.skip(time.Second)
	for _, id := range []string{"b", "c", "d", "e"} {
		tp.play(song(id, 3*time.Minute), 0, 5*time.Second)
		tp.skip(time.Second)
	}
	tp.play(song("f", 3*time.Minute), 0, 2*time.Second)
	wantTitles(t, tp.snapshot(), "f", "a")
}

func TestShortSongCountsAtHalfItsLength(t *testing.T) {
	tp := newTape()
	tp.play(song("interlude", 40*time.Second), 0, 25*time.Second)
	tp.skip(time.Second)
	tp.play(song("b", 3*time.Minute), 0, time.Second)
	wantTitles(t, tp.snapshot(), "b", "interlude")
}

func TestPauseAndResume(t *testing.T) {
	tp := newTape()
	a := song("a", 3*time.Minute)
	tp.play(a, 0, time.Minute)
	heardAt := tp.now

	paused := *a
	paused.Playing, paused.Progress = false, time.Minute
	tp.skip(time.Second)
	if !tp.look(&paused) {
		t.Fatal("pausing should be a change")
	}
	s := tp.snapshot()
	wantTitles(t, s, "a")
	if s.Playing || s.Tracks[0].Playing || time.UnixMilli(*s.Tracks[0].At).Sub(heardAt).Abs() > 2*time.Second {
		t.Fatalf("paused song should be a recent play stamped when it stopped: %+v", s)
	}

	// an hour paused must not count as an hour of listening
	tp.skip(time.Hour)
	if tp.look(&paused) {
		t.Fatal("still paused isn't a change")
	}
	if tp.heard > 62*time.Second {
		t.Fatalf("heard %s after a minute of music", tp.heard)
	}

	tp.skip(time.Second)
	resumed := *a
	resumed.Progress = time.Minute
	if !tp.look(&resumed) {
		t.Fatal("resuming should be a change")
	}
	if s := tp.snapshot(); !s.Playing || len(s.Tracks) != 1 {
		t.Fatalf("got %+v", s)
	}
}

func TestBarelyHeardPausedSongIsNotShown(t *testing.T) {
	tp := newTape()
	tp.play(song("a", 3*time.Minute), 0, time.Minute)
	tp.skip(time.Second)
	b := song("b", 3*time.Minute)
	tp.play(b, 0, 5*time.Second)
	tp.skip(time.Second)
	paused := *b
	paused.Playing = false
	tp.look(&paused)
	// five seconds of b isn't a listen, a is still the last real play
	wantTitles(t, tp.snapshot(), "a")
}

func TestQueueRunningOutKeepsTheLastSongOnTop(t *testing.T) {
	tp := newTape()
	tp.play(song("a", time.Minute), 0, time.Minute)
	tp.skip(time.Second)
	if !tp.look(nil) {
		t.Fatal("music stopping should be a change")
	}
	s := tp.snapshot()
	wantTitles(t, s, "a")
	if s.Playing || s.Tracks[0].At == nil {
		t.Fatalf("got %+v", s)
	}
	tp.skip(10 * time.Second)
	if tp.look(nil) {
		t.Fatal("still nothing isn't a change")
	}
}

func TestRepeatOneCountsEachPlay(t *testing.T) {
	tp := newTape()
	a := song("a", time.Minute)
	tp.play(a, 0, 59*time.Second)
	tp.skip(time.Second)
	before := tp.changes
	tp.play(a, 0, 10*time.Second)
	if tp.changes != before+1 {
		t.Fatal("the song starting over should be a change")
	}
	wantTitles(t, tp.snapshot(), "a", "a")
}

func TestSeekIsAChangeButNotANewPlay(t *testing.T) {
	tp := newTape()
	a := song("a", 5*time.Minute)
	tp.play(a, 0, time.Minute)
	tp.skip(time.Second)
	before := tp.changes
	tp.play(a, 4*time.Minute, 5*time.Second)
	if tp.changes != before+1 {
		t.Fatalf("%d changes for one seek", tp.changes-before)
	}
	// scrubbing back to the start in the middle of a song isn't a replay
	tp.skip(time.Second)
	tp.play(a, 0, 5*time.Second)
	wantTitles(t, tp.snapshot(), "a")
}

func TestPrivateSessionsPodcastsAndAdsAreHidden(t *testing.T) {
	private := song("secret", 3*time.Minute)
	private.Private = true
	for name, hidden := range map[string]*playback{
		"private session": private,
		"podcast":         {Playing: true, Kind: "episode"},
		"ad":              {Playing: true, Kind: "ad"},
	} {
		t.Run(name, func(t *testing.T) {
			tp := newTape()
			tp.play(song("a", 3*time.Minute), 0, time.Minute)
			tp.skip(time.Second)
			tp.play(hidden, 0, time.Minute)
			s := tp.snapshot()
			wantTitles(t, s, "a")
			if s.Playing {
				t.Fatal("still says playing")
			}
			// and once it's over nothing of it is left behind
			tp.skip(time.Second)
			tp.play(song("b", 3*time.Minute), 0, time.Second)
			wantTitles(t, tp.snapshot(), "b", "a")
		})
	}
}

func TestNeverMoreThanThreeRows(t *testing.T) {
	tp := newTape()
	for _, id := range []string{"a", "b", "c", "d", "e"} {
		tp.play(song(id, time.Minute), 0, time.Minute)
		tp.skip(time.Second)
	}
	wantTitles(t, tp.snapshot(), "e", "d", "c")
	tp.look(nil)
	wantTitles(t, tp.snapshot(), "e", "d", "c")
	// and nothing piles up behind the three on show, this list gets
	// written to disk on every change
	if len(tp.recent) > keep {
		t.Fatalf("holding %d finished plays", len(tp.recent))
	}
}

func TestLostDemotesOnce(t *testing.T) {
	tp := newTape()
	tp.play(song("a", 3*time.Minute), 0, time.Minute)
	if !tp.lost() || tp.lost() {
		t.Fatal("lost should report a change exactly once")
	}
	s := tp.snapshot()
	wantTitles(t, s, "a")
	if s.Playing {
		t.Fatal("still says playing")
	}
	// and it picks straight back up when spotify answers again
	tp.skip(30 * time.Second)
	a := song("a", 3*time.Minute)
	a.Progress = 90 * time.Second
	if !tp.look(a) || !tp.snapshot().Playing {
		t.Fatal("should be playing again")
	}
}

func TestOutageDoesNotCountAsListening(t *testing.T) {
	tp := newTape()
	a := song("a", 3*time.Minute)
	tp.play(a, 0, 5*time.Second)
	tp.skip(10 * time.Minute)
	tp.play(song("b", 3*time.Minute), 0, time.Second)
	// five seconds heard plus one capped gap is well short of a listen
	wantTitles(t, tp.snapshot(), "b")
}

func plays(titles ...string) []play {
	out := make([]play, len(titles))
	for i, title := range titles {
		out[i] = play{Title: title, Artist: "band", URL: "https://open.spotify.com/track/" + title, At: t0.Add(-time.Duration(i+1) * time.Hour)}
	}
	return out
}

func TestSeedFillsAnEmptyHistory(t *testing.T) {
	tp := newTape()
	tp.seed(plays("x", "y", "z", "w"))
	wantTitles(t, tp.snapshot(), "x", "y", "z")
	tp.play(song("a", 3*time.Minute), 0, time.Second)
	wantTitles(t, tp.snapshot(), "a", "x", "y")
}

func TestSeedLeavesAFreshHistoryAlone(t *testing.T) {
	tp := newTape()
	for _, id := range []string{"a", "b", "c", "d"} {
		tp.play(song(id, time.Minute), 0, time.Minute)
		tp.skip(time.Second)
	}
	// spotify's list is a day behind ours here
	old := plays("x", "y", "z")
	for i := range old {
		old[i].At = old[i].At.Add(-24 * time.Hour)
	}
	tp.seed(old)
	tp.look(nil)
	wantTitles(t, tp.snapshot(), "d", "c", "b")
}

func TestSeedReplacesAStaleHistory(t *testing.T) {
	tp := newTape()
	for _, id := range []string{"a", "b", "c", "d"} {
		tp.play(song(id, time.Minute), 0, time.Minute)
		tp.skip(time.Second)
	}
	tp.look(nil)
	// the service was off for a week and plenty got played meanwhile
	fresh := plays("x", "y", "z")
	for i := range fresh {
		fresh[i].At = fresh[i].At.Add(7 * 24 * time.Hour)
	}
	tp.seed(fresh)
	// d was paused a week ago, it has no business above this week's plays
	wantTitles(t, tp.snapshot(), "x", "y", "z")
}

func TestSeedAfterARestartMidSong(t *testing.T) {
	tp := newTape()
	for _, id := range []string{"x", "y", "z"} {
		tp.play(song(id, time.Minute), 0, time.Minute)
		tp.skip(time.Second)
	}
	// eight minutes into a long one when the service goes down
	tp.play(song("long", 12*time.Minute), 0, 8*time.Minute)
	down := tp.now
	tp.lost()
	// while it's away the song ends and two more get played
	missed := []play{
		{Title: "c", URL: "https://open.spotify.com/track/c", At: down.Add(9 * time.Minute)},
		{Title: "b", URL: "https://open.spotify.com/track/b", At: down.Add(6 * time.Minute)},
		{Title: "long", URL: "https://open.spotify.com/track/long", At: down.Add(4 * time.Minute)},
	}
	tp.skip(10 * time.Minute)
	tp.seed(missed)
	wantTitles(t, tp.snapshot(), "c", "b", "long")
	tp.play(song("d", 3*time.Minute), 0, time.Second)
	wantTitles(t, tp.snapshot(), "d", "c", "b")
}

func TestSeedDoesNotRepeatThePausedSong(t *testing.T) {
	tp := newTape()
	a := song("a", 3*time.Minute)
	tp.play(a, 0, time.Minute)
	paused := *a
	paused.Playing = false
	tp.skip(time.Second)
	tp.look(&paused)
	tp.seed(plays("a", "y", "z"))
	wantTitles(t, tp.snapshot(), "a", "y", "z")
}

func TestPaceFitsInADay(t *testing.T) {
	const allowance = 23000
	listening := 8 * time.Hour
	asked := int(listening/pace.fast + (24*time.Hour-listening)/pace.idle)
	if asked > allowance*8/10 {
		t.Fatalf("%d requests on a day with %s of music, want well under spotify's %d", asked, listening, allowance)
	}
}

func TestWait(t *testing.T) {
	c := cadence{fast: time.Second, near: 3 * time.Second, idle: 10 * time.Second}
	at := func(pos, length time.Duration) *playback {
		s := song("a", length)
		s.Progress = pos
		return s
	}
	paused := at(time.Minute, 3*time.Minute)
	paused.Playing = false
	for name, tc := range map[string]struct {
		pb    *playback
		quiet time.Duration
		want  time.Duration
	}{
		"mid song":                {at(time.Minute, 3*time.Minute), 0, time.Second},
		"half a second left":      {at(179500*time.Millisecond, 3*time.Minute), 0, 650 * time.Millisecond},
		"on the last frame":       {at(3*time.Minute, 3*time.Minute), 0, 250 * time.Millisecond},
		"past the end":            {at(181*time.Second, 3*time.Minute), 0, 250 * time.Millisecond},
		"length unknown":          {at(time.Minute, 0), 0, time.Second},
		"just paused":             {paused, 10 * time.Second, 3 * time.Second},
		"paused for ages":         {paused, time.Hour, 10 * time.Second},
		"nothing, recently":       {nil, time.Minute, 3 * time.Second},
		"nothing for ages":        {nil, time.Hour, 10 * time.Second},
		"podcast, however active": {&playback{Playing: true, Kind: "episode"}, 0, 3 * time.Second},
	} {
		if got := c.wait(tc.pb, tc.quiet); got != tc.want {
			t.Errorf("%s: wait %s, want %s", name, got, tc.want)
		}
	}
}

func TestBackoff(t *testing.T) {
	j := &jukebox{pace: cadence{fast: time.Second}}
	for range 200 {
		if w := j.backoff(rateLimited{30 * time.Second}, 1); w < 30*time.Second || w > 31*time.Second {
			t.Fatalf("rate limit wait %s, want what spotify asked plus up to a second", w)
		}
		if w := j.backoff(apiError{status: http.StatusBadGateway}, 1); w < 500*time.Millisecond || w > time.Second {
			t.Fatalf("first retry after %s", w)
		}
		if w := j.backoff(apiError{status: http.StatusBadGateway}, 50); w < 15*time.Second || w > 30*time.Second {
			t.Fatalf("long outage retries every %s, want 15 to 30s", w)
		}
		if w := j.backoff(apiError{status: http.StatusBadRequest}, 50); w < 150*time.Second || w > 5*time.Minute {
			t.Fatalf("dead token retries every %s, want minutes", w)
		}
	}
}

// watch runs the loop against the fake on a clock fast enough to sit
// through, and hands back a way to wait for a snapshot
func watch(t *testing.T, sp *spotify, trust time.Duration) (until func(what string, ok func(snapshot) bool), stop func()) {
	t.Helper()
	var (
		mu   sync.Mutex
		seen []snapshot
	)
	j := &jukebox{
		sp:    sp,
		pl:    &player{},
		pace:  cadence{fast: 5 * time.Millisecond, near: 5 * time.Millisecond, idle: 5 * time.Millisecond},
		trust: trust,
		publish: func(s snapshot, changed bool) {
			if changed {
				mu.Lock()
				seen = append(seen, s)
				mu.Unlock()
			}
		},
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { j.run(ctx); close(done) }()
	t.Cleanup(cancel)

	until = func(what string, ok func(snapshot) bool) {
		t.Helper()
		deadline := time.Now().Add(5 * time.Second)
		for time.Now().Before(deadline) {
			mu.Lock()
			n := len(seen)
			hit := n > 0 && ok(seen[n-1])
			mu.Unlock()
			if hit {
				return
			}
			time.Sleep(time.Millisecond)
		}
		mu.Lock()
		defer mu.Unlock()
		t.Fatalf("never saw %s, %d changes went by, last %+v", what, len(seen), seen[max(len(seen)-1, 0):])
	}
	stop = func() {
		t.Helper()
		cancel()
		select {
		case <-done:
		case <-time.After(2 * time.Second):
			t.Fatal("run didn't stop when its context ended")
		}
	}
	return until, stop
}

func playing(s snapshot) bool { return s.Playing && s.Tracks[0].Title == "Shoot to Thrill" }
func stopped(s snapshot) bool { return !s.Playing }

func TestRunRidesOutABlipWithoutFlinching(t *testing.T) {
	f, sp := newFake(t)
	until, stop := watch(t, sp, time.Hour)
	until("the first song", playing)

	f.set(func() { f.status = http.StatusBadGateway })
	before := f.count()
	for f.count() < before+4 {
		time.Sleep(time.Millisecond)
	}
	// four failed tries in and well inside the trust window
	until("it to keep saying playing", playing)

	f.set(func() {
		f.status = http.StatusOK
		f.body = `{"is_playing":false,"currently_playing_type":"track","item":null}`
	})
	until("the music stopping once spotify is back", stopped)
	stop()
}

func TestRunStopsVouchingDuringALongRateLimit(t *testing.T) {
	f, sp := newFake(t)
	until, stop := watch(t, sp, 50*time.Millisecond)
	until("the first song", playing)

	// spotify asks for an hour. the next try is that far off, the
	// demotion can't wait for it
	f.set(func() { f.status = http.StatusTooManyRequests; f.header = http.Header{"Retry-After": {"3600"}} })
	until("playing dropped while still rate limited", stopped)
	f.mu.Lock()
	limited := f.limited
	f.mu.Unlock()
	if limited != 1 {
		t.Fatalf("%d requests went out during the hour it was told to wait, want just the one that got the 429", limited)
	}
	stop()
}

func TestRunWaitsOutARateLimitThenCarriesOn(t *testing.T) {
	f, sp := newFake(t)
	until, stop := watch(t, sp, time.Hour)
	until("the first song", playing)

	f.set(func() { f.status = http.StatusTooManyRequests; f.header = http.Header{"Retry-After": {"1"}} })
	for {
		f.mu.Lock()
		limited := f.limited
		f.mu.Unlock()
		if limited > 0 {
			break
		}
		time.Sleep(time.Millisecond)
	}
	asked := time.Now()
	f.set(func() {
		f.status = http.StatusOK
		f.header = nil
		f.body = `{"is_playing":false,"currently_playing_type":"track","item":null}`
	})
	until("the music stopping, after the wait", stopped)
	if waited := time.Since(asked); waited < 900*time.Millisecond {
		t.Fatalf("back after %s, spotify asked for a full second", waited)
	}
	f.mu.Lock()
	limited := f.limited
	f.mu.Unlock()
	if limited != 1 {
		t.Fatalf("%d requests were turned away, want 1: it should have stayed away until told", limited)
	}
	stop()
}

func TestRunDoesNotHammerASongStuckOnItsLastFrame(t *testing.T) {
	f, sp := newFake(t)
	// spotify claims 20ms left, forever
	f.set(func() {
		f.body = `{"is_playing":true,"progress_ms":317980,"currently_playing_type":"track","item":{"id":"abc","name":"Shoot to Thrill","duration_ms":318000,"artists":[{"name":"AC/DC"}]}}`
	})
	j := &jukebox{sp: sp, pl: &player{}, pace: cadence{fast: 600 * time.Millisecond, near: time.Second, idle: time.Second}, trust: time.Hour, publish: func(snapshot, bool) {}}
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	j.run(ctx)
	// each "nearly over" answer earns a look 170ms later. nine of those
	// fit in the first second and a half, then it has to fall back to
	// the normal pace. left unchecked it would be 17 or so by now
	if n := f.count(); n < 8 || n > 13 {
		t.Fatalf("%d requests in 3s, want the short burst and then the normal pace", n)
	}
}

func TestSeedTakesSpotifysTimeForASongItAlsoHas(t *testing.T) {
	tp := newTape()
	a := song("a", 3*time.Minute)
	tp.play(a, 0, time.Minute)
	stoppedAt := tp.now
	tp.lost()
	// down for a bit. meanwhile a played out and spotify logged it,
	// along with something that finished just before a did
	tp.seed([]play{
		{Title: "a", URL: a.URL, At: stoppedAt.Add(20 * time.Second)},
		{Title: "b", URL: "https://open.spotify.com/track/b", At: stoppedAt.Add(8 * time.Second)},
	})
	s := tp.snapshot()
	wantTitles(t, s, "a", "b")
	if *s.Tracks[0].At < *s.Tracks[1].At {
		t.Fatalf("a is on top but stamped older than b: %d < %d", *s.Tracks[0].At, *s.Tracks[1].At)
	}
}
