#!/bin/bash
# Scenario: what a move must not cost when it goes wrong in a way it can't undo itself
# (docs/moving-apps.md, "When the other server is gone" and "When a move is cut off").
#
# Each step writes a login to the vault where only one copy of the app holds it, then does what
# an operator would do next, and checks that the login is still there: a copy hsctl has no record
# of on a server that came back, a move killed after the app's name went to its new place, an app
# that runs at home while it is recorded on a server, and a move by an older snapshot while the
# app is still written to (that one is in a snapshot the move takes; the retention policy decides
# how long it is kept). It ends as it started: every app at home.
set -euo pipefail
. "$(dirname "$0")/../lib.sh"
. "$E2E/scenarios/_remote.sh"
SCENARIO=move-safety
secrets
# Whatever happens, mybox is left with its sshd.
thaw() {
  set +e
  on e2e-vps2 sh -c "pgrep sshd >/dev/null || /usr/sbin/sshd" >/dev/null 2>&1
  true
}
trap thaw EXIT

VAULT=vault.$APP_DOMAIN
RUNID=$(date +%s)   # a rig that was used before holds the logins of earlier runs: these are this run's
where() { hsctl apps where | grep "^$1 "; }
old_copy_gone() { says "the old copy of $1 is deleted" "Deleted" hsctl apps remove-old "$1" --confirm "$1"; }
# mybox_vault CMD…: the vault on mybox asked on mybox itself, at the loopback port a moved app
# keeps: it shows what that copy holds whatever the app's name leads to.
mybox_vault() {
  docker exec -e VW_PASS="$VW_PASS" -e ONLY=vault -e EXTRA="${EXTRA:-}" -e ABSENT="${ABSENT:-}" \
    -e VW_URL="http://127.0.0.1:8443" e2e-vps2 /e2e-bin/probe data "$@"
}
# home_vault CMD…: the vault at home asked in its own container, whatever its name leads to.
home_vault() {
  local ip; ip=$(h docker inspect -f '{{range .NetworkSettings.Networks}}{{.IPAddress}}{{end}}' vaultwarden)
  docker exec -e VW_PASS="$VW_PASS" -e ONLY=vault -e EXTRA="${EXTRA:-}" -e ABSENT="${ABSENT:-}" \
    -e VW_URL="http://$ip:80" e2e-home /e2e-bin/probe data "$@"
}
home_runs() { [ "$(h docker inspect -f '{{.State.Running}}' "$1" 2>/dev/null)" = true ]; }
newest_snapshot() { hsctl backup list | awk '$1 ~ /^[0-9a-f]{8}$/ {id=$1} END {print id}'; }

step "what it starts from: remote access, the phone on the VPN, every app at home, mybox registered"
remote_access_setup
phone_join
[ -z "$(hsctl apps where | awk 'NR>1 && $2 != "homeserver"')" ] || fail "every app runs at home" "$(hsctl apps where)"
ok "every app runs at home"
prints '^mybox ' hsctl server list || check "mybox is registered" hsctl server add mybox ubuntu@$VPS2_IP
authorize e2e-vps2
prints 'tokens stored:.*cloudflare-servers' hsctl controlplane status ||
  says "a Cloudflare token for other servers is stored" "Stored the cloudflare-servers token" eval 'printf "%s\n" "$CF_SERVERS_TOKEN" | hi hsctl infra token cloudflare-servers --file -'
says "mybox can run an app" "mybox can run an app" hsctl server check mybox

