#!/bin/bash
# Scenario: moving the apps to another server and back (docs/moving-apps.md).
#
# The apps go together to "mybox", a machine of the operator's own, and later to the control
# plane's VPS; Pi-hole stays at home. On the way: what a move needs and what is refused, who can
# reach the apps and who can't, what is refused while they are away, the homeserver switched off
# while the server goes on backing them up, a server that reboots, and the same command again when
# they are there already. It ends as it started: every app at home, nothing kept elsewhere.
set -euo pipefail
. "$(dirname "$0")/../lib.sh"
. "$E2E/scenarios/_remote.sh"
. "$E2E/scenarios/_moves.sh"
SCENARIO=move-app
secrets
# Whatever happens, nothing of the rig is left frozen or switched off, and the backups stay in S3.
thaw() {
  set +e
  docker unpause e2e-home >/dev/null 2>&1
  docker start e2e-vps2 >/dev/null 2>&1
  h sh -c "grep -q '^RESTIC_REPO=s3:' backup.conf || hsctl backup config --repo '$BACKUP_REPO' --require-mount ''" >/dev/null 2>&1
  true
}
trap thaw EXIT

RUNID=$(date +%s)
home_vpn() { hsctl controlplane status | sed -n "s/.*this server's VPN address: *//p"; }
listeners() { on "$1" netstat -lnt; }
where() { hsctl apps where | grep "^$1 "; }

step "what it starts from: remote access with the control plane on the VPS, the phone on the VPN, every app at home"
start_at_home
# On a rig that was used before, mybox is as an operator finds a machine: unknown to hsctl, and not letting it in.
if prints '^mybox ' hsctl server list; then hsctl server remove mybox >/dev/null; fi
on e2e-vps2 sh -c ': > /home/ubuntu/.ssh/authorized_keys'
eventually "the phone opens the vault and Nextcloud at their VPN names" 120 data_vpn vault,cloud check

step "1. what a move needs: a registered server, the backups in S3 storage, a Cloudflare token for other servers"
refused "a move to a server nobody registered is refused" "there's no server called mybox" hsctl apps move --to mybox
out=$(hsctl server add mybox ubuntu@$VPS2_IP 2>&1) || fail "hsctl server add mybox" "$out"
has "server add prints the key the machine has to accept" "$out" "ssh-ed25519 "
has "and pins the machine's SSH host key" "$out" "Its SSH host key is now pinned: SHA256:"
# The fingerprint it prints is the one of the key file it names, on the machine itself.
keyfile=$(grep -o '/etc/ssh/ssh_host_[a-z0-9]*_key.pub' <<<"$out" | head -1)
pinned=$(sed -n 's/.*now pinned: \(SHA256:[^ ]*\).*/\1/p' <<<"$out")
says "the pinned fingerprint is that of the key file it says to compare ($keyfile)" "$pinned" on e2e-vps2 ssh-keygen -lf "$keyfile"
out=$(hsctl server check mybox 2>&1 || true)
has "server check says the key isn't accepted yet" "$out" "can't log in to mybox"
authorize e2e-vps2
says "with the key in place, server check finds the machine fit" "mybox can run the apps" hsctl server check mybox
out=$(hsctl server list)
has "server list shows mybox" "$out" "ubuntu@$VPS2_IP"
has "and offers the control plane's VPS" "$out" "can take apps too, as: vps"
# The backups on a disk of the homeserver: a server elsewhere couldn't write to them.
says "the backups are pointed at the disk at /mnt/backup" "repo=/mnt/backup/restic" hsctl backup config --repo /mnt/backup/restic
refused "a move is refused while the backups are somewhere only the homeserver reaches" "which only this server can reach" hsctl apps move --to mybox
has "apps where: nothing has moved" "$(where vaultwarden | tr -s ' ')" "vaultwarden homeserver "
says "the backups are pointed at the S3 storage again" "repo=$BACKUP_REPO" hsctl backup config --repo "$BACKUP_REPO" --require-mount ""
says "and its snapshots are listed again" "snapshots" hsctl backup list
if prints 'tokens stored:.*cloudflare-servers' hsctl controlplane status; then
  ok "(the token for other servers is stored already: its refusals are not checked on a rig that was used before)"
else
  refused "a move is refused without a Cloudflare token for other servers" "Cloudflare API token of that server's own" hsctl apps move --to mybox
  refused "this server's own token is not accepted as that token" "this server's own Cloudflare token" eval 'printf "%s\n" "$CF_TOKEN" | hi hsctl infra token cloudflare-servers --file -'
  says "a token of its own is stored" "Stored the cloudflare-servers token" eval 'printf "%s\n" "$CF_SERVERS_TOKEN" | hi hsctl infra token cloudflare-servers --file -'
