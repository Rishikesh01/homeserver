#!/bin/bash
# Scenario: moving an app to another server and back (docs/moving-apps.md).
#
# Vaultwarden goes to "mybox", a machine of the operator's own; Nextcloud goes to the control
# plane's VPS. On the way: what is refused and why, who can reach the app and who can't, the
# homeserver switched off, backups of an app that is away, a server that reboots, older data
# chosen by snapshot, a move that is interrupted. It ends as it started: every app at home.
set -euo pipefail
. "$(dirname "$0")/../lib.sh"
. "$E2E/scenarios/_remote.sh"
SCENARIO=move-app
secrets
# Whatever happens, nothing of the rig is left frozen or without its sshd.
thaw() {
  set +e
  docker unpause e2e-home >/dev/null 2>&1
  docker start e2e-vps2 >/dev/null 2>&1
  on e2e-vps2 sh -c "pgrep sshd >/dev/null || /usr/sbin/sshd" >/dev/null 2>&1
  true
}
trap thaw EXIT

VAULT=vault.$APP_DOMAIN CLOUD=cloud.$APP_DOMAIN
ADDED="Added on mybox:bob:pretend-login-added-on-mybox"   # a login written while the vault is away
ADDED_FILE="Family/added-on-the-vps.txt=written while Nextcloud was on the VPS"
home_vpn() { hsctl controlplane status | sed -n "s/.*this server's VPN address: *//p"; }
listeners() { on "$1" netstat -lnt; }
where() { hsctl apps where | grep "^$1 "; }
# old_copy_gone APP: the app's stopped copy is deleted, wherever it is kept.
old_copy_gone() { says "the old copy of $1 is deleted" "Deleted" hsctl apps remove-old "$1" --confirm "$1"; }

step "what it starts from: remote access with the control plane on the VPS, the phone on the VPN, every app at home"
remote_access_setup
phone_join
[ -z "$(hsctl apps where | awk 'NR>1 && $2 != "homeserver"')" ] || fail "every app runs at home" "$(hsctl apps where)"
ok "every app runs at home"
# On a rig that was used before, mybox is as an operator finds a machine: unknown to hsctl, and not letting it in.
if prints '^mybox ' hsctl server list; then hsctl server remove mybox >/dev/null; fi
on e2e-vps2 sh -c ': > /home/ubuntu/.ssh/authorized_keys'
eventually "the phone opens the vault and Nextcloud at their VPN names" 120 data_vpn vault,cloud check

step "1. a server has to be registered, and to have a Cloudflare token of its own"
refused "a move to a server nobody registered is refused" "there's no server called mybox" hsctl apps move vaultwarden --to mybox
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
says "with the key in place, server check finds the machine fit" "mybox can run an app" hsctl server check mybox
out=$(hsctl server list)
has "server list shows mybox" "$out" "ubuntu@$VPS2_IP"
has "and offers the control plane's VPS" "$out" "can take apps too, as: vps"
if prints 'tokens stored:.*cloudflare-servers' hsctl controlplane status; then
  ok "(the token for other servers is stored already: its refusals are not checked on a rig that was used before)"
else
  refused "a move is refused without a Cloudflare token for other servers" "Cloudflare API token of that server's own" hsctl apps move vaultwarden --to mybox
  refused "this server's own token is not accepted as that token" "this server's own Cloudflare token" eval 'printf "%s\n" "$CF_TOKEN" | hi hsctl infra token cloudflare-servers --file -'
  says "a token of its own is stored" "Stored the cloudflare-servers token" eval 'printf "%s\n" "$CF_SERVERS_TOKEN" | hi hsctl infra token cloudflare-servers --file -'
fi

step "2. Vaultwarden moves to mybox"
must vault-to-mybox "hsctl apps move vaultwarden --to mybox" hsctl apps move vaultwarden --to mybox
log=$(log_of vault-to-mybox)
# The order is what keeps the data whole: stopped, then backed up, then restored there, then the name.
line() { grep -n -m1 -e "$1" <<<"$log" | cut -d: -f1; }
stopped=$(line '^== stopping vaultwarden on this server'); backed=$(line '^== a backup of vaultwarden')
there=$(line '^== vaultwarden on mybox'); named=$(line "^== vaultwarden's name follows it")
[ "${stopped:-0}" -gt 0 ] && [ "$stopped" -lt "${backed:-0}" ] && [ "$backed" -lt "${there:-0}" ] && [ "$there" -lt "${named:-0}" ] \
  && ok "it was stopped, backed up, restored on mybox, and only then given its name there" \
  || fail "stopped, backed up, restored, named — in that order" "$(grep '^== ' <<<"$log")"
