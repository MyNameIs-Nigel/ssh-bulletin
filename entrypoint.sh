#!/bin/sh
# Container entrypoint implementing the canonical fleet durability pattern
# (../ssh-arcadelobby/docs/06-fleet-data-durability.md): seed the SSH host key
# from the host's canonical copy if this volume has none, restore the SQLite
# file, then hand off to litestream, which replicates while ssh-bulletin runs as
# its child process. The binary needs zero code changes for any of this.
set -eu

DB_PATH="${BULLETIN_DB_PATH:-/var/lib/bulletin/bulletin.db}"
HOST_KEY_PATH="${BULLETIN_HOST_KEY_PATH:-/var/lib/bulletin/ssh_host_key}"
# Read-only bind mount of the host's canonical copy of this service's SSH host
# key (/srv/ssharcade/private/keys/bulletin on the box).
#
# This replaces an `mc cat` from S3, and with it the static AWS key that used
# to sit in this container's environment as MC_HOST_s3. mc has no support for
# the EC2 instance role, so using it meant a long-lived access key pair in the
# environment of all four services — the one credential in the fleet that could
# not be replaced by the role litestream already uses. The host key is now host
# state, provisioned and backed up exactly like the proxy key and the denylist.
HOST_KEY_SOURCE="${BULLETIN_HOST_KEY_SOURCE:-}"

# Production guard (§4.1, failure mode 1). The dev-mode fall-through below is a
# real convenience — local dev and CI must never need AWS credentials — but in
# production it is the most dangerous failure in the fleet: the game serves
# players normally while nothing replicates, and the loss stays silent until
# someone actually needs a restore. Setting BULLETIN_REQUIRE_REPLICATION=true turns
# that fall-through into a crash loop, which gets noticed in seconds instead.
if [ "${BULLETIN_REQUIRE_REPLICATION:-}" = "true" ] && [ -z "${LITESTREAM_REPLICA_URL:-}" ]; then
	echo "entrypoint: FATAL — BULLETIN_REQUIRE_REPLICATION=true but LITESTREAM_REPLICA_URL is unset; refusing to serve unreplicated" >&2
	exit 1
fi

# Seed the data volume from the host's copy when this volume has no key yet —
# a rebuilt host, or a volume recreated by a compose change. A normal boot
# skips this entirely, because the volume already holds the key.
#
# What is at stake here is identity, not data: with no key the app generates a
# fresh one, and every player who has ever connected gets their client's
# host-key-changed warning, which is indistinguishable from a MITM.
if [ -n "$HOST_KEY_SOURCE" ] && [ ! -f "$HOST_KEY_PATH" ]; then
	if [ -s "$HOST_KEY_SOURCE" ]; then
		echo "entrypoint: seeding host key from $HOST_KEY_SOURCE"
		# Write to a temp path and promote only once the copy is complete.
		# A partially written file at $HOST_KEY_PATH would still satisfy the
		# app's "does a key already exist" check and skip generation, which
		# crashes the server with "ssh: no key found".
		if ! cp "$HOST_KEY_SOURCE" "$HOST_KEY_PATH.tmp"; then
			rm -f "$HOST_KEY_PATH.tmp"
			echo "entrypoint: FATAL — $HOST_KEY_SOURCE is mounted but unreadable; refusing to start rather than serve under a different host key" >&2
			exit 1
		fi
		chmod 600 "$HOST_KEY_PATH.tmp"
		mv "$HOST_KEY_PATH.tmp" "$HOST_KEY_PATH"
	else
		# Deliberately not fatal: a genuine first-ever boot has no key
		# anywhere and the app generating one is the correct outcome. Loud,
		# because on any later boot it means the host mount is missing and
		# players are about to see a changed host key.
		echo "entrypoint: WARNING — $HOST_KEY_SOURCE is empty or absent; the app will generate a NEW host key and every returning player will see a host-key-changed warning" >&2
	fi
fi

# Staging images (Dockerfile target `staging`) ship without litestream. A
# replica URL handed to one of them is a misconfiguration — most likely a
# staging build pointed at production config — so refuse to start rather than
# fail later inside `litestream restore` or, worse, serve unreplicated.
if [ -n "${LITESTREAM_REPLICA_URL:-}" ] && ! command -v litestream >/dev/null 2>&1; then
	echo "entrypoint: FATAL — LITESTREAM_REPLICA_URL is set but this image has no litestream (staging build?); refusing to start" >&2
	exit 1
fi

# Dev mode: no replica configured, skip straight to the app with a loud log
# line. Local dev and CI must never require AWS/MinIO credentials.
if [ -z "${LITESTREAM_REPLICA_URL:-}" ]; then
	echo "entrypoint: LITESTREAM_REPLICA_URL not set — running WITHOUT replication (dev mode)"
	exec /app/ssh-bulletin
fi

# Upload cadence: the worst-case loss if the instance dies outright. A
# graceful stop (deploy, restart) always flushes first, whatever this says.
# Board posts. The operator chose daily replication for the bulletin:
# a crash (not a deploy) can lose up to a day of posts.
# Cost is driven by litestream's background timers, not by this; see
# etc/litestream.yml. The restore drills override this to 1s.
: "${LITESTREAM_SYNC_INTERVAL:=24h}"
export LITESTREAM_SYNC_INTERVAL
echo "entrypoint: litestream uploads every $LITESTREAM_SYNC_INTERVAL"

# -config defaults to /etc/litestream.yml, which resolves $BULLETIN_DB_PATH and
# $LITESTREAM_REPLICA_URL — the single source of truth for both this restore
# and the replicate call below, so they can never point at different places.
echo "entrypoint: restoring $DB_PATH from $LITESTREAM_REPLICA_URL if needed"
litestream restore -if-db-not-exists -if-replica-exists "$DB_PATH"

# There is deliberately no upload-the-host-key-back-to-S3 step any more, and no
# denylist fallback fetch. Both existed because the container was the only
# thing that could reach the bucket for small non-database files, and both
# needed write/read credentials inside the container to do it. Those files are
# host state now; the host backs them up with its own instance role (see
# ../ssh-arcadelobby/deploy/README.md), so this container authenticates to
# nothing except through litestream, which uses the instance role too.

exec litestream replicate -exec "/app/ssh-bulletin"