fi
refused "one app can't be moved by itself: the command takes no app's name" "unknown command" hsctl apps move vaultwarden --to mybox
refused "no snapshot can be chosen for a move" "--snapshot only goes with --source-gone" hsctl apps move --to mybox --snapshot latest
refused "--source-gone is for bringing the apps home" "it goes with --to homeserver" hsctl apps move --to mybox --source-gone
refused "and not for apps that run at home" "they run here" hsctl apps move --to homeserver --source-gone
are_on e2e-home "after all that was refused, the apps still run at home"

step "2. the apps move to mybox, all together; Pi-hole stays"
must to-mybox "hsctl apps move --to mybox" hsctl apps move --to mybox
log=$(log_of to-mybox)
# The order is what keeps the data whole: mybox can back them up, they are stopped, backed up,
# restored there, and only then is the move written down and their names pointed there.
line() { grep -n -m1 -e "$1" <<<"$log" | cut -d: -f1; }
job=$(line "^== the apps' own nightly backup on mybox"); stopped=$(line '^== stopping vaultwarden on this server'); backed=$(line '^== a backup of the apps as they are now')
there=$(line '^== vaultwarden (1 of [0-9]*) on mybox'); written=$(line '^== the apps are on record as running on mybox')
[ "${job:-0}" -gt 0 ] && [ "$job" -lt "${stopped:-0}" ] && [ "$stopped" -lt "${backed:-0}" ] && [ "$backed" -lt "${there:-0}" ] && [ "$there" -lt "${written:-0}" ] \
  && ok "mybox opened the backups, the apps were stopped, backed up, restored on mybox, and only then recorded there" \
  || fail "backup job, stopped, backed up, restored, recorded — in that order" "$(grep '^== ' <<<"$log")"
has "every volume that arrived was compared with the snapshot by checksum" "$log" "hold the snapshot's data, file by file (SHA-256)"
are_on e2e-vps2 "the apps run on mybox, and no longer at home"
recorded mybox "apps where: the apps on mybox, Pi-hole at home"
runs_on e2e-home pihole && ! runs_on e2e-vps2 pihole && ok "Pi-hole runs at home, and not on mybox" || fail "Pi-hole runs at home, and not on mybox" "$(what_runs)"
check "and answers on the home network, with its deny list" eval 'ONLY=pihole data_lan check'
mybox_vpn=$(vpn_address_of e2e-vps2)
[ -n "$mybox_vpn" ] && ok "mybox is on the VPN ($mybox_vpn)" || fail "mybox is on the VPN" "$(on e2e-vps2 ip -4 -o addr)"
eventually "on the phone, every app's name leads to mybox" 120 names_lead_to e2e-vps2
check "the phone opens the vault and Nextcloud, with a certificate it trusts, and every login decrypts" data_vpn vault,cloud check
has "apps where shows the vault on mybox, its name leading there" "$(where vaultwarden | tr -s ' ')" "vaultwarden mybox https://$VAULT mybox ($mybox_vpn)"
has "server list says what mybox holds" "$(hsctl server list | grep '^mybox ')" "vaultwarden runs there"
out=$(listeners e2e-vps2)
has "mybox serves 443 on its VPN address" "$out" "$mybox_vpn:443 "
has "and the apps' own ports on its loopback" "$out" "127.0.0.1:8443 "
has "Nextcloud's too" "$out" "127.0.0.1:8444 "
lacks "nothing on mybox listens on 443 on every address" "$out" "0.0.0.0:443 "
lacks "nor on an app's port" "$out" "0.0.0.0:844"
check_not "a machine that is not on the VPN can't reach 443 on mybox" probe e2e-stub tcp $VPS2_IP:443
check_not "nor an app's port" probe e2e-stub tcp $VPS2_IP:8443
out=$(probe e2e-home http "https://$HOME_LAN_IP:8443/")
has "the vault's LAN address answers 503" "$(head -1 <<<"$out")" "503"
has "with a page that says where it went" "$out" "moved to <b>mybox</b>"
# What the apps left at home stays: hsctl never deletes it.
check "the data the apps left on the homeserver is still in its volumes, unused" h sh -c \
  'test -s "$(docker volume inspect -f "{{.Mountpoint}}" vaultwarden_vw-data)/db.sqlite3" && docker volume inspect nextcloud_nc-data >/dev/null'
says "mybox has the backup job hsctl put there, running" true on e2e-vps2 docker inspect -f '{{.State.Running}}' homeserver-backup
check "in ~/homeserver-apps/backup" on e2e-vps2 test -f /home/ubuntu/homeserver-apps/backup/backup.sh
[ "$(keys_of mybox)" = 1 ] && ok "mybox has a key of its own for the backup repository" || fail "mybox has a key of its own for the backup repository" "$(keys_of mybox) keys"
eventually "its first backup, started by the move, is in hsctl backup list (host mybox, tag apps)" 300 eval '[ -n "$(snapshots_of mybox)" ]'

