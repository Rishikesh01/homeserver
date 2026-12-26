#!/bin/bash
# Scenario: the ordinary life of an install, with nothing going wrong.
#
# No kills, no power cuts, no broken disks: only what an operator does on a normal day, in the
# order they would. Remote access is set up, a phone joins, a backup runs; the apps move together
# to a machine of the operator's own, are used from the phone there and backed up by that machine
# itself; the latest backup is copied to a disk; the apps come home with what was written while
# they were away; the same to the VPS and back; a snapshot is put back; the control plane moves
# home and back. After every step the same things are asked: do the apps' names lead to where the
# apps run, does the phone open them with every login and file written so far, and does the
# homeserver's own backup pass.
set -euo pipefail
. "$(dirname "$0")/../lib.sh"
. "$E2E/scenarios/_remote.sh"
. "$E2E/scenarios/_moves.sh"
SCENARIO=everyday
secrets
mkdir -p "$LOGS/$SCENARIO"

RUNID=$(date +%s)
public_name_leads_to() { prints "^$1\$" probe e2e-stub dns $NB_DOMAIN; }
# wrote_login NAME / wrote_file PATH=TEXT: from now on every check expects it.
wrote_login() { export EXTRA="${EXTRA:+$EXTRA,}$1"; }
wrote_file() { export EXTRA_FILES="${EXTRA_FILES:+$EXTRA_FILES,}$1"; }
n=0
# all_is_well MACHINE: what is asked after every step, with the apps on that machine.
all_is_well() {
  n=$((n + 1))
  recorded "$(place_of "$1")" "apps where: the apps on $(place_of "$1"), Pi-hole at home, no warning"
  are_on "$1" "they run there, and nowhere else"
  eventually "the apps' names lead to where they run" 120 names_lead_to "$1"
  eventually "the phone opens the vault and Nextcloud, with every login and file written so far" 180 data_vpn vault,cloud check
  check "Pi-hole answers on the home network" eval 'ONLY=pihole data_lan check'
  must "backup-$n" "the homeserver's own backup passes, with no problem to report" hsctl backup run
  if [ "$1" != e2e-home ]; then
    has "it leaves the apps to the server they run on" "$(log_of "backup-$n")" "vaultwarden runs on $(place_of "$1"), which backs it up itself: it isn't in this snapshot"
  fi
  lacks "controlplane status has no warning" "$(hsctl controlplane status)" "!!"
}
# backed_up_there MACHINE: the server's own backup, run by hand, and its snapshot in the homeserver's list.
backed_up_there() {
  local host before after; host=$(place_of "$1"); before=$(snapshots_of "$host" | tail -1)
  must "server-backup-$host" "$host backs the apps up itself (its nightly job, run now)" server_backup "$1"
  after=$(snapshots_of "$host" | tail -1)
  # (The newest, not one more: the job prunes by the retention policy, which keeps one of a day's.)
  [ -n "$after" ] && [ "$after" != "$before" ] && ok "hsctl backup list shows its snapshot ($after: host $host, tag apps)" ||
    fail "hsctl backup list shows its snapshot" "$(hsctl backup list 2>&1 | grep -v '^  ')"
}

step "1. remote access is set up, a phone joins, and the first backup holds the control plane too"
start_at_home
check "the data on the LAN" data_lan check
all_is_well e2e-home
has "the backup copied the control plane's data from the VPS" "$(log_of backup-1)" "control plane: copied its data from the VPS"
says "the snapshots can be listed" "snapshots" hsctl backup list
check "hsctl backup check finds the repository sound" hsctl backup check

step "2. a machine of the operator's own is registered"
servers_ready

step "3. home to a machine of your own: the apps move to mybox together, and are used there"
check "a login is written to the vault at home first" data_vpn vault add "At home $RUNID" ann pretend-written-at-home
wrote_login "At home $RUNID:ann:pretend-written-at-home"
must to-mybox "hsctl apps move --to mybox" hsctl apps move --to mybox
has "what arrived was compared with the snapshot by checksum" "$(log_of to-mybox)" "hold the snapshot's data, file by file (SHA-256)"
has "it says mybox backs them up itself from now on" "$(log_of to-mybox)" "mybox backs them up itself every night (01:00 UTC)"
all_is_well e2e-vps2
check "a login is written to the vault on mybox, from the phone" data_vpn vault add "On mybox $RUNID" bob pretend-written-on-mybox
wrote_login "On mybox $RUNID:bob:pretend-written-on-mybox"
check "and a file to Nextcloud" data_vpn cloud put "Family/on-mybox-$RUNID.txt" "written while Nextcloud was on mybox"
wrote_file "Family/on-mybox-$RUNID.txt=written while Nextcloud was on mybox"
backed_up_there e2e-vps2

