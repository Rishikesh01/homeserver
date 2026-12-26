# The DigitalOcean provider (see ../README.md for what a provider has to offer): a Droplet with a
# reserved IP and a cloud firewall that opens only what is needed. It makes the control plane's VPS
# (role control-plane), or a server hsctl moves apps to (role apps), which opens nothing to the
# internet: its apps are reached over the VPN only.
#
# The box holds no tokens and no hsctl: hsctl on the homeserver creates it here, then copies the
# control-plane bundle or the apps onto it over SSH.
#
# Auth: DIGITALOCEAN_TOKEN, a personal access token scoped to droplet, reserved_ip, firewall,
# ssh_key and tag.

terraform {
  required_version = ">= 1.10"
  required_providers {
    digitalocean = {
      source  = "digitalocean/digitalocean"
      version = "2.109.0"
    }
  }
  backend "local" {}
}

provider "digitalocean" {}

variable "region" {
  description = "The datacenter, e.g. fra1. Pick one near home: relayed traffic goes through it."
  type        = string
}

variable "name" {
  description = "The Droplet's name."
  type        = string
  default     = "homeserver-netbird"

  validation {
    condition     = can(regex("^[A-Za-z0-9][A-Za-z0-9.-]{0,62}$", var.name))
    error_message = "The name may hold letters, digits, '.' and '-', up to 63 characters."
  }
}

variable "role" {
  description = "What the server is for: control-plane (NetBird's public listener, so 443/tcp and 3478/udp are open to everyone) or apps (a server hsctl moves apps to: only SSH from the homeserver is open)."
  type        = string
  default     = "control-plane"

  validation {
    condition     = contains(["control-plane", "apps"], var.role)
    error_message = "role is control-plane or apps."
  }
}

variable "plan" {
  description = "The Droplet size. s-1vcpu-2gb: 1 vCPU, 2 GB, 50 GB disk, 2 TB transfer."
  type        = string
  default     = "s-1vcpu-2gb"
}

variable "image" {
  description = "The operating system image. launch.sh expects Debian."
  type        = string
  default     = "debian-12-x64"

  validation {
    condition     = startswith(var.image, "debian-")
    error_message = "launch.sh installs Docker from Docker's Debian repository, so the image must be Debian."
  }
}

variable "ssh_public_key" {
  description = "The public half of hsctl's SSH key for this box (OpenSSH format)."
  type        = string

  validation {
    condition     = can(regex("^(ssh-ed25519|ecdsa-sha2-nistp256|ssh-rsa) [A-Za-z0-9+/=]+", var.ssh_public_key))
    error_message = "ssh_public_key must be an OpenSSH public key."
  }
}

variable "ssh_from" {
  description = "The addresses allowed to SSH in: the homeserver's current public IP as a /32."
  type        = list(string)

  # Never empty and never everyone: a firewall rule without sources would be rejected, and one
  # open to the internet is what this variable exists to prevent.
  validation {
    condition     = length(var.ssh_from) > 0 && alltrue([for c in var.ssh_from : can(cidrnetmask(c)) && !startswith(c, "0.0.0.0/")])
    error_message = "ssh_from must list at least one IPv4 CIDR, and never the whole internet."
  }
}

locals {
  control_plane = var.role == "control-plane"
  # An app server's tag is its own: deleting one server never takes the tag off another.
  tag = local.control_plane ? "managed-by-hsctl" : "managed-by-hsctl-${var.name}"
  # DigitalOcean takes a public key only once per account, and the control plane's server (or
  # another app server) may hold hsctl's already: an app server gets the key from its first-boot
  # script instead of a key record here.
  first_boot = local.control_plane ? file("${path.module}/launch.sh") : join("\n", [
    templatefile("${path.module}/apps-key.sh.tftpl", { ssh_public_key = var.ssh_public_key }),
    file("${path.module}/launch.sh"),
  ])
}

resource "digitalocean_tag" "hsctl" {
  name = local.tag
}

resource "digitalocean_ssh_key" "hsctl" {
  count      = local.control_plane ? 1 : 0
  name       = "${var.name}-hsctl"
  public_key = var.ssh_public_key
}

# The key record was a single resource before app servers: the control plane's state keeps it.
moved {
  from = digitalocean_ssh_key.hsctl
  to   = digitalocean_ssh_key.hsctl[0]
}

resource "digitalocean_droplet" "control_plane" {
  name      = var.name
  region    = var.region
  size      = var.plan
  image     = var.image
  ssh_keys  = digitalocean_ssh_key.hsctl[*].fingerprint
  user_data = local.first_boot
  tags      = [digitalocean_tag.hsctl.id]
  # IPv4 only: the public record is an A record, and nothing should listen where it isn't asked to.
  ipv6 = false

  lifecycle {
    # DigitalOcean can only apply these by replacing the Droplet, which would wipe the control
    # plane. launch.sh only runs at first boot anyway, and a new key is installed over SSH.
    ignore_changes = [user_data, ssh_keys, image]
  }
}

# A reserved IP survives the Droplet being replaced, so the public record rarely has to change.
# DigitalOcean doesn't charge for it while it's assigned.
resource "digitalocean_reserved_ip" "control_plane" {
  region = var.region
}

resource "digitalocean_reserved_ip_assignment" "control_plane" {
  ip_address = digitalocean_reserved_ip.control_plane.ip_address
  droplet_id = digitalocean_droplet.control_plane.id
}

# The whole inbound firewall: anything not listed is closed. Never 8450: the admin listener is
# reached over the VPN only. (The resources keep the names they had when the control plane was all
# this made: renamed, Terraform would make an existing server anew.)
resource "digitalocean_firewall" "control_plane" {
  name        = "${var.name}-firewall"
  droplet_ids = [digitalocean_droplet.control_plane.id]

  # The control plane only: NetBird's public listener (device connections, relay over WebSocket,
  # login pages) on 443/tcp, and STUN on 3478/udp, so devices learn their public address and can
  # connect directly. An app server answers over the VPN alone, which needs nothing open here.
  dynamic "inbound_rule" {
    for_each = local.control_plane ? { tcp = "443", udp = "3478" } : {}
    content {
      protocol         = inbound_rule.key
      port_range       = inbound_rule.value
      source_addresses = ["0.0.0.0/0"]
    }
  }

  # SSH for hsctl, from the homeserver only. The break-glass way in when the homeserver is down is
  # the Droplet's recovery console in DigitalOcean's control panel.
  inbound_rule {
    protocol         = "tcp"
    port_range       = "22"
    source_addresses = var.ssh_from
  }

  # Outbound is unrestricted: package updates, image pulls, Let's Encrypt, and relayed traffic.
  outbound_rule {
    protocol              = "tcp"
    port_range            = "1-65535"
    destination_addresses = ["0.0.0.0/0", "::/0"]
  }
  outbound_rule {
    protocol              = "udp"
    port_range            = "1-65535"
    destination_addresses = ["0.0.0.0/0", "::/0"]
  }
  outbound_rule {
    protocol              = "icmp"
    destination_addresses = ["0.0.0.0/0", "::/0"]
  }
}

output "ipv4" {
  description = "The reserved IP: what the public record points at."
  value       = digitalocean_reserved_ip.control_plane.ip_address
}

output "ssh_user" {
  description = "The login user hsctl's key is installed for."
  value       = "root"
}

output "name" {
  value = digitalocean_droplet.control_plane.name
}
