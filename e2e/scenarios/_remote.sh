# Sourced by the scenarios: remote access with the control plane on a VPS at the pretend AWS, and
# the phone on the VPN. Both are skipped when they are already so.

control_plane_on() { prints "^The NetBird control plane $1" hsctl controlplane status; }
phone_connected() { prints "Management: Connected" on e2e-phone netbird status; }

remote_access_setup() {
  secrets
  if control_plane_on "runs on a VPS"; then ok "remote access is set up already, with the control plane on the VPS"; return; fi
  control_plane_on "runs on" && fail "the control plane is somewhere else than the VPS: start again from nothing (make e2e)"
  check "the Cloudflare token is stored" eval 'printf "%s\n" "$CF_TOKEN" | hi hsctl infra token cloudflare --file -'
  check "the AWS key is stored" eval 'printf "%s\n%s\n" "$AWS_KEY_ID" "$AWS_SECRET" | hi hsctl infra token aws --file -'
  # What a provider's key pair does at the real AWS: the VPS accepts hsctl's key as soon as there is one.
  (until h test -s infra/state/ssh/id_ed25519; do sleep 1; done; authorize e2e-vps) >/dev/null 2>&1 &
  must controlplane-setup "hsctl controlplane setup --on vps --provider aws" hsctl controlplane setup --on vps --provider aws --region eu-central-1 \
    --domain $NB_DOMAIN --app-domain $APP_DOMAIN --email "$OWNER_EMAIL" --confirm homeserver-netbird
}

# The phone: NetBird's own client image, joined with a setup key for the family group. hsctl has
# no command that makes one (a person signs in instead), so the key comes from NetBird's API,
# with hsctl's own admin token.
phone_join() {
  if running e2e-phone && phone_connected; then ok "the phone is on the VPN already"; return; fi
  docker rm -f e2e-phone >/dev/null 2>&1 || true
  ( umask 077; h sh -c '. infra/.env; A=$(sed -n "s/^NETBIRD_ADMIN_UPSTREAM=//p" caddy/.env); A=http://${A:-172.17.0.1:8450}
    G=$(wget -qO- --header "Authorization: Token $NB_PAT" $A/api/groups | sed "s/},{/\n/g" | grep "\"name\":\"family\"" | sed "s/.*\"id\":\"\([^\"]*\)\".*/\1/")
    wget -qO- --header "Authorization: Token $NB_PAT" --header "Content-Type: application/json" \
      --post-data "{\"name\":\"e2e-phone\",\"type\":\"one-off\",\"expires_in\":86400,\"auto_groups\":[\"$G\"],\"usage_limit\":1}" $A/api/setup-keys \
      | sed "s/.*\"key\":\"\([^\"]*\)\".*/\1/"' > "$RUN/phonekey" )
  [ "$(wc -c < "$RUN/phonekey")" -gt 30 ] && [ "$(wc -l < "$RUN/phonekey")" -le 1 ] || fail "a setup key for the phone, from NetBird's API" "$(head -c 300 "$RUN/phonekey")"
  docker run -d --label $LABEL --name e2e-phone --hostname phone --network $NET_WAN --ip $PHONE_IP --dns $STUB_IP \
    --cap-add NET_ADMIN --cap-add SYS_ADMIN --cap-add SYS_RESOURCE --device /dev/net/tun \
    -e SSL_CERT_FILE=/e2e/ca-bundle.crt -e NB_MANAGEMENT_URL=https://$NB_DOMAIN -e NB_SETUP_KEY="$(cat "$RUN/phonekey")" -e NB_HOSTNAME=phone \
    -v "$RUN/out:/e2e:ro" -v "$RUN/bin:/e2e-bin:ro" $NETBIRD_IMAGE >/dev/null
  eventually "the phone joins the VPN" 120 phone_connected
}

# vpn_address_of MACHINE: its NetBird address (the VPS and the servers have the client in a container).
vpn_address_of() { on "$1" sh -c "ip -4 -o addr show wt0 2>/dev/null | sed -n 's/.* inet \([0-9.]*\).*/\1/p'"; }
# name_leads_to NAME ADDRESS: on the phone, the name resolves to that address.
name_leads_to() { [ -n "$2" ] && prints "^$2\$" probe e2e-phone dns "$1"; }
