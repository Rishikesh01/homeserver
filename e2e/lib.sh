# Shared by the rig's scripts (e2e/README.md): where things are, the rig's names and addresses,
# how to run something on one of its machines, and the checks the scenarios are made of.
E2E="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
REPO="$(dirname "$E2E")"
RUN="$E2E/_run"                      # everything a run makes: binaries, credentials, logs. Git-ignored
LOGS="$RUN/logs"
LABEL=hsctl-e2e                      # on every container, network and volume the rig makes: down.sh removes by it

# What may clash on someone's machine can be changed:
#   E2E_LAN_SUBNET  the pretend home network, a /24                 (default 10.77.0.0/24)
#   E2E_DASH_PORT   the homeserver's dashboard on this machine's localhost; "none" for no port (default 18089)
# The pretend internet is 203.0.113.0/24, a range reserved for documentation, and stays that: the
# pretend AWS hands out the VPS's address from it.
LAN_SUBNET="${E2E_LAN_SUBNET:-10.77.0.0/24}"
LAN_PREFIX="${LAN_SUBNET%.*}"
DASH_PORT="${E2E_DASH_PORT:-18089}"
NET_WAN=e2e-wan NET_LAN=e2e-lan
VOLUMES="e2e-home-data e2e-vps-data e2e-vps2-data"   # each machine's own Docker: mostly downloaded images
WAN_SUBNET=203.0.113.0/24 WAN_GATEWAY=203.0.113.1
STUB_IP=203.0.113.53 PEBBLE_IP=203.0.113.14 FLOCI_IP=203.0.113.66 S3_IP=203.0.113.67
HOME_LAN_IP="$LAN_PREFIX.5" HOME_WAN_IP=203.0.113.10
VPS_IP=203.0.113.101 VPS2_IP=203.0.113.102 PHONE_IP=203.0.113.50
ZONE=homelab.test NB_DOMAIN=netbird.homelab.test APP_DOMAIN=home.homelab.test
SANDBOX_IMAGE=hsctl-sandbox:e2e
# Images: the ones the repo pins where it pins one, else a fixed tag.
NETBIRD_IMAGE=netbirdio/netbird:0.84.1
PEBBLE_IMAGE=ghcr.io/letsencrypt/pebble:2.10.3
FLOCI_IMAGE=floci/floci:2.6.0
ALPINE_IMAGE=alpine:3.22
SERVER_IMAGE=docker:27-dind
# The backups: S3 storage that the homeserver and the servers both reach (the pretend AWS's image
# again, as a machine of its own that keeps what it is given on its disk).
BACKUP_REPO="s3:http://$S3_IP:4566/e2e-backups/homeserver"

say() { printf '\n== %s ==\n' "$*"; }
running() { [ "$(docker inspect -f '{{.State.Running}}' "$1" 2>/dev/null)" = true ]; }
# h runs a command in the homeserver's repo, as its operator would (root there, like sudo).
h() { docker exec -w /repo e2e-home "$@"; }
hi() { docker exec -i -w /repo e2e-home "$@"; }
hsctl() { h hsctl "$@"; }
# on MACHINE CMD…: a command on another machine of the rig (e2e-vps, e2e-vps2, e2e-phone, e2e-stub).
on() { local c="$1"; shift; docker exec "$c" "$@"; }
# probe MACHINE ARGS…: e2e/tools/probe, run on that machine.
# It trusts what the rig's machines trust: the real CAs and the test ACME server's root.
probe() { local c="$1"; shift; docker exec -e SSL_CERT_FILE=/e2e/ca-bundle.crt "$c" /e2e-bin/probe "$@"; }
# prints PATTERN CMD…: quietly, whether the command's output has a line matching the pattern. All
# of the output is read first: `cmd | grep -q` ends cmd early, which pipefail takes for a failure.
prints() { local pattern="$1" out; shift; out=$("$@" 2>/dev/null) || true; grep -q -- "$pattern" <<<"$out"; }
# wait_for WHAT SECONDS CMD…
wait_for() {
  local what="$1" secs="$2" s; shift 2; s=$(date +%s)
  until "$@" >/dev/null 2>&1; do
    [ $(( $(date +%s) - s )) -gt "$secs" ] && { echo "!! gave up waiting for $what after ${secs}s" >&2; return 1; }
    sleep 2
  done
}

