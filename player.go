package main

import (
	"context"
	"errors"
	"log"
	"math/rand/v2"
	"net/http"
	"time"
)

// the part that decides what the site shows. spotify only ever answers
// "what's on right now", so the history is built here by watching one
// answer turn into the next

const (
	// a song has to play this long to count as listened to, the same
	// bar spotify uses for its own history. skipping through a
	// playlist shouldn't fill the list with songs nobody heard
	heardEnough = 30 * time.Second
	// how many songs the box on the site has room for
	keep = 3
	// errors for this long and "playing" turns into a guess, so stop
	// claiming it
	trustFor = 20 * time.Second
	// the most listening one look can vouch for. looks are a second
	// apart, anything much longer means we weren't really watching
	maxGap = 10 * time.Second
)

// track is one row of the box, the same shape ohrt.dev already draws
type track struct {
	Title   string `json:"title"`
	Artist  string `json:"artist"`
	URL     string `json:"url"`
	Playing bool   `json:"playing"`
	// unix ms it was last heard, null while it's still playing
	At *int64 `json:"at"`
}

// snapshot is everything a client gets. progress and as_of are there
// so a page can draw a moving progress bar without asking again
type snapshot struct {
	Playing  bool    `json:"playing"`
	Tracks   []track `json:"tracks"`
	Progress int64   `json:"progress_ms"`
	Duration int64   `json:"duration_ms"`
	// unix ms of spotify's last answer, 0 before the first one
	AsOf int64 `json:"as_of"`
}

func (pb *playback) track(at time.Time) track {
	t := track{Title: pb.Title, Artist: pb.Artist, URL: pb.URL}
	if at.IsZero() {
		t.Playing = true
	} else {
		ms := at.UnixMilli()
		t.At = &ms
	}
	return t
}

// player is the state machine. nothing in here does io or reads the
// clock, every time comes in as an argument, so tests can replay a
// whole evening of listening in a microsecond
type player struct {
	// the song spotify last reported, playing or paused
	cur *playback
	// how long cur has actually played, pauses don't count
	heard time.Duration
	// last time cur was known to be playing
	last time.Time
	// last time spotify answered at all
	seen time.Time
	// finished plays, newest first
	recent []track
	// looks in a row where spotify said "playing" but not what
	blanks int
}

// observe takes spotify's latest answer and reports whether what the
// site should show has changed
func (p *player) observe(now time.Time, pb *playback) bool {
	prev, gap := p.cur, now.Sub(p.seen)
	p.seen = now
	if prev != nil && prev.Playing {
		// capped so coming back from an outage doesn't count as having
		// listened the whole time, or stamp the song as heard just now
		// when the last anyone knew of it was an hour ago
		credit := min(gap, maxGap)
		p.heard += credit
		p.last = p.last.Add(credit)
	}

	// between two songs spotify sometimes says it's playing before it
	// knows what. calling that a stop would blink the box off and on
	// again, so let it slide for a couple of looks
	if pb != nil && pb.Playing && pb.Kind == "track" && pb.ID == "" && !pb.Private &&
		prev != nil && prev.Playing && p.blanks < 2 {
		p.blanks++
		return false
	}
	p.blanks = 0
	// private sessions, podcasts and ads all count as nothing playing.
	// the first is the point of a private session, the other two just
	// aren't music
	if pb != nil && (pb.Private || pb.Kind != "track" || pb.ID == "") {
		pb = nil
	}

	switch {
	case pb == nil:
		if prev == nil || !prev.Playing {
			return false
		}
		prev.Playing = false
		return true
	case prev == nil || pb.ID != prev.ID || replayed(prev, pb, gap):
		p.finish()
		p.heard = 0
		if prev == nil && pb.Playing {
			// first look after starting up with nothing remembered. a
			// song found two minutes in was being listened to before
			// we were, so take its word for the part we missed
			p.heard = pb.Progress
		}
		p.set(now, pb)
		return true
	}
	changed := pb.Playing != prev.Playing || jumped(prev, pb, gap)
	p.set(now, pb)
	return changed
}

func (p *player) set(now time.Time, pb *playback) {
	c := *pb
	p.cur = &c
	if c.Playing {
		p.last = now
	}
}

// replayed spots the same song starting over (repeat one, or the same
// track twice in a queue). the id never changes for that, the only
// tell is the position running backwards right when it was due to end
func replayed(prev, pb *playback, gap time.Duration) bool {
	if !prev.Playing || prev.Duration == 0 || pb.Progress >= prev.Progress {
		return false
	}
	return prev.Progress+gap >= prev.Duration-3*time.Second
}

