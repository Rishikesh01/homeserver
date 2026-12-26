#!/bin/sh
# Written by hsctl (hsctl apps move); replaced whenever the apps are moved here again.
#
# The backup of the apps that run on this server, taken by this server itself, so that it is
# taken also while the homeserver is switched off. It goes into the same restic repository the
# homeserver backs up to, in the layout the homeserver's own snapshots have: hsctl restores the
# apps from it like from any other snapshot.
#
#   backup.sh loop    every night at BACKUP_AT (seconds after midnight, UTC): what the container runs
#   backup.sh once    one backup, now. Exit 0 only if the snapshot was saved and nothing went wrong.
#                     With BACKUP_KEEP empty, old snapshots are left alone (a move does that)
#   backup.sh check   can this server open the repository?
#   backup.sh wait    returns once no backup is running here (hsctl asks before it replaces the job)
#
# The databases are copied the way the homeserver copies them: Nextcloud's is dumped with pg_dump,
# and Vaultwarden is stopped for the second it takes to copy its SQLite files.
set -u
set -f
STAGING=/job/backups/staging
VOLS=/var/lib/docker/volumes
LOCK=/tmp/backup.lock
# Left by a run that stopped Vaultwarden and was cut off before it started it again.
STOPPED=$STAGING/.vaultwarden-stopped

say() { echo "$(date -u +%Y-%m-%dT%H:%M:%SZ) $*"; }

notify() {
	[ -n "${NOTIFY_URL:-}" ] || return 0
	wget -q -O /dev/null --header "Title: Homeserver backup FAILED on $BACKUP_HOST" --post-data "$1" "$NOTIFY_URL" ||
		say "couldn't send the failure notification"
}

# restic, in a container of its own, with the repository's settings and nothing else of this one.
restic() {
	pass=""
	for name in $BACKUP_PASS; do pass="$pass -e $name"; done
	# shellcheck disable=SC2086
	docker run --rm $pass -v homeserver-backup-cache:/root/.cache/restic "$@"
}

check() {
	# (Without a lock of its own: the nightly prune here holds the repository for itself meanwhile.)
	restic "$RESTIC_IMAGE" cat config --no-lock >/dev/null
}

# running reports whether a backup is under way here: the lock is there, and whoever made it lives.
running() {
	[ -d "$LOCK" ] || return 1
	holder=$(cat "$LOCK/pid" 2>/dev/null)
	if [ -z "$holder" ]; then
		# Just made, its owner not written in yet: looked at once more.
		sleep 1
		holder=$(cat "$LOCK/pid" 2>/dev/null)
	fi
	[ -n "$holder" ] && kill -0 "$holder" 2>/dev/null
}

idle() {
	waited=0
	while running; do
		[ "$waited" -gt 0 ] || say "a backup is running here: waiting for it to finish"
		waited=$((waited + 5))
		if [ "$waited" -gt 7200 ]; then
			say "FAILED: a backup has been running here for two hours"
			return 1
		fi
		sleep 5
	done
}