mybox_vpn=$(vpn_address_of e2e-vps2)
[ -n "$mybox_vpn" ] && ok "mybox is on the VPN ($mybox_vpn)" || fail "mybox is on the VPN" "$(on e2e-vps2 ip -4 -o addr)"
eventually "on the phone, $VAULT leads to mybox" 120 name_leads_to $VAULT "$mybox_vpn"
check "the phone opens it, with a certificate it trusts, and every login decrypts" data_vpn vault check
out=$(listeners e2e-vps2)
has "mybox serves 443 on its VPN address" "$out" "$mybox_vpn:443 "
has "and the app's own port on its loopback" "$out" "127.0.0.1:8443 "
lacks "nothing on mybox listens on 443 on every address" "$out" "0.0.0.0:443 "
lacks "nor on the app's port" "$out" "0.0.0.0:8443 "
check_not "a machine that is not on the VPN can't reach 443 on mybox" probe e2e-stub tcp $VPS2_IP:443
check_not "nor the app's port" probe e2e-stub tcp $VPS2_IP:8443
out=$(probe e2e-home http "https://$HOME_LAN_IP:8443/")
has "the app's LAN address answers 503" "$(head -1 <<<"$out")" "503"
has "with a page that says where it went" "$out" "moved to <b>mybox</b>"
has "apps where shows it on mybox, its old copy at home" "$(where vaultwarden | tr -s ' ')" "vaultwarden mybox https://$VAULT mybox ($mybox_vpn) homeserver"

step "3. it works with the homeserver switched off"
docker pause e2e-home >/dev/null
docker restart e2e-phone >/dev/null   # a device that connects anew, with no homeserver anywhere
eventually "the phone connects to the VPN" 90 phone_connected
eventually "and opens the vault on mybox" 90 data_vpn vault check
# A frozen machine's kernel still accepts connections: what shows it is off is that no page comes back.
check_not "the dashboard, which is on the homeserver, doesn't answer" docker exec -e PROBE_TIMEOUT=10 e2e-phone /e2e-bin/probe http https://dash.$APP_DOMAIN/
docker unpause e2e-home >/dev/null
eventually "with the homeserver back, the phone reaches the dashboard again" 120 probe e2e-phone http https://dash.$APP_DOMAIN/

step "4. backups keep covering an app that is away"
check "a login is added to the vault on mybox, through the phone" data_vpn vault add "Added on mybox" bob pretend-login-added-on-mybox
export EXTRA="$ADDED"
must backup-away "hsctl backup run" hsctl backup run
has "the backup fetched the vault's data from mybox" "$(log_of backup-away)" "fetched vaultwarden_vw-data from mybox"
docker stop -t 20 e2e-vps2 >/dev/null
if logged backup-mybox-off hsctl backup run; then fail "with mybox off, hsctl backup run fails" "$(log_of backup-mybox-off | tail -5)"; fi
ok "with mybox off, hsctl backup run fails"
has "it says the vault is not freshly backed up" "$(log_of backup-mybox-off)" "vaultwarden (on mybox) is NOT freshly backed up"
has "and that old snapshots were kept" "$(log_of backup-mybox-off)" "old snapshots were NOT pruned"

step "7. mybox comes back from being off (a reboot): the app, the VPN client and the front door return by themselves"
docker start e2e-vps2 >/dev/null
eventually "the phone opens the vault again, the added login included" 120 data_vpn vault check
for c in vaultwarden netbird-client homeserver-front-door; do
  says "$c runs on mybox" true on e2e-vps2 docker inspect -f '{{.State.Running}}' $c
done
eventually "hsctl reaches mybox again" 120 hsctl server check mybox
must backup-back "hsctl backup run succeeds again" hsctl backup run

step "5. Nextcloud moves to the control plane's VPS"
must cloud-to-vps "hsctl apps move nextcloud --to vps" hsctl apps move nextcloud --to vps
vps_vpn=$(vpn_address_of e2e-vps)
eventually "on the phone, $CLOUD leads to the VPS's VPN address" 120 name_leads_to $CLOUD "$vps_vpn"
eventually "the phone reads the files there" 120 data_vpn cloud check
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
refused "the control plane can't leave a VPS that holds an app" "nextcloud runs on the control plane's VPS" hsctl controlplane move --to homeserver
refused "the VPS can't be destroyed while it holds an app" "still holds an app" hsctl infra destroy aws --confirm homeserver-netbird
check "a file is added to Nextcloud on the VPS, through the phone" data_vpn cloud put "${ADDED_FILE%%=*}" "${ADDED_FILE#*=}"
export EXTRA_FILES="$ADDED_FILE"