step "1. a copy on a server that came back: brought home without it (--source-gone), the app's copy there is not cleared unasked"
L1="Only on mybox $RUNID"
must vault-to-mybox "hsctl apps move vaultwarden --to mybox" hsctl apps move vaultwarden --to mybox
eventually "the phone opens the vault on mybox" 120 data_vpn vault check
must backup-1 "hsctl backup run" hsctl backup run
check "a login is added on mybox, after the last backup" data_vpn vault add "$L1" carol pretend-only-on-mybox
on e2e-vps2 pkill sshd
must vault-source-gone "mybox stops answering; the vault comes home without it: --source-gone --latest" hsctl apps move vaultwarden --to homeserver --source-gone --latest
check "the vault at home is as the last backup had it: without that login" eval 'ONLY=vault ABSENT="$L1" data_lan check'
on e2e-vps2 /usr/sbin/sshd
eventually "mybox answers again" 120 hsctl server check mybox
check "the copy on mybox still holds the login, and nothing else does" eval 'EXTRA="$L1:carol:pretend-only-on-mybox" mybox_vault check'
refused "a move back to mybox doesn't clear that copy unasked" "hsctl has no record of that copy" hsctl apps move vaultwarden --to mybox
check "the copy on mybox is untouched" eval 'EXTRA="$L1:carol:pretend-only-on-mybox" mybox_vault check'
check "the vault still runs at home" eval 'ONLY=vault data_lan check'
must vault-confirmed "typed by name (--confirm vaultwarden), the move goes through" hsctl apps move vaultwarden --to mybox --confirm vaultwarden
eventually "the phone opens the vault on mybox" 120 data_vpn vault check
must vault-home-1 "and back home" hsctl apps move vaultwarden --to homeserver
old_copy_gone vaultwarden

step "2. a move that is killed after the app's name went to mybox is finished, not started over"
L2="Written after the kill $RUNID"
: > "$LOGS/$SCENARIO/vault-killed.log"
( for _ in $(seq 1 1500); do grep -q "^== vaultwarden's name follows it" "$LOGS/$SCENARIO/vault-killed.log" && break; sleep 0.2; done
  docker exec e2e-home pkill -KILL -f 'hsctl apps move' ) &
if hsctl apps move vaultwarden --to mybox >> "$LOGS/$SCENARIO/vault-killed.log" 2>&1; then fail "the move is killed" "$(log_of vault-killed | tail -5)"; fi
wait
ok "the move is killed (kill -9) as the app's name is pointed at mybox"
has "apps where says a move was cut off after the app was started there" "$(hsctl apps where)" "was cut off after the app was started there"
says "the vault runs on mybox" true on e2e-vps2 docker inspect -f '{{.State.Running}}' vaultwarden
check "a login is written to it there" mybox_vault add "$L2" dave pretend-after-the-kill
must up-after-kill "hsctl up" hsctl up
if home_runs vaultwarden; then fail "hsctl up doesn't start the copy at home beside it" "$(h docker ps --format '{{.Names}}')"; fi
ok "hsctl up doesn't start the copy at home beside it"
if logged backup-unfinished hsctl backup run; then fail "the backup doesn't pass while the move is unfinished" "$(log_of backup-unfinished | tail -5)"; fi
has "the backup says the move was broken off" "$(log_of backup-unfinished)" "was broken off"
check "the login on mybox is untouched by it" eval 'EXTRA="$L2:dave:pretend-after-the-kill" mybox_vault check'
must vault-finish "the same move again" hsctl apps move vaultwarden --to mybox
has "it finishes the move" "$(log_of vault-finish)" "finishing the move of vaultwarden to mybox"
lacks "and clears nothing on mybox" "$(log_of vault-finish)" "clearing what an interrupted move left"
export EXTRA="$L2:dave:pretend-after-the-kill"
eventually "the phone opens the vault on mybox, the login written after the kill included" 120 data_vpn vault check
has "apps where: the vault on mybox, its old copy at home" "$(where vaultwarden | tr -s ' ')" "vaultwarden mybox https://$VAULT mybox"
must backup-2 "hsctl backup run passes again" hsctl backup run
has "and fetches the vault from mybox" "$(log_of backup-2)" "fetched vaultwarden_vw-data from mybox"

