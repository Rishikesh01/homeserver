#!/bin/sh
# One of the rig's servers: a machine reached over SSH that runs Docker — the pretend AWS VPS
# (e2e-vps) or a machine of the operator's own (e2e-vps2). Runs at every start of the container,
# so `docker restart` is the machine's reboot: sshd and the Docker daemon come back, and whatever
# Docker restarts by itself.
apk upgrade --no-cache openssh-client-common openssh-client-default openssh-keygen >/dev/null 2>&1
apk add --no-cache openssh-server bash >/dev/null 2>&1
if ! id ubuntu >/dev/null 2>&1; then
  adduser -D -s /bin/sh ubuntu && passwd -u ubuntu >/dev/null 2>&1
  addgroup -S docker 2>/dev/null; addgroup ubuntu docker
  ln -sf /usr/local/bin/docker /usr/bin/docker
  mkdir -p /home/ubuntu/.ssh
  touch /home/ubuntu/.ssh/authorized_keys; chmod 700 /home/ubuntu/.ssh; chmod 600 /home/ubuntu/.ssh/authorized_keys
  chown -R ubuntu:ubuntu /home/ubuntu
  ssh-keygen -A >/dev/null
  sed -i 's/^AllowTcpForwarding.*/AllowTcpForwarding yes/' /etc/ssh/sshd_config
fi
/usr/sbin/sshd
sh /rig/hijack.sh

# The rig's test ACME server and pretend Cloudflare are trusted only by containers that are handed
# the test CA. hsctl writes its compose folders here itself and deletes them again, so the
# overrides that hand the CA in are put back whenever they are missing. Nothing else of the rig
# touches these folders.
arm() { # folder  override
  [ -f "$1/docker-compose.override.yml" ] && return
  mkdir -p "$1" && cp "/rig/overrides/$2.yml" "$1/docker-compose.override.yml" && chown -R ubuntu:ubuntu "$(dirname "$1")"
}
(while :; do
  arm /home/ubuntu/homeserver/controlplane controlplane
  arm /home/ubuntu/homeserver/netbird-client netbird-client
  arm /home/ubuntu/homeserver-apps/netbird-client netbird-client
  arm /home/ubuntu/homeserver-apps/front-door front-door
  sleep 0.5
done) &

rm -f /var/run/docker.pid /var/run/docker/containerd/containerd.pid
if [ ! -f /var/rig-initialized ]; then
  # Forget an earlier rig's containers before the daemon starts: started again, they would
  # bind-mount files this new machine doesn't have, and Docker makes a directory for each.
  rm -rf /var/lib/docker/containers/*
  # A new container is a new machine: nothing from an earlier rig (its downloaded images stay).
  (until docker info >/dev/null 2>&1; do sleep 1; done
   docker rm -f $(docker ps -aq) >/dev/null 2>&1
   docker volume rm $(docker volume ls -q) >/dev/null 2>&1
   docker network prune -f >/dev/null 2>&1
   touch /var/rig-initialized) &
fi
exec dockerd-entrypoint.sh dockerd