# The run's credentials: made once per rig, random, kept in _run/ and nowhere else. They are
# pretend ones for the rig's pretend services; the prefixes only give them the shape hsctl expects.
secrets() {
  rnd() { LC_ALL=C tr -dc "$1" </dev/urandom | head -c "$2"; }
  if [ ! -f "$RUN/secrets.env" ]; then
    mkdir -p "$RUN"; chmod 700 "$RUN"
    ( umask 077
      { echo "# Made by e2e/lib.sh for this run of the rig. Random; they open nothing outside it."
        echo "UI_PASS=$(rnd a-z0-9 12)"
        echo "CF_TOKEN=$(rnd A-Za-z0-9 40)"
        echo "CF_SERVERS_TOKEN=$(rnd A-Za-z0-9 40)"
        echo "AWS_KEY_ID=$(printf 'AK%s' IA)$(rnd A-Z0-9 16)"
        echo "AWS_SECRET=$(rnd A-Za-z0-9 40)"
        echo "BACKUP_PASS=$(rnd a-z0-9 24)"
        echo "VW_PASS=$(rnd a-z0-9 28)"
        echo "OWNER_EMAIL=owner@$ZONE"
      } > "$RUN/secrets.env" )
  fi
  . "$RUN/secrets.env"
  # (The storage's keys came later than the rest: a rig made before them gets them now.)
  if [ -z "${S3_KEY_ID:-}" ]; then
    ( umask 077; { echo "S3_KEY_ID=$(printf 'AK%s' IA)$(rnd A-Z0-9 16)"; echo "S3_SECRET=$(rnd A-Za-z0-9 40)"; } >> "$RUN/secrets.env" )
    . "$RUN/secrets.env"
  fi
}

# ---- the fake data (probe data …) ---------------------------------------------------
# The apps' own admin passwords are hsctl's (it generated them at setup); a copy is kept in
# _run/ so that the phone can be asked while the homeserver is switched off.
app_passwords() {
  if [ ! -s "$RUN/app-passwords.env" ]; then
    ( umask 077
      { echo "NC_PASS=$(h sed -n 's/^NC_ADMIN_PASSWORD=//p' nextcloud/.env)"
        echo "PH_PASS=$(h sed -n 's/^PIHOLE_PASSWORD=//p' pihole/.env)"; } > "$RUN/app-passwords.env" )
  fi
  . "$RUN/app-passwords.env"
}
# data_lan CMD…: at the homeserver's LAN address, asked on the homeserver itself.
data_lan() {
  secrets; app_passwords
  docker exec -e VW_PASS="$VW_PASS" -e NC_PASS="$NC_PASS" -e PH_PASS="$PH_PASS" -e ONLY="${ONLY:-}" -e EXTRA="${EXTRA:-}" -e ABSENT="${ABSENT:-}" -e EXTRA_FILES="${EXTRA_FILES:-}" \
    -e VW_URL="https://$HOME_LAN_IP:8443" -e NC_URL="https://$HOME_LAN_IP:8444" -e PH_URL="https://$HOME_LAN_IP:8445" e2e-home /e2e-bin/probe data "$@"
}
# data_vpn APPS CMD…: those apps (vault, cloud) at their VPN names, asked on the phone. The
# certificate must be one the phone trusts.
data_vpn() {
  local only="$1"; shift
  secrets; app_passwords
  docker exec -e VW_PASS="$VW_PASS" -e NC_PASS="$NC_PASS" -e ONLY="$only" -e EXTRA="${EXTRA:-}" -e ABSENT="${ABSENT:-}" -e EXTRA_FILES="${EXTRA_FILES:-}" \
    -e VW_URL="https://vault.$APP_DOMAIN" -e NC_URL="https://cloud.$APP_DOMAIN" e2e-phone /e2e-bin/probe data "$@"
}

# authorize MACHINE: hsctl's public SSH key into ~ubuntu/.ssh/authorized_keys there. What the
# provider's key pair does for a VPS, and what the operator does by hand for a machine of their
# own after `hsctl server add` printed the key.
authorize() {
  h cat infra/state/ssh/id_ed25519 | docker exec -i "$1" sh -c 'umask 077; cat > /tmp/k && ssh-keygen -y -f /tmp/k > /home/ubuntu/.ssh/authorized_keys; rm -f /tmp/k; chown ubuntu:ubuntu /home/ubuntu/.ssh/authorized_keys'
}