step "3. the app also runs at home while it is recorded on mybox: the backup doesn't replace its data under it"
h sh -c 'cd vaultwarden && docker compose up -d' >/dev/null 2>&1
home_runs vaultwarden || fail "the vault is started at home by hand" "$(h docker ps -a --format '{{.Names}} {{.Status}}')"
ok "the vault is started at home by hand"
if logged backup-runs-here hsctl backup run; then fail "the backup doesn't pass" "$(log_of backup-runs-here | tail -5)"; fi
has "the backup says the app runs here too, and replaces nothing" "$(log_of backup-runs-here)" "runs on this server too"
home_runs vaultwarden || fail "the vault at home was left running" ""
ok "the vault at home was left running, with its data"
h sh -c 'cd vaultwarden && docker compose down' >/dev/null 2>&1
must backup-3 "stopped at home again, hsctl backup run passes" hsctl backup run
must vault-home-2 "the vault comes home" hsctl apps move vaultwarden --to homeserver
check "with the login written after the kill" eval 'ONLY=vault data_lan check'
old_copy_gone vaultwarden

step "4. moved as an older snapshot has it: what is written at home while the move runs is backed up before the copy at home is replaced"
L4="Written during the move $RUNID"
first=$(cat "$RUN/first-snapshot")
: > "$LOGS/$SCENARIO/vault-snapshot.log"
( for _ in $(seq 1 1500); do grep -q '^== vaultwarden on mybox' "$LOGS/$SCENARIO/vault-snapshot.log" && break; sleep 0.2; done
  ONLY=vault data_lan add "$L4" erin pretend-during-the-move && echo "written at home" ) > "$LOGS/$SCENARIO/vault-snapshot-write.log" 2>&1 &
if ! hsctl apps move vaultwarden --to mybox --snapshot "$first" >> "$LOGS/$SCENARIO/vault-snapshot.log" 2>&1; then fail "hsctl apps move vaultwarden --to mybox --snapshot $first" "$(log_of vault-snapshot | grep -v '^ \|^$')"; fi
wait
ok "the vault moves to mybox as snapshot $first has it"
has "a login was written at home while it moved" "$(log_of vault-snapshot-write)" "written at home"
has "the move backs up the copy it leaves at home, at rest" "$(log_of vault-snapshot)" "a backup of the copy vaultwarden leaves on this server"
atrest=$(newest_snapshot)
[ -n "$atrest" ] && ok "that backup is snapshot $atrest" || fail "that backup is the newest snapshot" "$(hsctl backup list | tail -20)"
must vault-home-3 "the vault comes home as snapshot $atrest has it" hsctl apps move vaultwarden --to homeserver --snapshot "$atrest"
export EXTRA="$L2:dave:pretend-after-the-kill,$L4:erin:pretend-during-the-move"
check "the login written during the move is there" eval 'ONLY=vault data_lan check'
old_copy_gone vaultwarden

# killed_at NAME LINE MOVE-ARGS…: a move that is killed (kill -9) once its output has LINE.
killed_at() {
  local name="$1" line="$2"; shift 2
  : > "$LOGS/$SCENARIO/$name.log"
  ( for _ in $(seq 1 1500); do grep -q -- "$line" "$LOGS/$SCENARIO/$name.log" && break; sleep 0.2; done
    docker exec e2e-home pkill -KILL -f 'hsctl apps move' ) &
  if hsctl apps move "$@" >> "$LOGS/$SCENARIO/$name.log" 2>&1; then fail "the move is killed" "$(log_of "$name" | tail -5)"; fi
  wait
}
# mybox_wiped: nothing of the vault is on mybox any more, as after its owner cleared it by hand.
mybox_wiped() {
  on e2e-vps2 sh -c 'cd /home/ubuntu/homeserver-apps/vaultwarden 2>/dev/null && docker compose down -v >/dev/null 2>&1
    docker volume ls -q | grep "^vaultwarden_" | xargs -r docker volume rm >/dev/null 2>&1
    rm -rf /home/ubuntu/homeserver-apps/vaultwarden
    [ -z "$(docker ps -aq --filter name=vaultwarden)$(docker volume ls -q | grep "^vaultwarden_")" ]'
}
ALL="$L2:dave:pretend-after-the-kill,$L4:erin:pretend-during-the-move"