step "3. what is refused while the apps are away, and the same command again"
refused "from mybox straight to the VPS is refused: bring them home first" "bring them home first" hsctl apps move --to vps
refused "an app can't be switched off at home while it runs on mybox" "nothing to switch here" hsctl apps disable vaultwarden
refused "mybox can't be removed while the apps run there" "is still in use" hsctl server remove mybox
refused "nor deleted: hsctl didn't make it" "hsctl didn't make mybox" hsctl server destroy mybox
must up-away "hsctl up" hsctl up
has "hsctl up says the apps run on mybox" "$(log_of up-away)" "(vaultwarden runs on mybox, not here"
are_on e2e-vps2 "and starts none of them at home beside the ones on mybox"
must again "hsctl apps move --to mybox, with the apps there already" hsctl apps move --to mybox
has "it says they are on record there, and only makes sure of it" "$(log_of again)" "The apps are on record as running on mybox. Making sure that is how things are"
lacks "it stops nothing and takes no backup" "$(log_of again)" "== stopping"
has "it sets the backup job up again, with the settings as they are now" "$(log_of again)" "setting up the apps' own nightly backup on mybox"
[ "$(keys_of mybox)" = 1 ] && ok "mybox still has one key for the repository: the new one replaced the old" || fail "mybox has one key for the repository" "$(keys_of mybox) keys"
check "the phone still opens the vault and Nextcloud" data_vpn vault,cloud check

step "4. the homeserver is switched off: the apps are used, and mybox goes on backing them up"
before=$(snapshots_of mybox | tail -1)
docker pause e2e-home >/dev/null
docker restart e2e-phone >/dev/null   # a device that connects anew, with no homeserver anywhere
eventually "the phone connects to the VPN" 90 phone_connected
eventually "and opens the vault and Nextcloud on mybox" 90 data_vpn vault,cloud check
check "a login is added to the vault, through the phone" data_vpn vault add "Added on mybox $RUNID" bob pretend-login-added-on-mybox
export EXTRA="Added on mybox $RUNID:bob:pretend-login-added-on-mybox"
check "and a file to Nextcloud" data_vpn cloud put "Family/added-on-mybox-$RUNID.txt" "written while the homeserver was off"
export EXTRA_FILES="Family/added-on-mybox-$RUNID.txt=written while the homeserver was off"
# A frozen machine's kernel still accepts connections: what shows it is off is that no page comes back.
check_not "the dashboard, which is on the homeserver, doesn't answer" docker exec -e PROBE_TIMEOUT=10 e2e-phone /e2e-bin/probe http https://dash.$APP_DOMAIN/
must server-backup-off "mybox's own backup runs, with the homeserver off" server_backup e2e-vps2
has "it saved its snapshot, with nothing to report" "$(log_of server-backup-off)" " done"
eventually "the phone opens the vault again after the backup's short stop" 60 data_vpn vault check
docker unpause e2e-home >/dev/null
eventually "with the homeserver back, the phone reaches the dashboard again" 120 probe e2e-phone http https://dash.$APP_DOMAIN/
after=$(snapshots_of mybox | tail -1)
[ -n "$after" ] && [ "$after" != "$before" ] && ok "hsctl backup list shows the snapshot mybox took meanwhile ($after)" || fail "hsctl backup list shows the snapshot mybox took meanwhile" "$(hsctl backup list 2>&1 | grep -v '^  ')"
must backup-away "the homeserver's own backup passes" hsctl backup run
has "and leaves the apps to mybox" "$(log_of backup-away)" "nextcloud runs on mybox, which backs it up itself: it isn't in this snapshot"

step "5. mybox reboots: the apps, the VPN client, the front door and the backup job return by themselves"
docker stop -t 20 e2e-vps2 >/dev/null
check_not "with mybox off, the phone can't open the vault" docker exec -e PROBE_TIMEOUT=10 e2e-phone /e2e-bin/probe http https://$VAULT/
docker start e2e-vps2 >/dev/null
eventually "the phone opens the vault and Nextcloud again, with what was added" 240 data_vpn vault,cloud check
for c in $APP_CONTAINERS netbird-client homeserver-front-door homeserver-backup; do
  says "$c runs on mybox" true on e2e-vps2 docker inspect -f '{{.State.Running}}' $c
done
eventually "hsctl reaches mybox again" 120 hsctl server check mybox
must server-backup-rebooted "and mybox's own backup runs again" server_backup e2e-vps2

