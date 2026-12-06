# The AWS provider for the control plane's VPS (see ../README.md for what a provider has to offer):
# the VPS the NetBird control plane runs on when it isn't on the homeserver, as an AWS Lightsail
# instance with a static IP and a firewall that opens only what devices need. Lightsail rather
# than EC2: a fixed monthly price that includes the public IPv4 and a data-transfer allowance (3 TB
# on the default plan), which matters because relayed VPN traffic flows through this box.
#
# The box holds no tokens and no hsctl: hsctl on the homeserver creates it here, then copies the
# control-plane bundle onto it over SSH.
#
# Auth: AWS_ACCESS_KEY_ID and AWS_SECRET_ACCESS_KEY of an IAM user limited to Lightsail.

terraform {
  required_version = ">= 1.10"
  required_providers {
    aws = {
      source  = "hashicorp/aws"
      version = "6.73.0"
    }
  }
  backend "local" {}
}

provider "aws" {
  region = var.region

  default_tags {
    tags = { managed-by = "hsctl" }
  }
}

variable "region" {
  description = "The AWS region, e.g. eu-central-1. Pick one near home: relayed traffic goes through it."
  type        = string
}

variable "availability_zone" {
  description = "The zone within the region; empty means the region's first (<region>a)."
  type        = string
  default     = ""
}

variable "name" {
  description = "The instance's name in Lightsail."
  type        = string
  default     = "homeserver-netbird"

  validation {
    condition     = can(regex("^[A-Za-z0-9][A-Za-z0-9_.-]{0,62}$", var.name))
    error_message = "The name may hold letters, digits, '_', '.' and '-', up to 63 characters."
  }
}

variable "plan" {
  description = "The Lightsail plan. small_3_0: 2 vCPU, 2 GB, 60 GB disk, 3 TB transfer, public IPv4."
  type        = string
  default     = "small_3_0"
}

variable "blueprint" {
  description = "The operating system image. launch.sh expects Debian."
  type        = string
  default     = "debian_12"

  validation {
    condition     = startswith(var.blueprint, "debian_")
    error_message = "launch.sh installs Docker from Docker's Debian repository, so the blueprint must be Debian."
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

  # Never empty, so the SSH rule can't fall back to Lightsail's open-to-everyone default.
  validation {
    condition     = length(var.ssh_from) > 0 && alltrue([for c in var.ssh_from : can(cidrnetmask(c)) && !startswith(c, "0.0.0.0/")])
    error_message = "ssh_from must list at least one IPv4 CIDR, and never the whole internet."
  }
}

locals {
  availability_zone = var.availability_zone != "" ? var.availability_zone : "${var.region}a"
}

resource "aws_lightsail_key_pair" "hsctl" {
  name       = "${var.name}-hsctl"
  public_key = var.ssh_public_key
}

resource "aws_lightsail_instance" "control_plane" {
  name              = var.name
  availability_zone = local.availability_zone
  blueprint_id      = var.blueprint
  bundle_id         = var.plan
  key_pair_name     = aws_lightsail_key_pair.hsctl.name
  # IPv4 only: the public record is an A record, and nothing should listen where it isn't asked to.
  ip_address_type = "ipv4"
  user_data       = file("${path.module}/launch.sh")

  lifecycle {
    # Lightsail can only apply these by replacing the server, which would wipe the control plane.
    # launch.sh only runs at first boot anyway, and a new key is installed over SSH.
    ignore_changes = [user_data, key_pair_name]
  }
}

# A static IP survives the instance being replaced, so the public record rarely has to change.
# Lightsail doesn't charge for it while it's attached.
resource "aws_lightsail_static_ip" "control_plane" {
  name = "${var.name}-ip"
}

resource "aws_lightsail_static_ip_attachment" "control_plane" {
  static_ip_name = aws_lightsail_static_ip.control_plane.name
  instance_name  = aws_lightsail_instance.control_plane.name
}

# The whole firewall: anything not listed is closed, including the 22 and 80 Lightsail opens by
# default. Never 8450: the admin listener is reached over the VPN only.
resource "aws_lightsail_instance_public_ports" "control_plane" {
  instance_name = aws_lightsail_instance.control_plane.name

  # NetBird's public listener: device connections, relay over WebSocket, login pages.
  port_info {
    protocol  = "tcp"
    from_port = 443
    to_port   = 443
    cidrs     = ["0.0.0.0/0"]
  }

  # STUN, so devices learn their public address and can connect directly.
  port_info {
    protocol  = "udp"
    from_port = 3478
    to_port   = 3478
    cidrs     = ["0.0.0.0/0"]
  }

  # SSH for hsctl, from the homeserver only, and for Lightsail's browser console (the break-glass
  # way in when the homeserver is down).
  port_info {
    protocol          = "tcp"
    from_port         = 22
    to_port           = 22
    cidrs             = var.ssh_from
    cidr_list_aliases = ["lightsail-connect"]
  }
}

output "ipv4" {
  description = "The static IP: what the public record points at."
  value       = aws_lightsail_static_ip.control_plane.ip_address
}

output "ssh_user" {
  description = "The login user hsctl's key is installed for."
  value       = aws_lightsail_instance.control_plane.username
}

output "name" {
  value = aws_lightsail_instance.control_plane.name
}
