#!/bin/bash
# The rig's homeserver (e2e-home): as after `hsctl install` on a new machine, nothing configured
# yet. Runs at every start of the container; only a new container (a new /repo) starts clean.
set -u
rm -f /var/run/docker.pid /var/run/docker/containerd/containerd.pid
# A new container on a volume an earlier rig used: forget that rig's containers before the daemon
# starts. Started again, they would bind-mount files of a /repo that no longer has them, and
# Docker makes a directory for every one that is missing.
[ -f /var/rig-initialized ] || rm -rf /var/lib/docker/containers/*
dockerd-entrypoint.sh dockerd >/var/log/dockerd.log 2>&1 &
for _ in $(seq 1 60); do docker info >/dev/null 2>&1 && break; sleep 1; done
if [ ! -f /var/rig-initialized ]; then
  # No containers, volumes or networks from an earlier rig (its downloaded images stay).
  docker rm -f $(docker ps -aq) >/dev/null 2>&1
  docker volume rm $(docker volume ls -q) >/dev/null 2>&1
  docker network prune -f >/dev/null 2>&1
  /sandbox/apply-images.sh /sandbox/images.env /repo >/dev/null
  # Trust the rig's test ACME server and pretend Cloudflare, and send Terraform's AWS calls to the pretend AWS.
  for d in caddy controlplane infra netbird-client; do cp /rig/overrides/$d.yml /repo/$d/docker-compose.override.yml; done
  touch /var/rig-initialized
fi
# The rig's "internet", and the home router's port forward to a control plane at home.
sh /rig/hijack.sh
iptables -t nat -A E2E -d "$E2E_HOME_WAN_IP/32" -p tcp -m tcp --dport 443 -j REDIRECT --to-ports 8449
# The backup disk: a filesystem of its own, loop-mounted at /mnt/backup.
IMG=/var/lib/rig-backup.img
[ -f "$IMG" ] || { truncate -s 12G "$IMG" && mkfs.ext4 -q -L rigbackup "$IMG"; }
# (The container's /dev is as it was when the container was made: a loop device the kernel hands
# out now — every earlier one taken, by the host's snaps say — has no node in it yet.)
mkdir -p /mnt/backup
if ! mountpoint -q /mnt/backup; then
  LOOP=$(losetup -f | cut -d" " -f1)
  [ -b "$LOOP" ] || mknod "$LOOP" b 7 "${LOOP#/dev/loop}"
  mount -o loop="$LOOP" "$IMG" /mnt/backup
fi
cd /repo
# The dashboard, started again whenever it exits (deploy.sh swaps the binary and stops it).
while :; do hsctl ui --addr :8088 >>/var/log/ui.log 2>&1; sleep 1; done