step "4. the latest backup is copied to a disk"
h sh -c 'rm -rf /mnt/backup/homeserver-backup-* /mnt/backup/.partial-*'
must download "hsctl backup download --to /mnt/backup" hsctl backup download --to /mnt/backup
has "it takes the homeserver's newest snapshot" "$(log_of download)" ", of this server"
has "and the newest one mybox took of the apps" "$(log_of download)" ", of the apps on mybox"
copy=$(h sh -c 'ls -d /mnt/backup/homeserver-backup-*')
says "the copy is a repository that opens with the backup password, and holds those two" "2 snapshots" h restic -r "$copy" -p .restic-password snapshots

step "5. back home: the apps come home with everything written while they were away"
must home-1 "hsctl apps move --to homeserver" hsctl apps move --to homeserver
has "mybox took the backup they come home as" "$(log_of home-1)" "backing up: "
check "everything is at home on the LAN: both logins and the file" data_lan check
all_is_well e2e-home
nothing_on e2e-vps2 "nothing of the apps is left on mybox: no container, volume, folder or backup job"

step "6. home to the cloud: the apps move to the control plane's VPS, and are used there"
must to-vps "hsctl apps move --to vps" hsctl apps move --to vps
has "what arrived was compared with the snapshot by checksum" "$(log_of to-vps)" "hold the snapshot's data, file by file (SHA-256)"
check "the control plane still answers at its public name, beside the apps" probe e2e-stub http https://$NB_DOMAIN/
all_is_well e2e-vps
check "a file is written to Nextcloud on the VPS, from the phone" data_vpn cloud put "Family/on-the-vps-$RUNID.txt" "written while Nextcloud was on the VPS"
wrote_file "Family/on-the-vps-$RUNID.txt=written while Nextcloud was on the VPS"
check "and a login to the vault" data_vpn vault add "On the VPS $RUNID" cat pretend-written-on-the-vps
wrote_login "On the VPS $RUNID:cat:pretend-written-on-the-vps"
backed_up_there e2e-vps

step "7. the nightly backups while the apps are away, twice over, as on any two nights"
backed_up_there e2e-vps
all_is_well e2e-vps
backed_up_there e2e-vps
all_is_well e2e-vps

step "8. the cloud back home"
must home-2 "hsctl apps move --to homeserver" hsctl apps move --to homeserver
check "everything is at home on the LAN: three logins and two files" data_lan check
all_is_well e2e-home
nothing_on e2e-vps "nothing of the apps is left on the VPS"
check "the control plane still answers at its public name" probe e2e-stub http https://$NB_DOMAIN/

step "9. a snapshot is put back at home"
must restore "hsctl backup restore latest --into-volumes --yes" hsctl backup restore latest --into-volumes --yes
has "what was put back was compared with the snapshot by checksum" "$(log_of restore)" "hold the snapshot's data, file by file (SHA-256)"
eventually "everything is there on the LAN" 180 data_lan check
has "Nextcloud's phones and computers are told its data was rolled back" "$(log_of restore)" "told this is a restored backup"
check "Nextcloud reads the new data fingerprint from its settings" prints '^[0-9a-f]\{32\}$' \
  h docker exec -u www-data nextcloud-app php occ config:system:get data-fingerprint
all_is_well e2e-home

step "10. the control plane moves to the homeserver and back to the VPS; the phone keeps its place"
must cp-home "hsctl controlplane move --to homeserver" hsctl controlplane move --to homeserver
has "controlplane status: it runs on this server" "$(hsctl controlplane status)" "The NetBird control plane runs on this server."
check "the public name leads to the homeserver" public_name_leads_to $HOME_WAN_IP
docker restart e2e-phone >/dev/null   # a person who doesn't wait ten minutes turns the VPN off and on
eventually "the phone is connected to it" 120 phone_connected
all_is_well e2e-home
must cp-vps "hsctl controlplane move --to vps" hsctl controlplane move --to vps
has "controlplane status: it runs on a VPS" "$(hsctl controlplane status)" "The NetBird control plane runs on a VPS."
check "the public name leads to the VPS again" public_name_leads_to $VPS_IP
docker restart e2e-phone >/dev/null
eventually "the phone is connected to it" 120 phone_connected
must cp-remove-old "hsctl controlplane remove-old --confirm homeserver" hsctl controlplane remove-old --confirm homeserver
all_is_well e2e-home
has "the backup copied the control plane's data from the VPS again" "$(log_of "backup-$n")" "control plane: copied its data from the VPS"

step "as it started: every app at home, every login and file written on the way still there"
check "the data on the LAN" data_lan check
eventually "and at the VPN names, from the phone" 120 data_vpn vault,cloud check