# ---- checks -------------------------------------------------------------------------
# A scenario is a list of checks. Each prints one line, "ok" or "FAIL"; the first FAIL ends the
# scenario with what the command printed. Long hsctl output goes to a file under _run/logs.
SCENARIO="${SCENARIO:-adhoc}"
step() { printf '\n-- %s\n' "$*"; }
ok() { printf '   ok    %s\n' "$1"; }
fail() {
  printf '   FAIL  %s\n' "$1"; shift
  [ $# -gt 0 ] && [ -n "$1" ] && printf '%s\n' "$1" | tail -n 30 | cut -c1-400 | sed 's/^/         | /'
  exit 1
}
# not_so WHAT DETAIL: something is not as it should be, of a kind the scenario can go on after to
# show the rest. It prints "NOT" for it now, and the scenario fails for it at its end (verdict).
NOT_SO="" NOT_SO_DETAIL=""
not_so() {
  printf '   NOT   %s — the scenario goes on, and fails for this at its end\n' "$1"
  [ -n "$NOT_SO" ] || NOT_SO_DETAIL="${2:-}"
  NOT_SO="${NOT_SO}${NOT_SO:+; }$1"
}
# verdict: the last line of a scenario that uses not_so.
verdict() { [ -z "$NOT_SO" ] || fail "$NOT_SO" "$NOT_SO_DETAIL"; }
# check WHAT CMD…: the command succeeds.
check() { local what="$1" out; shift; if out=$("$@" 2>&1); then ok "$what"; else fail "$what" "$out"; fi; }
# check_not WHAT CMD…: the command fails.
check_not() { local what="$1" out; shift; if out=$("$@" 2>&1); then fail "$what" "$out"; else ok "$what"; fi; }
# says WHAT TEXT CMD…: the command succeeds and prints TEXT.
says() {
  local what="$1" text="$2" out; shift 2
  if out=$("$@" 2>&1) && grep -qF -- "$text" <<<"$out"; then ok "$what"; else fail "$what" "wanted: $text
$out"; fi
}
# refused WHAT TEXT CMD…: the command fails, and says TEXT.
refused() {
  local what="$1" text="$2" out; shift 2
  if out=$("$@" 2>&1); then fail "$what" "it was not refused:
$out"; fi
  if grep -qF -- "$text" <<<"$out"; then ok "$what"; else fail "$what" "refused, but without saying: $text
$out"; fi
}
# has WHAT TEXT NEEDLE / lacks WHAT TEXT NEEDLE: about something already captured.
has() { if grep -qF -- "$3" <<<"$2"; then ok "$1"; else fail "$1" "wanted: $3
$2"; fi; }
lacks() { if grep -qF -- "$3" <<<"$2"; then fail "$1" "must not have: $3
$2"; else ok "$1"; fi; }
# eventually WHAT SECONDS CMD…: the command succeeds within that time. While it waits it says
# so every 15 seconds, so a wait is never taken for a hang.
eventually() {
  local what="$1" secs="$2" s out waited said=0; shift 2; s=$(date +%s)
  until out=$("$@" 2>&1); do
    waited=$(( $(date +%s) - s ))
    [ "$waited" -gt "$secs" ] && fail "$what (within ${secs}s)" "$out"
    if [ $(( waited / 15 )) -gt "$said" ]; then said=$(( waited / 15 )); printf '   ..    waiting: %s (%ss of at most %ss)\n' "$what" "$waited" "$secs"; fi
    sleep 2
  done
  waited=$(( $(date +%s) - s ))
  if [ "$waited" -ge 5 ]; then ok "$what (after ${waited}s)"; else ok "$what"; fi
}
# logged NAME CMD…: runs it with its output in _run/logs/<scenario>/NAME.log; returns its status.
logged() {
  local name="$1"; shift
  mkdir -p "$LOGS/$SCENARIO"
  "$@" > "$LOGS/$SCENARIO/$name.log" 2>&1
}
# must NAME WHAT CMD…: logged, and it has to succeed.
must() {
  local name="$1" what="$2" s; shift 2; s=$(date +%s)
  if logged "$name" "$@"; then ok "$what ($(( $(date +%s) - s ))s)"; else fail "$what — $LOGS/$SCENARIO/$name.log" "$(grep -v '^ \|^$' "$LOGS/$SCENARIO/$name.log")"; fi
}
log_of() { cat "$LOGS/$SCENARIO/$1.log"; }
