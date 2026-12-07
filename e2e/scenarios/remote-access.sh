#!/bin/bash
# Scenario: remote access (docs/remote-access-setup.md, docs/remote-access-move.md).
#
# The control plane is set up on a VPS at the pretend AWS; a phone joins and opens the apps at
# their VPN names; then the control plane moves to the homeserver and back to the VPS, and the
# phone, which is told nothing, keeps its place on the VPN through both.
set -euo pipefail
. "$(dirname "$0")/../lib.sh"
. "$E2E/scenarios/_remote.sh"
SCENARIO=remote-access

# public_name_leads_to ADDRESS: what anyone on the internet gets for the control plane's name.
public_name_leads_to() { prints "^$1\$" probe e2e-stub dns $NB_DOMAIN; }
phone_opens() { probe e2e-phone http "https://$1.$APP_DOMAIN/"; }
# phone_follows: after the control plane moved, the phone is connected to it again and opens the
# apps. NetBird's client keeps the control plane's old address from its own DNS cache for some
# minutes (docs/remote-access-move.md says to allow ten), so by default the phone does what a
# person who doesn't want to wait does: it turns the VPN off and on. With E2E_SLOW=1 the phone is
# told nothing, and the scenario waits until it has noticed by itself.
phone_follows() {
  if [ -n "${E2E_SLOW:-}" ]; then
    eventually "the phone, told nothing, is connected to the control plane again" 900 phone_connected
  else
    docker restart e2e-phone >/dev/null   # its identity is kept: it is the same device
    eventually "the phone, its VPN turned off and on, is connected to the control plane again" 90 phone_connected
  fi
  eventually "and still opens the apps" 90 data_vpn vault,cloud check
}

step "remote access is set up, with the control plane on a VPS at the pretend AWS"
remote_access_setup
out=$(hsctl controlplane status)
has "controlplane status: it runs on a VPS" "$out" "The NetBird control plane runs on a VPS."
has "the VPS is the one the provider made" "$out" "$VPS_IP (AWS Lightsail, eu-central-1"
has "this server's own client is connected to it" "$out" "connected to the control plane"
check "the public name leads to the VPS" public_name_leads_to $VPS_IP
check "and answers there with a certificate from the (test) public CA" probe e2e-stub http https://$NB_DOMAIN/
says "the control plane's containers run on the VPS" netbird-server on e2e-vps docker ps --format '{{.Names}}'
lacks "and not on the homeserver" "$(h docker ps --format '{{.Names}}')" "netbird-server"

step "a phone joins and opens the apps at their VPN names"
phone_join
for n in dash vault cloud; do
  eventually "the phone opens https://$n.$APP_DOMAIN with a certificate it trusts" 120 phone_opens $n
done
check "the vault's logins decrypt and Nextcloud's files match, read through the phone" data_vpn vault,cloud check
check_not "a machine that is not on the VPN gets nothing at an app's name" probe e2e-stub http https://vault.$APP_DOMAIN/

step "the control plane moves to the homeserver"
must move-home "hsctl controlplane move --to homeserver" hsctl controlplane move --to homeserver
out=$(hsctl controlplane status)
has "controlplane status: it runs on this server" "$out" "The NetBird control plane runs on this server."
has "the copy on the VPS is kept, stopped" "$out" "That copy is stopped and kept"
check "the public name leads to the homeserver's public address" public_name_leads_to $HOME_WAN_IP
eventually "and answers there with a certificate from the public CA" 120 probe e2e-stub http https://$NB_DOMAIN/
says "the control plane's containers run on the homeserver" netbird-server h docker ps --format '{{.Names}}'
lacks "and no longer on the VPS" "$(on e2e-vps docker ps --format '{{.Names}}')" "netbird-server"
phone_follows

step "and back to the VPS"
must move-vps "hsctl controlplane move --to vps" hsctl controlplane move --to vps
out=$(hsctl controlplane status)
has "controlplane status: it runs on a VPS" "$out" "The NetBird control plane runs on a VPS."
check "the public name leads to the VPS again" public_name_leads_to $VPS_IP
eventually "and answers there" 120 probe e2e-stub http https://$NB_DOMAIN/
phone_follows

step "the stopped copy left on the homeserver is deleted"
refused "remove-old wants the old place's name typed" "--confirm homeserver" hsctl controlplane remove-old
must remove-old "hsctl controlplane remove-old --confirm homeserver" hsctl controlplane remove-old --confirm homeserver
lacks "controlplane status no longer speaks of a kept copy" "$(hsctl controlplane status)" "stopped and kept"
check "the data is whole on the LAN too" data_lan check
