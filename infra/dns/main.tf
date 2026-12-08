# The NetBird control plane's public name: the one record of the whole setup that is in public
# DNS. Devices need it before they are on the VPN, so it can't be VPN-only; the app names never
# come here (they live in NetBird's own zone, see ../netbird). Moving the control plane between
# the homeserver and a VPS is, as far as devices are concerned, just this record changing.
#
# Auth: CLOUDFLARE_API_TOKEN, the same token Caddy uses for its certificates (Zone → Zone → Read
# and Zone → DNS → Edit on the zone).

terraform {
  required_version = ">= 1.10"
  required_providers {
    cloudflare = {
      source  = "cloudflare/cloudflare"
      version = "5.29.0"
    }
  }
  backend "local" {}
}

provider "cloudflare" {}

variable "zone" {
  description = "The Cloudflare zone the name is in, e.g. example.com."
  type        = string
}

variable "name" {
  description = "The control plane's public name, e.g. netbird.example.com."
  type        = string

  validation {
    condition     = var.name == var.zone || endswith(var.name, ".${var.zone}")
    error_message = "The name must be the zone itself or inside it (e.g. netbird.example.com in example.com)."
  }
}

variable "ipv4" {
  description = "Where the name points: the VPS's static IP, or the home line's public IP."
  type        = string

  validation {
    condition     = can(cidrnetmask("${var.ipv4}/32"))
    error_message = "ipv4 must be an IPv4 address."
  }
}

variable "ttl" {
  description = "Seconds resolvers may cache the record. Short, so a move takes effect quickly."
  type        = number
  default     = 60
}

# Looked up by name, which is why the token needs Zone → Zone → Read.
data "cloudflare_zone" "zone" {
  filter = {
    name = var.zone
  }
}

resource "cloudflare_dns_record" "control_plane" {
  # A lookup by filter may fill only one of the two identifiers.
  zone_id = coalesce(data.cloudflare_zone.zone.zone_id, data.cloudflare_zone.zone.id)
  name    = var.name
  type    = "A"
  content = var.ipv4
  ttl     = var.ttl
  # DNS only: NetBird's gRPC streams and relay don't survive Cloudflare's proxy.
  proxied = false
  comment = "NetBird control plane. Managed by hsctl (infra/dns): edits made here are undone on its next apply."
}

output "name" {
  value = cloudflare_dns_record.control_plane.name
}

output "ipv4" {
  value = cloudflare_dns_record.control_plane.content
}