once() {
	waited=0
	until mkdir "$LOCK" 2>/dev/null; do
		# A run that was killed left its lock: the process that made it is gone.
		holder=$(cat "$LOCK/pid" 2>/dev/null)
		if [ -n "$holder" ] && ! kill -0 "$holder" 2>/dev/null; then
			# (Moved aside first: of two that wait, only one takes it away.)
			mv "$LOCK" "$LOCK.$$" 2>/dev/null && rm -rf "$LOCK.$$"
			continue
		fi
		[ "$waited" -gt 0 ] || say "another backup is running here: waiting for it"
		waited=$((waited + 5))
		if [ "$waited" -gt 7200 ]; then
			say "FAILED: another backup has been running here for two hours"
			notify "The backup of the apps on $BACKUP_HOST didn't run: another one has been running there for two hours."
			return 1
		fi
		sleep 5
	done
	echo $$ >"$LOCK/pid"
	trap 'rm -rf "$LOCK"' EXIT
	# A run that was cut off (a reboot, the power) left its lock in the repository, and nothing else
	# takes it away. Only locks nobody has renewed for half an hour go: never one in use.
	restic "$RESTIC_IMAGE" unlock >/dev/null 2>&1
	problems=""
	mkdir -p "$STAGING"
	if [ -e "$STOPPED" ]; then
		say "an earlier run was cut off with Vaultwarden stopped: starting it"
		docker start vaultwarden >/dev/null && rm -f "$STOPPED"
	fi

	# The apps' volumes, mounted for restic where Docker keeps them on the homeserver.
	mounts=""
	if ! volumes=$(docker volume ls -q); then
		say "FAILED: Docker doesn't list its volumes"
		notify "The backup of the apps on $BACKUP_HOST didn't run: Docker there doesn't list its volumes."
		return 1
	fi
	for v in $volumes; do
		case " ${BACKUP_SKIP:-} " in *" $v "*) continue ;; esac
		for app in $BACKUP_APPS; do
			case "$v" in "$app"_*) mounts="$mounts -v $v:$VOLS/$v/_data:ro" ;; esac
		done
	done
	# (None: the apps that run here keep no data. The snapshot is still taken, of nothing but that.)
	targets="$STAGING"
	[ -z "$mounts" ] || targets="$VOLS $STAGING"

	# Nextcloud's database: a dump, taken while it runs. Stopped, its volume is at rest and is the copy.
	rm -f "$STAGING/nextcloud-db.sql" "$STAGING/nextcloud-db.sql.tmp"
	if [ "$(docker inspect -f '{{.State.Status}}' nextcloud-db 2>/dev/null)" = running ]; then
		if docker exec nextcloud-db pg_dump -U "$NC_USER" "$NC_DB" >"$STAGING/nextcloud-db.sql.tmp" &&
			tail -c 512 "$STAGING/nextcloud-db.sql.tmp" | grep -q -- "-- PostgreSQL database dump complete"; then
			mv "$STAGING/nextcloud-db.sql.tmp" "$STAGING/nextcloud-db.sql"
		else
			rm -f "$STAGING/nextcloud-db.sql.tmp"
			problems="$problems Nextcloud's database couldn't be dumped: this snapshot has only its raw volume."
		fi
	fi

	# Vaultwarden's database: copied while Vaultwarden is stopped for a moment. The live files are
	# then left out of the volume's backup.
	exclude=""
	rm -rf "$STAGING/vaultwarden"
	if docker volume inspect vaultwarden_vw-data >/dev/null 2>&1; then
		was=$(docker inspect -f '{{.State.Status}}' vaultwarden 2>/dev/null)
		live=""
		if [ "$was" = running ]; then
			# The mark says who stopped it: a run that is cut off here leaves it for the next to start.
			touch "$STOPPED"
			if ! docker stop vaultwarden >/dev/null; then
				live=1
				rm -f "$STOPPED"
				problems="$problems Vaultwarden couldn't be stopped for the copy of its database: this snapshot has it as copied while it ran."
			fi
		fi
		mkdir -p "$STAGING/vaultwarden"
		if [ -n "$live" ]; then
			rm -rf "$STAGING/vaultwarden"
		elif docker run --rm --network none --entrypoint sh -v vaultwarden_vw-data:/src:ro -v homeserver-backup-staging:/dst \
			"$BACKUP_IMAGE" -c 'cp -p /src/db.sqlite3* /dst/vaultwarden/ && [ -f /dst/vaultwarden/db.sqlite3 ]'; then
			exclude="--exclude $VOLS/vaultwarden_vw-data/_data/db.sqlite3*"
		else
			rm -rf "$STAGING/vaultwarden"
			[ "$was" = running ] && problems="$problems Vaultwarden's database couldn't be copied while it was stopped: this snapshot has it as copied while it ran."
		fi
		if [ "$was" = running ] && [ -z "$live" ]; then
			if docker start vaultwarden >/dev/null; then
				rm -f "$STOPPED"
			else
				problems="$problems Vaultwarden was stopped for the copy of its database and could NOT be started again: docker start vaultwarden."
			fi
		fi
	fi

	say "backing up: $BACKUP_APPS"
	# shellcheck disable=SC2086
	# A snapshot whose databases weren't copied safely says so on itself: the homeserver reads it.
	marked=""
	[ -z "$problems" ] || marked="--tag problems"
	restic -v homeserver-backup-staging:$STAGING:ro $mounts "$RESTIC_IMAGE" backup ${BACKUP_RETRY:-} \
		--host "$BACKUP_HOST" --tag apps $marked $exclude $targets
	rc=$?
	if [ "$rc" = 3 ]; then
		problems="$problems restic couldn't read some files: the snapshot is incomplete."
		[ -n "$marked" ] || restic "$RESTIC_IMAGE" tag ${BACKUP_RETRY:-} --host "$BACKUP_HOST" --tag apps --add problems latest >/dev/null ||
			problems="$problems (And the snapshot couldn't be marked as one with problems.)"
	elif [ "$rc" != 0 ]; then
		say "FAILED: restic saved no snapshot.$problems"
		notify "The backup of the apps on $BACKUP_HOST failed: restic saved no snapshot (docker logs homeserver-backup there).$problems"
		return 1
	fi
	if [ -n "${BACKUP_KEEP:-}" ] && [ -z "$problems" ]; then
		# shellcheck disable=SC2086
		restic "$RESTIC_IMAGE" forget ${BACKUP_RETRY:-} --tag apps --prune $BACKUP_KEEP ||
			problems="$problems Old snapshots couldn't be pruned."
	fi
	if [ -n "$problems" ]; then
		say "the snapshot was saved, but with problems:$problems"
		notify "The backup of the apps on $BACKUP_HOST was saved, but with problems:$problems"
		return 1
	fi
	say "done"
}

loop() {
	rm -rf "$LOCK"
	if [ -e "$STOPPED" ]; then
		say "an earlier run was cut off with Vaultwarden stopped: starting it"
		docker start vaultwarden >/dev/null && rm -f "$STOPPED"
	fi
	trap 'exit 0' TERM INT
	say "backing up $BACKUP_APPS every night, $((BACKUP_AT / 3600)):$(printf %02d $((BACKUP_AT % 3600 / 60))) UTC"
	while :; do
		now=$(date +%s)
		next=$((now - now % 86400 + BACKUP_AT))
		[ "$next" -gt "$now" ] || next=$((next + 86400))
		sleep $((next - now)) &
		wait $!
		# The apps are being moved: the night's run waits for that. (A mark nobody took away
		# stops counting after six hours.)
		held=""
		while [ -e /job/moving ] && [ -z "$(find /job/moving -mmin +360)" ]; do
			[ -n "$held" ] || say "the apps are being moved: tonight's backup waits for that"
			held=1
			sleep 60 &
			wait $!
		done
		[ -e "$0" ] || exit 0
		sh "$0" once
	done
}

case "${1:-}" in
loop) loop ;;
once) once ;;
check) check ;;
wait) idle ;;
*) echo "usage: backup.sh loop|once|check|wait" >&2; exit 2 ;;
esac
