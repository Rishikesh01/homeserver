#!/bin/bash
# Scenario: the VPN's control plane runs on a VPS, where it is in no volume of the homeserver
# (docs/remote-access.md, "Backing up a control plane on a VPS").
#
# The nightly backup fetches its database; the VPS then loses it, a setup refuses to start a new
# control plane over the empty server, and `hsctl controlplane restore` puts the backup's copy
# back — the phone, which joined before the backup, is on the VPN again without joining again. A
# backup that can't reach the VPS keeps the last copy and says so. Then hsctl's SSH key: shown,
# rotated on the VPS and on mybox (with mybox off for the first try), and put back from a saved copy.
set -euo pipefail
. "$(dirname "$0")/../lib.sh"
. "$E2E/scenarios/_remote.sh"
SCENARIO=controlplane-backup
secrets
# Whatever happens, both servers are left with their sshd.
thaw() {
  set +e
  for m in e2e-vps e2e-vps2; do on $m sh -c "pgrep sshd >/dev/null || /usr/sbin/sshd" >/dev/null 2>&1; done
  true
}
trap thaw EXIT

server_runs() { [ "$(on e2e-vps docker inspect -f '{{.State.Running}}' netbird-server 2>/dev/null)" = true ]; }
# key_blob: the public half of hsctl's key, without type and comment.
key_blob() { h cat infra/state/ssh/id_ed25519 | docker exec -i e2e-vps sh -c 'umask 077; cat > /tmp/k && ssh-keygen -y -f /tmp/k | cut -d" " -f2; rm -f /tmp/k'; }
accepts() { on "$1" grep -qF "$2" /home/ubuntu/.ssh/authorized_keys; }

step "what it starts from: the control plane on the VPS, the phone on the VPN"
remote_access_setup
phone_join
eventually "the phone opens the vault at its VPN name" 120 data_vpn vault check

step "1. a backup fetches the control plane's database from the VPS"
must backup-1 "hsctl backup run" hsctl backup run
has "it says so" "$(log_of backup-1)" "control plane: copied its data from the VPS at $VPS_IP"
check "the copy is in the backup's staging, database and certificate" h sh -c 'test -s backups/staging/controlplane/netbird/store.db && test -d backups/staging/controlplane/proxy'
eventually "the control plane runs again on the VPS after the copy" 60 server_runs
eventually "the phone is still connected" 120 phone_connected

step "2. the VPS loses the control plane's data: a setup refuses to start a new one, the restore puts the backup's back"
on e2e-vps sh -c 'cd /home/ubuntu/homeserver/controlplane && docker compose down -v' >/dev/null 2>&1
if server_runs; then fail "the control plane and its data are gone from the VPS" "$(on e2e-vps docker ps -a)"; fi
ok "the control plane and its data are gone from the VPS"
refused "hsctl controlplane setup doesn't make a new control plane over it" "hsctl controlplane restore" hsctl controlplane setup
if server_runs; then fail "and starts nothing there" "$(on e2e-vps docker ps -a)"; fi
ok "and starts nothing there"
must restore-1 "hsctl controlplane restore" hsctl controlplane restore
has "it says the control plane is back" "$(log_of restore-1)" "The control plane is back"
lacks "and made no new owner" "$(log_of restore-1)" "owner login"
eventually "the control plane runs on the VPS" 60 server_runs
eventually "the phone is on the VPN again, without joining again" 240 phone_connected
eventually "and opens the vault at its VPN name" 240 data_vpn vault check
says "hsctl controlplane status: it runs on the VPS" "The NetBird control plane runs on a VPS" hsctl controlplane status

step "3. over a control plane that holds data, the restore asks first"
refused "unconfirmed, it replaces nothing" "restore-control-plane" hsctl controlplane restore
server_runs && ok "the control plane was left running" || fail "the control plane was left running" "$(on e2e-vps docker ps -a)"
must restore-2 "typed (--confirm restore-control-plane), it goes through" hsctl controlplane restore --confirm restore-control-plane
eventually "the phone is on the VPN again" 240 phone_connected
eventually "and opens the vault at its VPN name" 240 data_vpn vault check

