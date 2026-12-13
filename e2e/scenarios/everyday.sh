#!/bin/bash
# Scenario: the ordinary life of an install, with nothing going wrong.
#
# No kills, no power cuts, no broken disks: only what an operator does on a normal day, in the
# order they would. Remote access is set up, a phone joins, a backup runs; the vault moves to a
# machine of the operator's own, Nextcloud to the VPS, the vault on from one server to another;
# both are used from the phone while they are away and backed up nightly; both come home; a
# snapshot is put back; the control plane moves home and back. After every step the same things
# are asked: does each app's name lead to where the app runs, does the phone open it with every
# login and file written so far, and does a backup pass.
set -euo pipefail
. "$(dirname "$0")/../lib.sh"
. "$E2E/scenarios/_remote.sh"
SCENARIO=everyday
secrets
mkdir -p "$LOGS/$SCENARIO"

VAULT=vault.$APP_DOMAIN CLOUD=cloud.$APP_DOMAIN
RUNID=$(date +%s)
where() { hsctl apps where | grep "^$1 "; }
old_copy_gone() { says "the old copy of $1 is deleted" "Deleted" hsctl apps remove-old "$1" --confirm "$1"; }
runs_on() { [ "$(on "$1" docker inspect -f '{{.State.Running}}' "$2" 2>/dev/null)" = true ]; }
public_name_leads_to() { prints "^$1\$" probe e2e-stub dns $NB_DOMAIN; }
# wrote_login NAME / wrote_file PATH=TEXT: from now on every check expects it.
wrote_login() { export EXTRA="${EXTRA:+$EXTRA,}$1"; }
wrote_file() { export EXTRA_FILES="${EXTRA_FILES:+$EXTRA_FILES,}$1"; }
n=0
# all_is_well VAULT_MACHINE CLOUD_MACHINE: what is asked after every step.
all_is_well() {
  n=$((n + 1))
  local out; out=$(hsctl apps where)
  lacks "apps where has no warning" "$out" "!!"
  eventually "the vault's name leads to where it runs" 120 name_leads_to $VAULT "$(vpn_address_of "$1")"
  eventually "Nextcloud's name leads to where it runs" 120 name_leads_to $CLOUD "$(vpn_address_of "$2")"
  eventually "the phone opens both, with every login and file written so far" 180 data_vpn vault,cloud check
  must "backup-$n" "hsctl backup run passes, with no problem to report" hsctl backup run
  lacks "the backup reports nothing as not freshly backed up" "$(log_of "backup-$n")" "NOT freshly backed up"
  lacks "controlplane status has no warning" "$(hsctl controlplane status)" "!!"
}

step "1. remote access is set up, a phone joins, and the first backup holds the control plane too"
remote_access_setup
phone_join
[ -z "$(hsctl apps where | awk 'NR>1 && $2 != "homeserver"')" ] || fail "every app runs at home" "$(hsctl apps where)"
ok "every app runs at home"
check "the data on the LAN" data_lan check
all_is_well e2e-home e2e-home
has "the backup copied the control plane's data from the VPS" "$(log_of backup-1)" "control plane: copied its data from the VPS"
says "the snapshots can be listed" "snapshots" hsctl backup list
check "hsctl backup check finds the repository sound" hsctl backup check

step "2. a machine of the operator's own is registered"
prints '^mybox ' hsctl server list || check "hsctl server add mybox" hsctl server add mybox ubuntu@$VPS2_IP
authorize e2e-vps2
prints 'tokens stored:.*cloudflare-servers' hsctl controlplane status ||
  says "a Cloudflare token for other servers is stored" "Stored the cloudflare-servers token" eval 'printf "%s\n" "$CF_SERVERS_TOKEN" | hi hsctl infra token cloudflare-servers --file -'
says "hsctl server check mybox" "mybox can run an app" hsctl server check mybox

step "3. home to a machine of your own: the vault moves to mybox, and is used there"
check "a login is written to the vault at home first" data_vpn vault add "At home $RUNID" ann pretend-written-at-home
wrote_login "At home $RUNID:ann:pretend-written-at-home"
must vault-to-mybox "hsctl apps move vaultwarden --to mybox" hsctl apps move vaultwarden --to mybox
has "what arrived was compared with the snapshot by checksum" "$(log_of vault-to-mybox)" "hold the snapshot's data, file by file (SHA-256)"
runs_on e2e-vps2 vaultwarden && ! runs_on e2e-home vaultwarden && ok "it runs on mybox, and is stopped at home" || fail "it runs on mybox, and is stopped at home" "$(hsctl apps where)"
all_is_well e2e-vps2 e2e-home
has "the backup fetched the vault's data from mybox" "$(log_of "backup-$n")" "fetched vaultwarden_vw-data from mybox"
check "a login is written to it on mybox, from the phone" data_vpn vault add "On mybox $RUNID" bob pretend-written-on-mybox
wrote_login "On mybox $RUNID:bob:pretend-written-on-mybox"
old_copy_gone vaultwarden

