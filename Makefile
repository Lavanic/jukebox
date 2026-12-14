# jukebox, what's playing on my spotify, served to ohrt.dev
#
# `make deploy` needs DEPLOY_HOST set, either in the env or inline:
#   make deploy DEPLOY_HOST=root@203.0.113.7

BINARY  := jukebox
# GOARCH=arm64 for a raspberry pi target
GOARCH  ?= amd64

.PHONY: build run auth test deploy clean

build:
	go build -o $(BINARY) .

# the binary only reads its environment, so anything that runs it
# loads .env first
run: build
	set -a && . ./.env && set +a && ./$(BINARY)

# one-off: opens a login link, prints the refresh token for .env
auth: build
	set -a && . ./.env && set +a && ./$(BINARY) auth

test:
	go test -race ./...

# cross-compile for the server and ship binary + .env + systemd unit.
# no cgo anywhere, so the binary is static and runs on any linux.
# expects root ssh. idempotent, rerun after any change.
# notes: the binary lands via .new + mv because overwriting a running
# executable in place fails with ETXTBSY, .env gets chmod 600 so the
# client secret doesn't sit world-readable, and state.json is left
# alone so a deploy doesn't wipe the recent plays.
# the caddy block in caddy/Caddyfile is a one-time manual paste
deploy:
	@test -n "$(DEPLOY_HOST)" || (echo "set DEPLOY_HOST=user@host" && exit 1)
	CGO_ENABLED=0 GOOS=linux GOARCH=$(GOARCH) go build -trimpath -ldflags='-s -w' -o dist/$(BINARY) .
	ssh $(DEPLOY_HOST) 'id -u jukebox >/dev/null 2>&1 || useradd -r -s /usr/sbin/nologin jukebox; mkdir -p /opt/jukebox'
	scp dist/$(BINARY) $(DEPLOY_HOST):/usr/local/bin/$(BINARY).new
	scp .env $(DEPLOY_HOST):/opt/jukebox/.env
	scp systemd/jukebox.service $(DEPLOY_HOST):/etc/systemd/system/
	ssh $(DEPLOY_HOST) 'mv /usr/local/bin/$(BINARY).new /usr/local/bin/$(BINARY) && chown -R jukebox:jukebox /opt/jukebox && chmod 700 /opt/jukebox && chmod 600 /opt/jukebox/.env && systemctl daemon-reload && systemctl enable jukebox && systemctl restart jukebox'

clean:
	rm -rf $(BINARY) dist
