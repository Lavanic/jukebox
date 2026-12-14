package main

import (
	"context"
	"fmt"
	"log"
	"os"
	"os/signal"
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

	j := &jukebox{sp: sp, pl: &player{}, pace: pace, trust: trustFor, publish: func(snapshot, bool) {}}
	// best effort, without it the list just starts out empty
	if plays, err := sp.recent(ctx, keep); err != nil {
		log.Printf("couldn't fetch recent plays: %v", err)
	} else {
		j.pl.seed(plays)
	}
	j.run(ctx)
}

func need(key string) string {
	v := os.Getenv(key)
	if v == "" {
		log.Fatalf("%s isn't set, see .env.example", key)
	}
	return v
}