step "4. home to the cloud: Nextcloud moves to the VPS, and is used there"
must cloud-to-vps "hsctl apps move nextcloud --to vps" hsctl apps move nextcloud --to vps
has "what arrived was compared with the snapshot by checksum" "$(log_of cloud-to-vps)" "hold the snapshot's data, file by file (SHA-256)"
check "the control plane still answers at its public name, beside the app" probe e2e-stub http https://$NB_DOMAIN/
all_is_well e2e-vps2 e2e-vps
has "the backup fetched Nextcloud's files from the VPS" "$(log_of "backup-$n")" "fetched nextcloud_nc-data from vps"
check "a file is written to Nextcloud on the VPS, from the phone" data_vpn cloud put "Family/on-the-vps-$RUNID.txt" "written while Nextcloud was on the VPS"
wrote_file "Family/on-the-vps-$RUNID.txt=written while Nextcloud was on the VPS"
old_copy_gone nextcloud

step "5. one server to another: the vault moves from mybox to the VPS, with what was written on mybox"
must vault-to-vps "hsctl apps move vaultwarden --to vps" hsctl apps move vaultwarden --to vps
runs_on e2e-vps vaultwarden && ! runs_on e2e-vps2 vaultwarden && ok "it runs on the VPS, and is stopped on mybox" || fail "it runs on the VPS, and is stopped on mybox" "$(hsctl apps where)"
all_is_well e2e-vps e2e-vps
check "a login is written to it on the VPS, from the phone" data_vpn vault add "On the VPS $RUNID" cat pretend-written-on-the-vps
wrote_login "On the VPS $RUNID:cat:pretend-written-on-the-vps"
old_copy_gone vaultwarden
lacks "nothing of the vault is left on mybox" "$(on e2e-vps2 sh -c 'docker ps -a --format "{{.Names}}"; docker volume ls -q')" "vaultwarden"

step "6. the nightly backup while both are away, twice over, as on any two nights"
all_is_well e2e-vps e2e-vps
all_is_well e2e-vps e2e-vps

step "7. the cloud back home: both apps come home, with everything written while they were away"
must vault-home "hsctl apps move vaultwarden --to homeserver" hsctl apps move vaultwarden --to homeserver
must cloud-home "hsctl apps move nextcloud --to homeserver" hsctl apps move nextcloud --to homeserver
check "everything is at home on the LAN: three logins and the file" data_lan check
all_is_well e2e-home e2e-home
old_copy_gone vaultwarden
old_copy_gone nextcloud
lacks "nothing of either is left on the VPS" "$(on e2e-vps sh -c 'docker ps -a --format "{{.Names}}"; docker volume ls -q')" "vaultwarden
nextcloud"
out=$(hsctl apps where)
[ -z "$(awk 'NR>1 && ($2 != "homeserver" || $0 ~ /mybox|vps/)' <<<"$out")" ] && ok "apps where: everything at home, no old copy anywhere" || fail "apps where: everything at home, no old copy anywhere" "$out"

step "8. a snapshot is put back at home"
must restore "hsctl backup restore latest --into-volumes --yes" hsctl backup restore latest --into-volumes --yes
has "what was put back was compared with the snapshot by checksum" "$(log_of restore)" "hold the snapshot's data, file by file (SHA-256)"
eventually "everything is there on the LAN" 180 data_lan check
has "Nextcloud's phones and computers are told its data was rolled back" "$(log_of restore)" "told this is a restored backup"
check "Nextcloud reads the new data fingerprint from its settings" prints '^[0-9a-f]\{32\}$' \
  h docker exec -u www-data nextcloud-app php occ config:system:get data-fingerprint
all_is_well e2e-home e2e-home

step "9. the control plane moves to the homeserver and back to the VPS; the phone keeps its place"
must cp-home "hsctl controlplane move --to homeserver" hsctl controlplane move --to homeserver
has "controlplane status: it runs on this server" "$(hsctl controlplane status)" "The NetBird control plane runs on this server."
check "the public name leads to the homeserver" public_name_leads_to $HOME_WAN_IP
docker restart e2e-phone >/dev/null   # a person who doesn't wait ten minutes turns the VPN off and on
eventually "the phone is connected to it" 120 phone_connected
all_is_well e2e-home e2e-home
must cp-vps "hsctl controlplane move --to vps" hsctl controlplane move --to vps
has "controlplane status: it runs on a VPS" "$(hsctl controlplane status)" "The NetBird control plane runs on a VPS."
check "the public name leads to the VPS again" public_name_leads_to $VPS_IP
docker restart e2e-phone >/dev/null
eventually "the phone is connected to it" 120 phone_connected
must cp-remove-old "hsctl controlplane remove-old --confirm homeserver" hsctl controlplane remove-old --confirm homeserver
all_is_well e2e-home e2e-home
has "the backup copied the control plane's data from the VPS again" "$(log_of "backup-$n")" "control plane: copied its data from the VPS"

step "as it started: every app at home, every login and file written on the way still there"
check "the data on the LAN" data_lan check
eventually "and at the VPN names, from the phone" 120 data_vpn vault,cloud check
