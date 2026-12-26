#!/bin/bash
# Brings the rig's machines up from nothing (e2e/README.md): the pretend internet (DNS and
# Cloudflare stub, the Pebble test ACME server, the pretend AWS, S3 storage), the two servers, and the
# homeserver running the CURRENT tree's hsctl, with nothing configured yet. No hsctl command is
# run here: that is base.sh and the scenarios. Safe to run again: what is up is left alone.
set -euo pipefail
. "$(dirname "$0")/lib.sh"
for tool in docker go git tar; do command -v $tool >/dev/null || { echo "the e2e rig needs $tool on this machine" >&2; exit 1; }; done
secrets
mkdir -p "$RUN/out" "$RUN/bin" "$LOGS"

say "building: the rig's tools, hsctl from the working tree, the sandbox image"
(cd "$E2E/tools" && CGO_ENABLED=0 go build -o "$RUN/bin/" ./stub ./probe)
CGO_ENABLED=0 go build -C "$REPO/hsctl" -ldflags "-X main.version=e2e" -o "$RUN/bin/hsctl" .
if ! running e2e-home; then
  # The homeserver is the repo's own sandbox image (sandbox/Dockerfile, as `make sandbox` builds
  # it), built from a copy of the tree as git sees it: no ignored file — a real .env, Terraform
  # state, this folder's _run — gets in.
  rm -rf "$RUN/ctx" && mkdir -p "$RUN/ctx"
  (cd "$REPO" && git ls-files -z -co --exclude-standard | tar --null --ignore-failed-read -T - -cf - 2>/dev/null) | tar -C "$RUN/ctx" -xf -
  mkdir -p "$RUN/ctx/sandbox/_build" && cp "$RUN/bin/hsctl" "$RUN/ctx/sandbox/_build/hsctl"
  docker build -q -f "$RUN/ctx/sandbox/Dockerfile" -t "$SANDBOX_IMAGE" "$RUN/ctx" >/dev/null
fi

say "networks and volumes"
network() { # name subnet gateway
  docker network inspect "$1" >/dev/null 2>&1 && return
  docker network create --label $LABEL --subnet "$2" --gateway "$3" "$1" >/dev/null \
    || { echo "couldn't make the network $1 ($2). If the range is taken on this machine: E2E_LAN_SUBNET (see e2e/README.md)" >&2; exit 1; }
}
network $NET_WAN $WAN_SUBNET $WAN_GATEWAY
network $NET_LAN "$LAN_SUBNET" "$LAN_PREFIX.1"
for v in $VOLUMES; do docker volume inspect $v >/dev/null 2>&1 || docker volume create --label $LABEL $v >/dev/null; done

# fresh NAME: true when the container has to be made (again); a stopped one is removed first.
fresh() { running "$1" && return 1; docker rm -f "$1" >/dev/null 2>&1; return 0; }

say "the pretend internet: Pebble (ACME), the stub (DNS, Cloudflare, 1.1.1.1), floci (AWS, and S3 storage for the backups)"
if fresh e2e-pebble; then
  docker run -d --label $LABEL --name e2e-pebble --network $NET_WAN --ip $PEBBLE_IP -e PEBBLE_VA_NOSLEEP=1 -e PEBBLE_WFE_NONCEREJECT=0 -e PEBBLE_AUTHZREUSE=100 \
    -v "$E2E/conf:/rig:ro" $PEBBLE_IMAGE -config /rig/pebble.json -dnsserver $STUB_IP:53 >/dev/null
  # Pebble makes a new root at every start: the bundle from its last life means nothing now.
  rm -f "$RUN/out/pebble-root.pem" "$RUN/out/ca-bundle.crt"
  docker rm -f e2e-stub >/dev/null 2>&1 || true
fi
if fresh e2e-stub; then
  # It is also the rig's "anyone on the internet": a machine that is not on the VPN, whose resolver is the public DNS (itself).
  docker run -d --label $LABEL --name e2e-stub --network $NET_WAN --ip $STUB_IP --dns $STUB_IP -e ZONE=$ZONE -e SELF_IP=$STUB_IP -e PEBBLE=$PEBBLE_IP -e FLOCI=$FLOCI_IP \
    -v "$RUN/bin:/e2e-bin:ro" -v "$RUN/out:/out" -v "$RUN/out:/e2e:ro" $ALPINE_IMAGE /e2e-bin/stub >/dev/null
