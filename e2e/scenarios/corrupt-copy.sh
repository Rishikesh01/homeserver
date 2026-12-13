#!/bin/bash
# Scenario: a copy that arrives changed is never used (docs/moving-apps.md).
#
# mybox gets a disk that spoils what is put on it: a file of the app's volume arrives changed,
# then one doesn't arrive, then the vault's database arrives changed, in the volume and as the
# copy a move by snapshot lays over it. Each time the
# move must notice by checksum, undo itself and leave the app running at home with its data, its
# name leading home, and nothing of it on mybox. With the disk sound again the same move goes
# through. It ends as it started: every app at home.
set -euo pipefail
. "$(dirname "$0")/../lib.sh"
. "$E2E/scenarios/_remote.sh"
SCENARIO=corrupt-copy
secrets
# The disk is made sound again whatever happens: mybox's docker is the real one.
sound() {
  set +e
  on e2e-vps2 sh -c "rm -f /tmp/e2e-spoil; [ -e /usr/local/bin/docker.e2e-real ] && mv -f /usr/local/bin/docker.e2e-real /usr/local/bin/docker" >/dev/null 2>&1
  true
}
trap sound EXIT

VAULT=vault.$APP_DOMAIN
RUNID=$(date +%s)
mkdir -p "$LOGS/$SCENARIO"
where() { hsctl apps where | grep "^$1 "; }
old_copy_gone() { says "the old copy of $1 is deleted" "Deleted" hsctl apps remove-old "$1" --confirm "$1"; }
home_runs() { [ "$(h docker inspect -f '{{.State.Running}}' "$1" 2>/dev/null)" = true ]; }
leads_to() { name_leads_to "$VAULT" "$(vpn_address_of "$1")"; }
nothing_on_mybox() { [ -z "$(on e2e-vps2 docker ps -aq --filter name=vaultwarden)" ] && [ -z "$(on e2e-vps2 docker volume ls -q --filter name=vaultwarden)" ]; }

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
L1="Written at home $RUNID"
eventually "the phone opens the vault" 120 data_vpn vault check
check "a login is written to the vault at home" data_vpn vault add "$L1" dave pretend-at-home
export EXTRA="$L1:dave:pretend-at-home"

# mybox's docker, as hsctl calls it over SSH, becomes one that spoils what is unpacked into a
# volume, the way /tmp/e2e-spoil says. Everything else it passes on unchanged.
docker exec -i e2e-vps2 sh -c 'cat > /usr/local/bin/docker-spoiling && chmod 755 /usr/local/bin/docker-spoiling && { [ -e /usr/local/bin/docker.e2e-real ] || mv /usr/local/bin/docker /usr/local/bin/docker.e2e-real; } && mv /usr/local/bin/docker-spoiling /usr/local/bin/docker' <<'SPOIL'
#!/bin/sh
mode=$(cat /tmp/e2e-spoil 2>/dev/null)
pick="f=\$(find /data -type f ! -name 'db.sqlite3*' | sort | head -n 1) && test -n \"\$f\""
n=$#
while [ "$n" -gt 0 ]; do
  a=$1; shift; n=$((n - 1))
  case "$mode:$a" in
    changed:"find /data -mindepth 1 -delete && tar -C /data -xf -") a="$a && $pick && printf rot >> \"\$f\"" ;;
    missing:"find /data -mindepth 1 -delete && tar -C /data -xf -") a="$a && $pick && rm -f \"\$f\"" ;;
    database:"find /data -mindepth 1 -delete && tar -C /data -xf -") a="$a && test -f /data/db.sqlite3 && printf rot >> /data/db.sqlite3" ;;
    overlay:"tar -C /data -xf - && cd /data && chown"*) a="$a && printf rot >> /data/db.sqlite3" ;;
  esac
  set -- "$@" "$a"
done
exec /usr/local/bin/docker.e2e-real "$@"
SPOIL
on e2e-vps2 grep -q e2e-spoil /usr/local/bin/docker && ok "mybox's docker spoils what is put into a volume, when told to" || fail "mybox's docker is the spoiling one" "$(on e2e-vps2 ls -l /usr/local/bin)"
says "with nothing to spoil, mybox still passes its check" "mybox can run an app" hsctl server check mybox