step "4. a backup that can't reach the VPS keeps the last copy, and ends with a problem"
before=$(h sha256sum backups/staging/controlplane/netbird/store.db)
on e2e-vps pkill sshd
if logged backup-unreachable hsctl backup run; then fail "the backup ends with a problem" "$(log_of backup-unreachable | tail -5)"; fi
ok "the backup ends with a problem"
has "it says the control plane is not freshly backed up" "$(log_of backup-unreachable)" "control plane (on the VPS at $VPS_IP) is NOT freshly backed up"
has "and that the snapshot has the last copy" "$(log_of backup-unreachable)" "as of the last backup that reached it"
has "the snapshot itself was saved" "$(log_of backup-unreachable)" "the snapshot was saved"
[ "$before" = "$(h sha256sum backups/staging/controlplane/netbird/store.db)" ] && ok "the last copy was kept as it was" || fail "the last copy was kept as it was" ""
on e2e-vps /usr/sbin/sshd
must backup-2 "with the VPS back, hsctl backup run passes" hsctl backup run

step "5. hsctl's SSH key: shown, rotated on every server, put back from a saved copy"
prints '^mybox ' hsctl server list || check "mybox is registered" hsctl server add mybox ubuntu@$VPS2_IP
authorize e2e-vps2
lacks "hsctl secrets show keeps the key itself out of its output" "$(hsctl secrets show 2>&1)" "BEGIN OPENSSH PRIVATE KEY"
says "hsctl secrets show --ssh-key prints the key" "BEGIN OPENSSH PRIVATE KEY" hsctl secrets show --ssh-key
k1=$(key_blob)
must rotate-1 "hsctl secrets rotate-ssh-key" hsctl secrets rotate-ssh-key
k2=$(key_blob)
[ -n "$k2" ] && [ "$k1" != "$k2" ] && ok "there is a new key" || fail "there is a new key" "$k1 / $k2"
for m in e2e-vps e2e-vps2; do
  accepts $m "$k2" && ! accepts $m "$k1" && ok "$m takes the new key and no longer the old one" || fail "$m takes the new key and no longer the old one" "$(on $m cat /home/ubuntu/.ssh/authorized_keys)"
done
says "mybox is reached with it" "mybox can run the apps" hsctl server check mybox
must backup-3 "and the VPS: hsctl backup run" hsctl backup run
has "which fetched the control plane" "$(log_of backup-3)" "control plane: copied its data"
# With a server off, it keeps the old key and so does hsctl.
on e2e-vps2 pkill sshd
refused "with mybox off, the rotation says it isn't finished" "run this again to finish" hsctl secrets rotate-ssh-key
k3=$(key_blob)
accepts e2e-vps "$k3" && ! accepts e2e-vps "$k2" && ok "the VPS was brought over" || fail "the VPS was brought over" "$(on e2e-vps cat /home/ubuntu/.ssh/authorized_keys)"
accepts e2e-vps2 "$k2" && ok "mybox still has the old key" || fail "mybox still has the old key" ""
on e2e-vps2 /usr/sbin/sshd
eventually "mybox, back on, is still reached (with the old key hsctl kept)" 120 hsctl server check mybox
must rotate-2 "the same command again finishes it" hsctl secrets rotate-ssh-key
has "without making another key" "$(log_of rotate-2)" "finishing the key rotation"
[ "$k3" = "$(key_blob)" ] && accepts e2e-vps2 "$k3" && ! accepts e2e-vps2 "$k2" && ok "mybox takes the new key and no longer the old one" || fail "mybox takes the new key and no longer the old one" "$(on e2e-vps2 cat /home/ubuntu/.ssh/authorized_keys)"
# A rebuilt homeserver: the key is gone, a saved copy is put back.
h sh -c 'umask 077; cp infra/state/ssh/id_ed25519 /tmp/saved-key && rm infra/state/ssh/id_ed25519'
says "hsctl infra ssh-key puts a saved copy back" "hsctl's SSH key is now" hsctl infra ssh-key --file /tmp/saved-key
h rm -f /tmp/saved-key
[ "$k3" = "$(key_blob)" ] && ok "it is the key that was saved" || fail "it is the key that was saved" ""
says "mybox is reached with it" "mybox can run the apps" hsctl server check mybox
must backup-4 "and the VPS: hsctl backup run" hsctl backup run

step "as it started"
eventually "the phone opens the vault at its VPN name" 120 data_vpn vault check
check "the data on the LAN" data_lan check
