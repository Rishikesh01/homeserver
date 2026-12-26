#!/bin/bash
# What every scenario starts from, made with hsctl's own commands as an operator would type them
# on the homeserver: the stack running, fake data in the apps, and backups in S3 storage with one
# snapshot. Each part is skipped when it is already there.
set -euo pipefail
. "$(dirname "$0")/lib.sh"
SCENARIO=base
secrets

lan_up() {
  # probe http prints the status code on a line of its own, first.
  prints '^[23][0-9][0-9]$' probe e2e-home http "https://$HOME_LAN_IP:8443/" &&
    prints '"installed":true' probe e2e-home http "https://$HOME_LAN_IP:8444/status.php" &&
    prints '^[23][0-9][0-9]$' probe e2e-home http "https://$HOME_LAN_IP:8445/admin/"
}

step "the stack: hsctl setup, hsctl up"
if ! h test -f setup.conf; then
  # setup prints the passwords it generated: kept out of the logs folder, which CI uploads.
  check "hsctl setup" eval 'hsctl setup --yes --server-ip "$HOME_LAN_IP" --pihole-dns-bind 0.0.0.0 > "$RUN/setup-output.txt" 2>&1'
  must up "hsctl up" hsctl up
fi
eventually "Vaultwarden, Nextcloud and Pi-hole answer on the LAN" 900 lan_up

step "fake data in Vaultwarden, Nextcloud and Pi-hole"
must seed "the data is put in" data_lan seed
check "and is all there, read back on the LAN" data_lan check

step "backups: an encrypted repository in S3 storage, which the homeserver and the servers both reach"
if ! h test -f backup.conf; then
  check "the storage's keys are put in .backup-env" eval 'printf "AWS_ACCESS_KEY_ID=%s\nAWS_SECRET_ACCESS_KEY=%s\n" "$S3_KEY_ID" "$S3_SECRET" | hi sh -c "umask 077 && cat > .backup-env"'
  check "hsctl backup config" eval 'printf "%s\n" "$BACKUP_PASS" | hi hsctl backup config --repo "$BACKUP_REPO" --password -'
  logged backup-init hsctl backup init || true   # config may have made the repository already
  must backup-run "hsctl backup run" hsctl backup run
fi
snaps=$(hsctl backup list | grep -o '^[0-9a-f]\{8\}' || true)
[ -n "$snaps" ] && ok "there is a snapshot" || fail "there is a snapshot" "$(hsctl backup list 2>&1)"