# spoiled HOW WHAT SAYS [MOVE ARGS…]: a move to mybox while its disk spoils the copy that way.
spoiled() {
  local how="$1" what="$2" says="$3"; shift 3
  step "$what: the move notices, undoes itself, and the app runs at home with its data"
  on e2e-vps2 sh -c "echo $how > /tmp/e2e-spoil"
  if hsctl apps move vaultwarden --to mybox "$@" > "$LOGS/$SCENARIO/$how.log" 2>&1; then fail "the move fails" "$(log_of "$how" | tail -5)"; fi
  ok "the move fails"
  has "it says the data on mybox is not the snapshot's" "$(log_of "$how")" "is NOT the snapshot's"
  has "it names what is wrong ($says)" "$(log_of "$how")" "$says"
  if [ $# -eq 0 ]; then
    lacks "nothing was called checked" "$(log_of "$how")" "hold the snapshot's data, file by file"
    has "it says the app runs at home again" "$(log_of "$how")" "vaultwarden is running on this server again, as before"
  else
    # A move by snapshot never stopped it; the volume was sound before the database was laid over it.
    has "it says the app still runs at home" "$(log_of "$how")" "vaultwarden still runs on this server, as before"
  fi
  home_runs vaultwarden && ok "the vault runs at home" || fail "the vault runs at home" "$(h docker ps -a --format '{{.Names}} {{.Status}}')"
  nothing_on_mybox && ok "nothing of it is left on mybox: no container, no volume" || fail "nothing of it is left on mybox" "$(on e2e-vps2 docker ps -a --format '{{.Names}} {{.Status}}'; on e2e-vps2 docker volume ls -q)"
  has "apps where: the vault at home" "$(where vaultwarden | tr -s ' ')" "vaultwarden homeserver https://$VAULT homeserver"
  lacks "apps where: no move left half-way" "$(hsctl apps where)" "cut off"
  eventually "the vault's name leads home" 60 leads_to e2e-home
  eventually "the phone opens the vault, with the login written before" 120 data_vpn vault check
  check "and on the LAN" eval 'ONLY=vault data_lan check'
}
spoiled changed "1. a file of the volume arrives changed" "differs"
spoiled missing "2. a file of the volume doesn't arrive" "is missing"
spoiled database "3. the vault's database arrives changed" "db.sqlite3 differs"
must backup-1 "hsctl backup run passes after the three, with the vault running" hsctl backup run
# That snapshot was taken while the vault ran: its database is a copy staged beside the volume,
# and a move by that snapshot lays it over the volume on mybox.
snap=$(hsctl backup list | grep -o '^[0-9a-f]\{8\}' | tail -1)
spoiled overlay "4. by snapshot $snap, the database laid over the volume arrives changed" "db.sqlite3 differs" --snapshot "$snap"
lacks "the database was laid over the volume, and not called restored" "$(log_of overlay)" "restored vaultwarden SQLite fileset"

step "5. the disk is sound again: the same move goes through, and the copy is compared"
on e2e-vps2 rm -f /tmp/e2e-spoil
must sound "hsctl apps move vaultwarden --to mybox" hsctl apps move vaultwarden --to mybox
has "what arrived was compared with the snapshot by checksum" "$(log_of sound)" "hold the snapshot's data, file by file (SHA-256)"
eventually "the vault's name leads to mybox" 120 leads_to e2e-vps2
eventually "the phone opens the vault there, with the login written at home" 120 data_vpn vault check
sound
must home "and home, with mybox's own docker again" hsctl apps move vaultwarden --to homeserver
eventually "the vault's name leads home" 120 leads_to e2e-home
old_copy_gone vaultwarden

step "as it started: every app at home, nothing kept elsewhere"
out=$(hsctl apps where)
[ -z "$(awk 'NR>1 && ($2 != "homeserver" || $0 ~ /mybox|vps/)' <<<"$out")" ] && ok "apps where: everything at home, no old copy anywhere" || fail "apps where: everything at home, no old copy anywhere" "$out"
check "the data on the LAN" data_lan check
eventually "and at the VPN names, from the phone" 120 data_vpn vault,cloud check
