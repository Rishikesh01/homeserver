#!/bin/bash
# Scenario: the app's name always leads to where the app runs, whichever way a move goes or stops
# (docs/moving-apps.md).
#
# From one server straight to another, with a login written on the first; a move killed before
# the app's name went anywhere; and a server that freezes in the middle of a move. After each, the
# vault is opened from the phone at its VPN name: it must lead to the copy that runs, with the
# data that copy has. It ends as it started: every app at home.
set -euo pipefail
. "$(dirname "$0")/../lib.sh"
. "$E2E/scenarios/_remote.sh"
SCENARIO=move-paths
secrets
thaw() {
  set +e
  docker unpause e2e-vps2 >/dev/null 2>&1
  on e2e-vps2 sh -c "pgrep sshd >/dev/null || /usr/sbin/sshd" >/dev/null 2>&1
  true
}
trap thaw EXIT

VAULT=vault.$APP_DOMAIN
RUNID=$(date +%s)
where() { hsctl apps where | grep "^$1 "; }
old_copy_gone() { says "the old copy of $1 is deleted" "Deleted" hsctl apps remove-old "$1" --confirm "$1"; }
home_runs() { [ "$(h docker inspect -f '{{.State.Running}}' "$1" 2>/dev/null)" = true ]; }
runs_on() { [ "$(on "$1" docker inspect -f '{{.State.Running}}' vaultwarden 2>/dev/null)" = true ]; }
# leads_to MACHINE: on the phone, the vault's name resolves to that machine's VPN address.
leads_to() { name_leads_to "$VAULT" "$(vpn_address_of "$1")"; }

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

step "1. from one server straight to another: mybox to the VPS, with a login written on mybox"
L1="Written on mybox $RUNID"
must to-mybox "hsctl apps move vaultwarden --to mybox" hsctl apps move vaultwarden --to mybox
has "what arrived was compared with the snapshot by checksum" "$(log_of to-mybox)" "hold the snapshot's data, file by file (SHA-256)"
eventually "the vault's name leads to mybox" 120 leads_to e2e-vps2
eventually "the phone opens the vault there" 120 data_vpn vault check
check "a login is written to it on mybox" data_vpn vault add "$L1" carol pretend-on-mybox
old_copy_gone vaultwarden
must to-vps "hsctl apps move vaultwarden --to vps" hsctl apps move vaultwarden --to vps
has "what arrived was compared with the snapshot by checksum" "$(log_of to-vps)" "hold the snapshot's data, file by file (SHA-256)"
eventually "the vault's name leads to the VPS" 120 leads_to e2e-vps
export EXTRA="$L1:carol:pretend-on-mybox"
eventually "the phone opens the vault there, with the login written on mybox" 120 data_vpn vault check
runs_on e2e-vps && ! runs_on e2e-vps2 && ok "it runs on the VPS, and is stopped on mybox" || fail "it runs on the VPS, and is stopped on mybox" "$(hsctl apps where)"
has "apps where: the vault on the VPS, its old copy on mybox" "$(where vaultwarden | tr -s ' ')" "vaultwarden vps https://$VAULT vps"
must backup-1 "hsctl backup run fetches it from the VPS" hsctl backup run
old_copy_gone vaultwarden
must home-1 "and home" hsctl apps move vaultwarden --to homeserver
eventually "the vault's name leads home" 120 leads_to e2e-home
check "with the login written on mybox" eval 'ONLY=vault data_lan check'
eventually "from the phone too" 120 data_vpn vault check
old_copy_gone vaultwarden

step "2. a move killed before the app's name went anywhere: the app runs at home, its name leads home"
: > "$LOGS/$SCENARIO/killed-early.log"
( for _ in $(seq 1 1500); do grep -q "^== vaultwarden on mybox" "$LOGS/$SCENARIO/killed-early.log" && break; sleep 0.2; done
  docker exec e2e-home pkill -KILL -f 'hsctl apps move' ) &
if hsctl apps move vaultwarden --to mybox >> "$LOGS/$SCENARIO/killed-early.log" 2>&1; then fail "the move is killed" "$(log_of killed-early | tail -5)"; fi
wait
ok "the move is killed (kill -9) while the data is put on mybox"
has "apps where says a move was cut off before the app ran there" "$(hsctl apps where)" "before the app ran there"
must up-1 "hsctl up" hsctl up
home_runs vaultwarden && ok "the vault runs at home" || fail "the vault runs at home" "$(h docker ps -a --format '{{.Names}} {{.Status}}')"
eventually "the vault's name leads home" 60 leads_to e2e-home
eventually "the phone opens the vault" 120 data_vpn vault check
must backup-2 "hsctl backup run passes" hsctl backup run
must again-1 "the same move again goes through, unasked" hsctl apps move vaultwarden --to mybox
has "it clears what the killed move left" "$(log_of again-1)" "clearing what an interrupted move left there"
eventually "the vault's name leads to mybox" 120 leads_to e2e-vps2
eventually "the phone opens the vault there" 120 data_vpn vault check
must home-2 "and home" hsctl apps move vaultwarden --to homeserver
eventually "the vault's name leads home" 120 leads_to e2e-home
old_copy_gone vaultwarden

step "3. mybox freezes in the middle of a move: the move gives up by itself, the app runs at home, its name leads home"
: > "$LOGS/$SCENARIO/frozen.log"
( for _ in $(seq 1 1500); do grep -q "^== vaultwarden on mybox" "$LOGS/$SCENARIO/frozen.log" && break; sleep 0.2; done
  docker pause e2e-vps2 >/dev/null ) &
s=$(date +%s)
if timeout 600 docker exec -w /repo e2e-home hsctl apps move vaultwarden --to mybox >> "$LOGS/$SCENARIO/frozen.log" 2>&1; then fail "the move fails" "$(log_of frozen | tail -5)"; fi
took=$(( $(date +%s) - s ))
wait
[ "$took" -lt 590 ] && ok "the move gives up by itself (after ${took}s), instead of waiting for ever" || fail "the move gives up by itself" "$(log_of frozen | tail -20)"
has "it says the app runs at home again" "$(log_of frozen)" "vaultwarden is running on this server again, as before"
home_runs vaultwarden && ok "the vault runs at home" || fail "the vault runs at home" "$(h docker ps -a --format '{{.Names}} {{.Status}}')"
eventually "the vault's name leads home" 60 leads_to e2e-home
eventually "the phone opens the vault" 120 data_vpn vault check
docker unpause e2e-vps2 >/dev/null
eventually "mybox answers again" 120 hsctl server check mybox
must backup-3 "hsctl backup run passes" hsctl backup run
must again-2 "the same move again goes through" hsctl apps move vaultwarden --to mybox
eventually "the vault's name leads to mybox" 120 leads_to e2e-vps2
eventually "the phone opens the vault there" 120 data_vpn vault check
must home-3 "and home" hsctl apps move vaultwarden --to homeserver
old_copy_gone vaultwarden

step "as it started: every app at home, nothing kept elsewhere"
out=$(hsctl apps where)
[ -z "$(awk 'NR>1 && ($2 != "homeserver" || $0 ~ /mybox|vps/)' <<<"$out")" ] && ok "apps where: everything at home, no old copy anywhere" || fail "apps where: everything at home, no old copy anywhere" "$out"
check "the data on the LAN" data_lan check
eventually "the vault's name leads home" 120 leads_to e2e-home
eventually "and at the VPN names, from the phone" 120 data_vpn vault,cloud check