step "6. back home, with what was written on mybox"
must home-1 "hsctl apps move --to homeserver" hsctl apps move --to homeserver
log=$(log_of home-1)
has "the apps were stopped on mybox" "$log" "== stopping vaultwarden on mybox"
has "what arrived was compared with the snapshot by checksum" "$log" "hold the snapshot's data, file by file (SHA-256)"
has "the homeserver took a backup of its own with the apps on it again" "$log" "== a backup of this server, with the apps on it again =="
are_on e2e-home "the apps run at home, and no longer on mybox"
recorded homeserver "apps where: everything at home"
check "everything is at home on the LAN, the login and the file added on mybox included" data_lan check
eventually "the apps' names lead home" 120 names_lead_to e2e-home
eventually "the phone opens the vault and Nextcloud there" 120 data_vpn vault,cloud check
nothing_on e2e-vps2 "nothing of the apps is left on mybox: no container, volume, folder or backup job"
[ "$(keys_of mybox)" = 0 ] && ok "mybox's key for the backup repository is taken away" || fail "mybox's key for the backup repository is taken away" "$(keys_of mybox) keys"
says "the snapshots mybox took are still listed" "mybox" hsctl backup list
says "server remove forgets mybox" "Removed mybox" hsctl server remove mybox
lacks "server list no longer has it" "$(hsctl server list)" "ubuntu@$VPS2_IP"

step "7. the apps move to the control plane's VPS"
must to-vps "hsctl apps move --to vps" hsctl apps move --to vps
are_on e2e-vps "the apps run on the VPS"
recorded vps "apps where: the apps on the VPS, Pi-hole at home"
vps_vpn=$(vpn_address_of e2e-vps)
eventually "on the phone, every app's name leads to the VPS's VPN address" 120 names_lead_to e2e-vps
eventually "the phone opens the vault and reads the files there" 120 data_vpn vault,cloud check
out=$(listeners e2e-vps)
has "the control plane keeps 443 on the VPS's public address" "$out" "$VPS_IP:443 "
has "the front door has 443 on its VPN address" "$out" "$vps_vpn:443 "
has "Nextcloud's port is on the loopback" "$out" "127.0.0.1:8444 "
lacks "nothing listens on 443 on every address any more" "$out" "0.0.0.0:443 "
check_not "a machine that is not on the VPN can't reach Nextcloud's port" probe e2e-stub tcp $VPS_IP:8444
check "the control plane still answers at its public name" probe e2e-stub http https://$NB_DOMAIN/
eventually "the phone is connected to it" 120 phone_connected
out=$(probe e2e-vps http http://localhost:8444/)
has "on the VPS's loopback Nextcloud answers plain http, and sends the visitor on over plain http" "$out" "Location: http://localhost:8444/"
has "the LAN address says where Nextcloud went" "$(probe e2e-home http "https://$HOME_LAN_IP:8444/")" "moved to <b>vps</b>"
refused "the control plane can't leave a VPS that holds the apps" "runs on the control plane's VPS" hsctl controlplane move --to homeserver
refused "the VPS can't be destroyed while it holds the apps" "still holds an app" hsctl infra destroy aws --confirm homeserver-netbird
check "a file is added to Nextcloud on the VPS, through the phone" data_vpn cloud put "Family/added-on-the-vps-$RUNID.txt" "written while Nextcloud was on the VPS"
export EXTRA_FILES="$EXTRA_FILES,Family/added-on-the-vps-$RUNID.txt=written while Nextcloud was on the VPS"
must server-backup-vps "the VPS backs the apps up itself" server_backup e2e-vps
[ -n "$(snapshots_of vps)" ] && ok "hsctl backup list shows its snapshot (host vps, tag apps)" || fail "hsctl backup list shows its snapshot" "$(hsctl backup list 2>&1 | grep -v '^  ')"

step "8. and home again"
must home-2 "hsctl apps move --to homeserver" hsctl apps move --to homeserver
are_on e2e-home "the apps run at home, and no longer on the VPS"
check "everything is at home, the file added on the VPS included" data_lan check
eventually "the apps' names lead home" 120 names_lead_to e2e-home
eventually "the phone opens the vault and Nextcloud" 120 data_vpn vault,cloud check
eventually "the control plane has 443 on every address of the VPS again" 60 prints "0.0.0.0:443 " listeners e2e-vps
nothing_on e2e-vps "nothing of the apps is left on the VPS"
[ "$(keys_of vps)" = 0 ] && ok "the VPS's key for the backup repository is taken away" || fail "the VPS's key for the backup repository is taken away" "$(keys_of vps) keys"

step "as it started: every app at home, nothing kept elsewhere"
recorded homeserver "apps where: everything at home, no warning"
lacks "server list has no mybox" "$(hsctl server list)" "mybox"
check "the data on the LAN" data_lan check
eventually "and at the VPN names, from the phone" 120 data_vpn vault,cloud check
check "the phone is connected to the control plane" phone_connected