// jumped spots a seek, so pages drawing a progress bar get told
func jumped(prev, pb *playback, gap time.Duration) bool {
	want := prev.Progress
	if prev.Playing {
		want += gap
	}
	return (pb.Progress - want).Abs() > 3*time.Second
}

// counted says whether cur was really listened to. short songs only
// need half their length, or a 40 second interlude could never count
func (p *player) counted() bool {
	need := heardEnough
	if half := p.cur.Duration / 2; half > 0 && half < need {
		need = half
	}
	return p.heard >= need && !p.last.IsZero()
}

// shown says whether cur has a row of its own while it isn't playing
func (p *player) shown() bool {
	return p.cur != nil && !p.cur.Playing && p.counted()
}

// finish files cur under recent plays, if it earned it
func (p *player) finish() {
	if p.cur == nil || !p.counted() {
		return
	}
	p.recent = append([]track{p.cur.track(p.last)}, p.recent...)
	if len(p.recent) > keep {
		p.recent = p.recent[:keep]
	}
}

// lost is for when spotify stops answering mid song. the song is
// probably still going, but nobody can vouch for it anymore
func (p *player) lost() bool {
	if p.cur == nil || !p.cur.Playing {
		return false
	}
	p.cur.Playing = false
	return true
}

// seed catches the history up from spotify's own list. on a first run
// that's all there is. after time away it fills in what was played
// while nobody was watching
func (p *player) seed(plays []play) {
	if len(plays) == 0 {
		return
	}
	// the newest thing we know about ourselves
	known := p.last
	if len(p.recent) > 0 && p.recent[0].At != nil {
		if at := time.UnixMilli(*p.recent[0].At); at.After(known) {
			known = at
		}
	}
	// spotify stamps a play a little differently than we do, so a
	// minute of slack before deciding it knows something we don't
	missed := plays[0].At.After(known.Add(time.Minute))
	if !missed && len(p.recent) >= keep {
		return
	}
	if c := p.cur; c != nil && !c.Playing && (missed || plays[0].URL != c.URL && plays[0].At.After(p.last)) {
		// whatever was on back then, something has been played since
		// and it isn't the latest anymore
		p.cur = nil
	}
	fresh := make([]track, 0, keep)
	skipped := false
	for _, pl := range plays {
		if len(fresh) == keep {
			break
		}
		// the song already showing on top would appear twice. spotify
		// saw it through to the end though, so its time is the better one
		if !skipped && p.shown() && pl.URL == p.cur.URL {
			skipped = true
			if pl.At.After(p.last) {
				p.last = pl.At
			}
			continue
		}
		ms := pl.At.UnixMilli()
		fresh = append(fresh, track{Title: pl.Title, Artist: pl.Artist, URL: pl.URL, At: &ms})
	}
	p.recent = fresh
}

func (p *player) snapshot() snapshot {
	s := snapshot{Tracks: make([]track, 0, keep)}
	if !p.seen.IsZero() {
		s.AsOf = p.seen.UnixMilli()
	}
	if c := p.cur; c != nil {
		switch {
		case c.Playing:
			s.Playing = true
			s.Tracks = append(s.Tracks, c.track(time.Time{}))
			s.Progress, s.Duration = c.Progress.Milliseconds(), c.Duration.Milliseconds()
		case p.shown():
			// paused, or stopped after the last song of a queue
			s.Tracks = append(s.Tracks, c.track(p.last))
		}
	}
	for _, t := range p.recent {
		if len(s.Tracks) == keep {
			break
		}
		s.Tracks = append(s.Tracks, t)
	}
	return s
}

// cadence is how often to ask. spotify has no way to push a song
// change, so being quick means asking a lot while it matters and
// barely at all when it doesn't
type cadence struct {
	// a song is playing
	fast time.Duration
	// it stopped not long ago, he might hit play again any second
	near time.Duration
	// nothing for a while
	idle time.Duration
}

// spotify never minds a burst, once a second for 25 minutes went by
// without a 429. what it counts is the day: somewhere around 23,000
// requests and it shuts the door until the day rolls over, which a
// look every second while playing and every 5 idle ran into after two
// hours of music. these cost about 18,000 on a day with eight hours of
// it. a song's end is still caught on time, wait aims for it
var pace = cadence{fast: 2 * time.Second, near: 2 * time.Second, idle: 15 * time.Second}

// wait is how long to sleep after this answer. quiet is how long it's
// been since anything was playing
func (c cadence) wait(pb *playback, quiet time.Duration) time.Duration {
	if pb == nil || !pb.Playing || pb.Kind != "track" {
		if quiet < 5*time.Minute {
			return c.near
		}
		return c.idle
	}
	// the answer says how much of the song is left, so the next look
	// can land right as it ends instead of up to a second late. the
	// floor is for a song that's a few ms from done
	if left := pb.Duration - pb.Progress; pb.Duration > 0 && left < c.fast {
		return max(left+150*time.Millisecond, c.fast/4)
	}
	return c.fast
}

