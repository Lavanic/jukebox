package main

import (
	"context"
	"fmt"
	"log"
	"net"
	"os"
	"os/signal"
	"strings"
	"syscall"
)

func main() {
	// journald stamps every line already
	log.SetFlags(0)

	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()

	sp := newSpotify(need("SPOTIFY_CLIENT_ID"), need("SPOTIFY_CLIENT_SECRET"), os.Getenv("SPOTIFY_REFRESH_TOKEN"))

	if len(os.Args) == 2 && os.Args[1] == "auth" {
		if err := auth(ctx, sp, os.Stdout); err != nil {
			log.Fatal(err)
		}
		return
	}
	if len(os.Args) > 1 {
		fmt.Fprintln(os.Stderr, "usage: jukebox [auth]")
		os.Exit(2)
	}
	if sp.refresh == "" {
		log.Fatal("SPOTIFY_REFRESH_TOKEN isn't set, run `jukebox auth` first")
	}

	// bound before anything slow happens. a page that reconnects right
	// after a restart should find the door open, a refused stream isn't
	// retried by the browser
	addr := or("JUKEBOX_ADDR", "127.0.0.1:8787")
	ln, err := net.Listen("tcp", addr)
	if err != nil {
		log.Fatal(err)
	}

	h := newHub()
	j := &jukebox{sp: sp, pl: &player{}, pace: pace, trust: trustFor, publish: h.publish}

	var origins []string
	for o := range strings.SplitSeq(or("JUKEBOX_ORIGINS", "https://ohrt.dev"), ",") {
		if o = strings.TrimSpace(o); o != "" {
			origins = append(origins, o)
		}
	}
	srv := &server{hub: h, origins: origins, beat: heartbeat, life: maxStream}
	log.Printf("listening on %s, %s", addr, describe(j.pl.snapshot()))
	done := make(chan struct{})
	go func() {
		defer close(done)
		// best effort, without it the list just starts out empty
		if plays, err := sp.recent(ctx, keep); err != nil {
			log.Printf("couldn't fetch recent plays: %v", err)
		} else {
			j.pl.seed(plays)
			j.publish(j.pl.snapshot(), true)
		}
		j.run(ctx)
	}()
	err = srv.serve(ctx, ln)
	// if serve failed outright the loop is still going and has to be told
	stop()
	<-done
	if err != nil {
		log.Fatal(err)
	}
}

func or(key, fallback string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	return fallback
}

func need(key string) string {
	v := os.Getenv(key)
	if v == "" {
		log.Fatalf("%s isn't set, see .env.example", key)
	}
	return v
}