step "6. back home"
refused "Pi-hole can't be moved at all" "pihole can't be moved" hsctl apps move pihole --to mybox
# --latest restores the newest snapshot without fetching: that the login added on mybox is in it
# shows the backup of step 4 (and every one since) really held the data from mybox.
must vault-home "hsctl apps move vaultwarden --to homeserver --latest" hsctl apps move vaultwarden --to homeserver --latest
check "the vault at home has the login that was added on mybox" eval 'ONLY=vault data_lan check'
eventually "the phone is led to the homeserver for it" 120 name_leads_to $VAULT "$(home_vpn)"
check "and opens it there" data_vpn vault check
must cloud-home "hsctl apps move nextcloud --to homeserver" hsctl apps move nextcloud --to homeserver
has "its data as it is today was fetched from the VPS" "$(log_of cloud-home)" "fetched nextcloud_nc-data from vps"
check "everything is at home, the file added on the VPS included" data_lan check
eventually "the phone opens both at their names" 120 data_vpn vault,cloud check
eventually "the control plane has 443 on every address of the VPS again" 60 prints "0.0.0.0:443 " listeners e2e-vps
has "apps where: the vault at home, its old copy on mybox" "$(where vaultwarden | tr -s ' ')" "vaultwarden homeserver https://$VAULT homeserver ($(home_vpn)) mybox"
has "apps where: Nextcloud at home, its old copy on the VPS" "$(where nextcloud | tr -s ' ')" "nextcloud homeserver https://$CLOUD homeserver ($(home_vpn)) vps"
refused "a server that keeps an old copy can't be removed" "still in use" hsctl server remove mybox
refused "remove-old wants the app's name typed" "--confirm vaultwarden" hsctl apps remove-old vaultwarden
refused "and not another name" "--confirm vaultwarden" hsctl apps remove-old vaultwarden --confirm nextcloud
old_copy_gone vaultwarden
out=$(on e2e-vps2 sh -c 'docker ps -a --format "{{.Names}}"; docker volume ls -q; ls /home/ubuntu/homeserver-apps 2>/dev/null; true')
lacks "nothing of the vault is left on mybox: container, volume or folder" "$out" "vaultwarden"
old_copy_gone nextcloud
lacks "nothing of Nextcloud is left on the VPS" "$(on e2e-vps sh -c 'docker ps -a --format "{{.Names}}"; docker volume ls -q')" "nextcloud"
says "server remove forgets mybox" "Removed mybox" hsctl server remove mybox
lacks "server list no longer has it" "$(hsctl server list)" "ubuntu@$VPS2_IP"

step "6. older data, chosen by snapshot"
first=$(cat "$RUN/first-snapshot")
check "mybox is registered again" hsctl server add mybox ubuntu@$VPS2_IP
says "the first snapshot ($first), from before the login was added, is still there" "$first" hsctl backup list
must vault-snapshot "hsctl apps move vaultwarden --to mybox --snapshot $first" hsctl apps move vaultwarden --to mybox --snapshot "$first"
has "the move says that what was written since is not part of it" "$(log_of vault-snapshot)" "is NOT part of this move"
eventually "the vault on mybox is as it was then: without the added login" 120 eval 'EXTRA= ABSENT="Added on mybox" data_vpn vault check'
must vault-home-2 "hsctl apps move vaultwarden --to homeserver --latest" hsctl apps move vaultwarden --to homeserver --latest
eventually "back from the newest snapshot, the added login is there again" 120 data_vpn vault check
old_copy_gone vaultwarden

step "6. a move that is interrupted: mybox stops answering SSH while the app is on its way"
: > "$LOGS/$SCENARIO/vault-interrupted.log"
( for _ in $(seq 1 1500); do grep -q '^== a backup of vaultwarden' "$LOGS/$SCENARIO/vault-interrupted.log" && break; sleep 0.2; done; on e2e-vps2 pkill sshd ) &
if hsctl apps move vaultwarden --to mybox >> "$LOGS/$SCENARIO/vault-interrupted.log" 2>&1; then fail "the move fails" "$(log_of vault-interrupted | tail -5)"; fi
wait
ok "the move fails"
has "it says the app runs at home again" "$(log_of vault-interrupted)" "vaultwarden is running on this server again, as before"
has "apps where has it at home" "$(where vaultwarden | tr -s ' ')" "vaultwarden homeserver https://$VAULT homeserver"
check "it runs at home with all its data" eval 'ONLY=vault data_lan check'
check "and its name still leads there" data_vpn vault check
on e2e-vps2 /usr/sbin/sshd
must vault-again "run again once mybox answers, the same move goes through" hsctl apps move vaultwarden --to mybox
eventually "the phone opens the vault on mybox" 120 data_vpn vault check

step "as it started: every app at home, nothing kept elsewhere"
must vault-home-3 "hsctl apps move vaultwarden --to homeserver" hsctl apps move vaultwarden --to homeserver
old_copy_gone vaultwarden
out=$(hsctl apps where)
[ -z "$(awk 'NR>1 && ($2 != "homeserver" || $0 ~ /mybox|vps/)' <<<"$out")" ] && ok "apps where: everything at home, no old copy anywhere" || fail "apps where: everything at home, no old copy anywhere" "$out"
lacks "mybox holds nothing" "$(hsctl server list | grep '^mybox ')" "vaultwarden"
check "the data on the LAN" data_lan check
eventually "and at the VPN names, from the phone" 120 data_vpn vault,cloud check
check "the phone is connected to the control plane" phone_connected