// jukebox ties the client, the state machine and whoever wants to know
// about changes together
type jukebox struct {
	sp   *spotify
	pl   *player
	pace cadence
	// how long "playing" outlives spotify's last answer
	trust time.Duration
	// called after every answer from spotify. changed is false when
	// only the position moved
	publish func(s snapshot, changed bool)
}

// run polls until ctx ends. it never gives up: an error just means a
// longer wait before the next try
func (j *jukebox) run(ctx context.Context) {
	var (
		// when the current run of errors began
		failing time.Time
		streak  int
		active  = time.Now()
		// after a 429 everything runs at half speed for a while
		slowUntil time.Time
		// looks in a row that came quicker than the fast pace
		rushed int
		said   string
	)
	for {
		pb, err := j.sp.now(ctx)
		if ctx.Err() != nil {
			return
		}
		now := time.Now()
		var wait time.Duration
		if err == nil {
			if streak > 0 {
				log.Printf("spotify is answering again after %d failed tries", streak)
			}
			failing, streak = time.Time{}, 0
			if pb != nil && pb.Playing {
				active = now
			}
			changed := j.pl.observe(now, pb)
			s := j.pl.snapshot()
			// a seek is a change too but reads the same, no need to
			// log the song twice
			if line := describe(s); changed && line != said {
				log.Print(line)
				said = line
			}
			j.publish(s, changed)
			wait = j.pace.wait(pb, now.Sub(active))
			// a device that dropped offline can leave spotify saying
			// "playing, 50ms left" forever. chasing the end of a song
			// is worth a few quick looks, not a standing 4 a second
			if wait < j.pace.fast {
				if rushed++; rushed > 8 {
					wait = j.pace.fast
				}
			} else {
				rushed = 0
			}
			if now.Before(slowUntil) {
				wait *= 2
			}
		} else {
			streak++
			if failing.IsZero() {
				failing = now
			}
			wait = j.backoff(err, streak)
			var rl rateLimited
			if errors.As(err, &rl) {
				slowUntil = now.Add(rl.wait + 10*time.Minute)
			}
			// 1, 2, 4, 8... so a long outage is a few lines, not thousands
			if streak&(streak-1) == 0 {
				log.Printf("try %d: %v, next in %s", streak, err, wait.Round(100*time.Millisecond))
			}
			// the wait can be far longer than the trust (a 429 can ask
			// for an hour), so the song gets demoted partway through
			// it and not whenever the next try happens to come around.
			// counted from the last good answer, a request that hung
			// for eight seconds before failing already used up some
			vouched := j.pl.seen
			if vouched.IsZero() {
				vouched = failing
			}
			if left := vouched.Add(j.trust).Sub(now); left < wait {
				if !sleep(ctx, left) {
					return
				}
				wait -= max(left, 0)
				if j.pl.lost() {
					log.Print("lost touch with spotify mid song, not calling it playing anymore")
					j.publish(j.pl.snapshot(), true)
				}
			}
		}
		if !sleep(ctx, wait) {
			return
		}
	}
}

// sleep reports false if ctx ended first
func sleep(ctx context.Context, d time.Duration) bool {
	if d <= 0 {
		return ctx.Err() == nil
	}
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-t.C:
		return true
	}
}

func (j *jukebox) backoff(err error, streak int) time.Duration {
	var rl rateLimited
	if errors.As(err, &rl) {
		// a little past what was asked, landing exactly on the second
		// tends to earn another 429
		return rl.wait + time.Duration(rand.Int64N(int64(time.Second)))
	}
	limit := 30 * time.Second
	var ae apiError
	if errors.As(err, &ae) && (ae.status == http.StatusBadRequest || ae.status == http.StatusForbidden) {
		// the refresh token was revoked or premium lapsed. retrying
		// fast won't fix either, only `jukebox auth` or a payment will
		limit = 5 * time.Minute
	}
	wait := j.pace.fast << min(streak-1, 10)
	if wait > limit {
		wait = limit
	}
	// spread out so a spotify-wide outage doesn't get everyone's
	// retries back in step
	return wait/2 + time.Duration(rand.Int64N(int64(wait/2)+1))
}

func describe(s snapshot) string {
	if len(s.Tracks) == 0 {
		return "nothing to show yet"
	}
	t := s.Tracks[0]
	if t.Playing {
		return "playing: " + t.Title + " by " + t.Artist
	}
	return "stopped, last play was " + t.Title + " by " + t.Artist
}
