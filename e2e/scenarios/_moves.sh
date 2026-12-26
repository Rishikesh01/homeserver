# Sourced by the scenarios that move the apps (after _remote.sh): what they start from, and what
# they ask about a move. The apps move together, every one but Pi-hole, between the homeserver and
# one other server (docs/moving-apps.md).

VAULT=vault.$APP_DOMAIN CLOUD=cloud.$APP_DOMAIN
# The containers of the apps that move: every app's but Pi-hole's.
APP_CONTAINERS="vaultwarden nextcloud-app nextcloud-db nextcloud-redis stirling-pdf it-tools imagetools"

# runs_on MACHINE CONTAINER…: those containers run on that machine (e2e-home, e2e-vps, e2e-vps2).
runs_on() {
  local m="$1" c; shift
  for c in "$@"; do [ "$(on "$m" docker inspect -f '{{.State.Running}}' "$c" 2>/dev/null)" = true ] || return 1; done
}
# apps_run_on MACHINE: the apps run there, and on neither of the other two machines.
apps_run_on() {
  local m c
  # shellcheck disable=SC2086
  runs_on "$1" $APP_CONTAINERS || return 1
  for m in e2e-home e2e-vps e2e-vps2; do
    [ "$m" = "$1" ] && continue
    for c in $APP_CONTAINERS; do runs_on "$m" "$c" && return 1; done
  done
  return 0
}
# what_runs: every machine's containers, for a check that failed.
what_runs() { local m; for m in e2e-home e2e-vps e2e-vps2; do echo "$m: $(on $m docker ps --format '{{.Names}}' 2>&1 | sort | tr '\n' ' ')"; done; }
# are_on MACHINE WHAT: a check that the apps run there and nowhere else.
are_on() { if apps_run_on "$1"; then ok "$2"; else fail "$2" "$(hsctl apps where 2>&1; what_runs)"; fi; }

# place_of MACHINE: what hsctl calls it.
place_of() { case "$1" in e2e-home) echo homeserver ;; e2e-vps) echo vps ;; e2e-vps2) echo mybox ;; esac; }
# on_record PLACE: `hsctl apps where` has every app that moves at that place, Pi-hole at home, and no warning.
on_record() {
  local out; out=$(hsctl apps where 2>&1) || return 1
  grep -q '!!' <<<"$out" && return 1
  [ "$(awk 'NR>1 && $1 == "pihole" {print $2}' <<<"$out")" = homeserver ] || return 1
  [ -z "$(awk -v p="$1" 'NR>1 && NF && $1 != "pihole" && $2 != p' <<<"$out")" ]
}
# recorded PLACE WHAT: the check.
recorded() { if on_record "$1"; then ok "$2"; else fail "$2" "$(hsctl apps where 2>&1)"; fi; }

# names_lead_to MACHINE: on the phone, every moved app's VPN name resolves to that machine's address
# on the VPN (the names are the ones `hsctl apps where` lists).
names_lead_to() {
  local addr names name; addr=$(vpn_address_of "$1"); [ -n "$addr" ] || return 1
  names=$(hsctl apps where | awk 'NR>1 && $1 != "pihole" && $3 ~ /^https:/ {sub("https://", "", $3); print $3}')
  grep -q "^$VAULT\$" <<<"$names" && grep -q "^$CLOUD\$" <<<"$names" || return 1
  for name in $names; do name_leads_to "$name" "$addr" || { echo "$name doesn't lead to $1 ($addr): $(probe e2e-phone dns "$name" 2>&1 | tr '\n' ' ')"; return 1; }; done
}

# nothing_on MACHINE: nothing of the apps is on that server: no container, volume or folder of an
# app, and no backup job. (What serves the control plane on the VPS is none of that.)
left_on() {
  on "$1" sh -c 'docker ps -a --format "{{.Names}}"; docker volume ls -q; ls /home/ubuntu/homeserver-apps 2>/dev/null; true' |
    grep -E '^(vaultwarden|nextcloud|stirling|it-tools|imagetools|homeserver-backup|backup$)' || true
}
nothing_on() { local left; left=$(left_on "$1"); if [ -z "$left" ]; then ok "$2"; else fail "$2" "$left"; fi; }

# ---- the backups -----------------------------------------------------------------------------
# server_backup MACHINE: that server's own backup of the apps, run now by hand instead of at
# 01:00 UTC. It succeeds only when the snapshot was saved and nothing went wrong.
server_backup() { on "$1" docker exec homeserver-backup sh /job/backup.sh once; }
# snapshots_of HOST: the ids of the snapshots that server took of the apps, oldest first, as
# `hsctl backup list` shows them (restic's table: id, date, time, host, tags, …).
snapshots_of() { hsctl backup list | awk -v h="$1" '$1 ~ /^[0-9a-f]{8}$/ && $4 == h && $5 ~ /(^|,)apps(,|$)/ {print $1}'; }
# keys_of HOST: how many keys that server holds for the backup repository, counted with restic on
# the homeserver (hsctl has no command that lists them).
keys_of() {
  h sh -c 'set -a; . ./.backup-env; restic -r "$(sed -n "s/^RESTIC_REPO=//p" backup.conf)" -p .restic-password --no-lock key list' |
    awk -v h="$1" '$2 == "hsctl-apps" && $3 == h' | wc -l
}

# ---- what the move scenarios start from --------------------------------------------------------
# servers_ready: mybox registered and letting hsctl in, a Cloudflare token for other servers stored.
servers_ready() {
  secrets
  prints '^mybox ' hsctl server list || check "hsctl server add mybox" hsctl server add mybox ubuntu@$VPS2_IP
  authorize e2e-vps2
  prints 'tokens stored:.*cloudflare-servers' hsctl controlplane status ||
    says "a Cloudflare token for other servers is stored" "Stored the cloudflare-servers token" eval 'printf "%s\n" "$CF_SERVERS_TOKEN" | hi hsctl infra token cloudflare-servers --file -'
  says "hsctl server check mybox" "mybox can run the apps" hsctl server check mybox
}
# start_at_home: remote access set up, the phone on the VPN, and every app at home.
start_at_home() {
  remote_access_setup
  phone_join
  recorded homeserver "every app is on record at home"
  are_on e2e-home "and runs there"
}

# killed_at NAME LINE MOVE-ARGS…: a move that is killed (kill -9) once its output has LINE, together
# with the restic it started, as a power cut would: nothing of it is left running. Its output is in
# _run/logs/<scenario>/NAME.log.
killed_at() {
  local name="$1" line="$2"; shift 2
  mkdir -p "$LOGS/$SCENARIO"; : > "$LOGS/$SCENARIO/$name.log"
  ( for _ in $(seq 1 3000); do grep -q -- "$line" "$LOGS/$SCENARIO/$name.log" && break; sleep 0.2; done
    docker exec e2e-home sh -c "pkill -KILL -f 'hsctl apps move'; pkill -KILL -x restic; true" ) &
  if hsctl apps move "$@" >> "$LOGS/$SCENARIO/$name.log" 2>&1; then wait; fail "the move is killed" "$(log_of "$name" | tail -5)"; fi
  wait
  grep -q -- "$line" "$LOGS/$SCENARIO/$name.log" || fail "the move got as far as: $line" "$(log_of "$name" | tail -20)"
}