step "5. a killed move whose copy on mybox is gone starts over from the app at home"
killed_at vault-killed-5 "^== vaultwarden's name follows it" vaultwarden --to mybox
ok "the move is killed (kill -9) as the app's name is pointed at mybox"
check "mybox is cleared by hand: nothing of the vault is left on it" mybox_wiped
must vault-over "the same move again" hsctl apps move vaultwarden --to mybox
has "it says the copy is gone and starts over" "$(log_of vault-over)" "is no longer there: the move starts over"
export EXTRA="$ALL"
eventually "the phone opens the vault on mybox, with every login" 120 data_vpn vault check
has "apps where: the vault on mybox, its old copy at home" "$(where vaultwarden | tr -s ' ')" "vaultwarden mybox https://$VAULT mybox"

step "6. a move home that is killed after the app's name went home: the copy at home is no old copy to delete"
L6="Written at home after the kill $RUNID"
killed_at vault-killed-6 "^== vaultwarden's name follows it" vaultwarden --to homeserver
ok "the move home is killed (kill -9) as the app's name is pointed home"
home_runs vaultwarden && ok "the vault runs at home" || fail "the vault runs at home" "$(h docker ps -a --format '{{.Names}} {{.Status}}')"
# (Killed while its name was being pointed home, the vault answers at neither its LAN address nor
# its VPN name until the move is finished: it is asked in its own container.)
check "a login is written to it there" home_vault add "$L6" frank pretend-at-home-after-the-kill
refused "apps remove-old doesn't delete the copy at home, which is on record as the old copy" "may be the one in use" hsctl apps remove-old vaultwarden --confirm vaultwarden
home_runs vaultwarden && ok "the vault still runs at home" || fail "the vault still runs at home" "$(h docker ps -a --format '{{.Names}} {{.Status}}')"
ALL="$ALL,$L6:frank:pretend-at-home-after-the-kill"
export EXTRA="$ALL"
check "with the login written after the kill" home_vault check
must down-6 "hsctl down" hsctl down
if home_runs vaultwarden; then fail "hsctl down stops the vault too, though it is recorded on mybox" "$(h docker ps --format '{{.Names}}')"; fi
ok "hsctl down stops the vault too, though it is recorded on mybox"
must up-6 "hsctl up" hsctl up
must vault-finish-6 "the same move again finishes it" hsctl apps move vaultwarden --to homeserver
check "the login written after the kill is there" eval 'ONLY=vault data_lan check'
eventually "the phone opens the vault at home" 120 data_vpn vault check
old_copy_gone vaultwarden

step "7. a killed move to a server that is gone for good is given up: the app runs at home again, under its name"
killed_at vault-killed-7 "^== vaultwarden's name follows it" vaultwarden --to mybox
ok "the move is killed (kill -9) as the app's name is pointed at mybox"
on e2e-vps2 pkill sshd
refused "moving it to where it is on record asks first" "Give up the move" hsctl apps move vaultwarden --to homeserver
must vault-given-up "typed by name, the move is given up with mybox out of reach" hsctl apps move vaultwarden --to homeserver --confirm vaultwarden
has "it says the copy on mybox could not be reached" "$(log_of vault-given-up)" "could not be reached"
home_runs vaultwarden && ok "the vault runs at home" || fail "the vault runs at home" "$(h docker ps -a --format '{{.Names}} {{.Status}}')"
check "with every login" eval 'ONLY=vault data_lan check'
eventually "the phone opens the vault at home, under its name" 120 data_vpn vault check
lacks "apps where has no unfinished move" "$(hsctl apps where)" "cut off"
must backup-7 "hsctl backup run passes" hsctl backup run
on e2e-vps2 /usr/sbin/sshd
eventually "mybox answers again" 120 hsctl server check mybox
check "what the given-up move left on mybox is cleared by hand" mybox_wiped

step "as it started: every app at home, nothing kept elsewhere"
out=$(hsctl apps where)
[ -z "$(awk 'NR>1 && ($2 != "homeserver" || $0 ~ /mybox|vps/)' <<<"$out")" ] && ok "apps where: everything at home, no old copy anywhere" || fail "apps where: everything at home, no old copy anywhere" "$out"
check "the data on the LAN" data_lan check
eventually "and at the VPN names, from the phone" 120 data_vpn vault,cloud check
