#!/bin/sh
# First boot of the control-plane VPS. cloud-init runs this once, as root. It only prepares the
# box: Docker, automatic security updates, and Docker access for the login user. hsctl copies the
# NetBird bundle over SSH afterwards and waits for this script with `cloud-init status --wait`.
set -eu
export DEBIAN_FRONTEND=noninteractive

apt-get update
apt-get install -y ca-certificates curl unattended-upgrades

# Docker from Docker's own Debian repository: Debian's packages lag behind the compose features the
# bundle uses.
install -m 0755 -d /etc/apt/keyrings
curl -fsSL https://download.docker.com/linux/debian/gpg -o /etc/apt/keyrings/docker.asc
chmod a+r /etc/apt/keyrings/docker.asc
. /etc/os-release
echo "deb [arch=$(dpkg --print-architecture) signed-by=/etc/apt/keyrings/docker.asc] https://download.docker.com/linux/debian $VERSION_CODENAME stable" \
  >/etc/apt/sources.list.d/docker.list
apt-get update
apt-get install -y docker-ce docker-ce-cli containerd.io docker-compose-plugin

# SSH takes hsctl's key and nothing else, whatever the image's default: no passwords, and root (the
# login on some images) by key only. Read before the image's own files, so it is the setting that
# counts.
if [ -d /etc/ssh/sshd_config.d ]; then
  cat >/etc/ssh/sshd_config.d/00-homeserver.conf <<'SSHD'
PasswordAuthentication no
KbdInteractiveAuthentication no
PermitEmptyPasswords no
SSHD
  if sshd -t; then systemctl reload ssh 2>/dev/null || systemctl reload sshd 2>/dev/null || true
  else rm -f /etc/ssh/sshd_config.d/00-homeserver.conf; fi
fi

# Security updates install themselves; the box reboots for one at 04:00 (UTC) if it has to. Devices
# keep their tunnels through that; only new connections wait.
cat >/etc/apt/apt.conf.d/52homeserver <<'CONF'
APT::Periodic::Update-Package-Lists "1";
APT::Periodic::Unattended-Upgrade "1";
Unattended-Upgrade::Automatic-Reboot "true";
Unattended-Upgrade::Automatic-Reboot-Time "04:00";
CONF

# A Droplet's login is root, which runs Docker as it is. An image with an ordinary login user
# (uid 1000) gets that user into the docker group instead.
login=$(getent passwd 1000 | cut -d: -f1 || true)
if [ -n "$login" ]; then
  usermod -aG docker "$login"
fi