fi
fresh e2e-floci && docker run -d --label $LABEL --name e2e-floci --network $NET_WAN --ip $FLOCI_IP $FLOCI_IMAGE >/dev/null
# The backups' S3 storage. A new homeserver starts with storage that holds nothing: the last
# one's repository opens with a password nobody has any more.
running e2e-home || docker rm -f -v e2e-s3 >/dev/null 2>&1 || true
fresh e2e-s3 && docker run -d --label $LABEL --name e2e-s3 --network $NET_WAN --ip $S3_IP -e FLOCI_STORAGE_MODE=persistent $FLOCI_IMAGE >/dev/null
wait_for "the stub's CA bundle" 120 test -s "$RUN/out/ca-bundle.crt"

say "the servers: e2e-vps ($VPS_IP, the pretend AWS VPS) and e2e-vps2 ($VPS2_IP, a machine of the operator's own)"
server() { # name hostname ip volume
  fresh "$1" || return 0
  docker run -d --label $LABEL --privileged --name "$1" --hostname "$2" --network $NET_WAN --ip "$3" --dns $STUB_IP -e DOCKER_TLS_CERTDIR= \
    -v "$RUN/out:/e2e:ro" -v "$RUN/bin:/e2e-bin:ro" -v "$E2E/conf:/rig:ro" -v "$4:/var/lib/docker" --entrypoint sh $SERVER_IMAGE /rig/server-init.sh >/dev/null
}
server e2e-vps vps $VPS_IP e2e-vps-data
server e2e-vps2 mybox $VPS2_IP e2e-vps2-data

say "the homeserver: e2e-home (LAN $HOME_LAN_IP, public $HOME_WAN_IP)"
if fresh e2e-home; then
  # A new homeserver has no records anywhere: the zone starts empty, and nothing is remembered of the last one.
  rm -f "$RUN/out/stub-records.json" "$RUN/app-passwords.env"; docker restart e2e-stub >/dev/null
  publish=(); [ "$DASH_PORT" = none ] || publish=(-p "127.0.0.1:$DASH_PORT:8088")
  docker create --label $LABEL --privileged --name e2e-home --hostname homeserver --network $NET_LAN --ip "$HOME_LAN_IP" --dns $STUB_IP "${publish[@]}" \
    -e ACCESS_HOST="$HOME_LAN_IP" -e HSCTL_UI_PASSWORD="$UI_PASS" -e SSL_CERT_FILE=/e2e/ca-bundle.crt -e E2E_HOME_WAN_IP=$HOME_WAN_IP \
    -v "$RUN/out:/e2e:ro" -v "$RUN/bin:/e2e-bin:ro" -v "$E2E/conf:/rig:ro" -v e2e-home-data:/var/lib/docker \
    --entrypoint /bin/bash "$SANDBOX_IMAGE" /rig/home-entry.sh >/dev/null
  docker network connect --ip $HOME_WAN_IP $NET_WAN e2e-home
  docker start e2e-home >/dev/null
  # Terraform's provider plugins are big: start from this checkout's cache of them, when it has one.
  if [ -d "$REPO/infra/state/plugins/registry.terraform.io" ]; then
    docker exec e2e-home mkdir -p /repo/infra/state/plugins
    tar -C "$REPO/infra/state/plugins" -cf - registry.terraform.io | docker exec -i e2e-home tar -C /repo/infra/state/plugins -xf - --no-same-owner
  fi
fi
ready() { on "$1" docker info && on "$1" pgrep sshd && on "$1" test -f /var/rig-initialized; }
wait_for "the servers' sshd and Docker" 300 eval 'ready e2e-vps && ready e2e-vps2'
wait_for "the homeserver's dashboard" 300 probe e2e-home http http://127.0.0.1:8088/login
wait_for "the S3 storage" 120 probe e2e-home tcp $S3_IP:4566
docker ps --filter label=$LABEL --format '{{.Names}}\t{{.Status}}' | sort
[ "$DASH_PORT" = none ] || echo "the homeserver's dashboard: http://127.0.0.1:$DASH_PORT/  (admin; the password is UI_PASS in e2e/_run/secrets.env)"
