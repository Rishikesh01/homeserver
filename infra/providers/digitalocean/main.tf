# The DigitalOcean provider for the control plane's VPS (see ../README.md for what a provider has
# to offer): a Droplet with a reserved IP and a cloud firewall that opens only what devices need.
#
# The box holds no tokens and no hsctl: hsctl on the homeserver creates it here, then copies the
# control-plane bundle onto it over SSH.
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

resource "digitalocean_tag" "hsctl" {
  name = "managed-by-hsctl"
}

resource "digitalocean_ssh_key" "hsctl" {
  name       = "${var.name}-hsctl"
  public_key = var.ssh_public_key
}

resource "digitalocean_droplet" "control_plane" {
  name      = var.name
  region    = var.region
  size      = var.plan
  image     = var.image
  ssh_keys  = [digitalocean_ssh_key.hsctl.fingerprint]
  user_data = file("${path.module}/launch.sh")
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
# reached over the VPN only.
resource "digitalocean_firewall" "control_plane" {
  name        = "${var.name}-firewall"
  droplet_ids = [digitalocean_droplet.control_plane.id]

  # NetBird's public listener: device connections, relay over WebSocket, login pages.
  inbound_rule {
    protocol         = "tcp"
    port_range       = "443"
    source_addresses = ["0.0.0.0/0"]
  }

  # STUN, so devices learn their public address and can connect directly.
  inbound_rule {
    protocol         = "udp"
    port_range       = "3478"
    source_addresses = ["0.0.0.0/0"]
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
