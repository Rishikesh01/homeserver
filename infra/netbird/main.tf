# NetBird's own network configuration: who may reach what, the keys machines join with, and the
# VPN-only DNS zone that gives every app its name. The same code applies to a control plane on the
# homeserver, on a VPS, or NetBird Cloud.
#
# Auth: NB_MANAGEMENT_URL (the control plane's admin API, reached over the VPN or locally — never
# the public name, which doesn't serve /api) and NB_PAT, an admin token made at bootstrap.
#
# A fresh control plane is applied twice: first without homeserver_ip, for the groups, policies
# and keys; then, once the homeserver has joined with its key, with its NetBird IP for the zone's
# records. Two things are left to hsctl's bootstrap because NetBird creates them itself and they
# would have to be imported first: deleting the default All ↔ All policy, and giving the owner
# the family group for their devices.

terraform {
  required_version = ">= 1.10"
  required_providers {
    netbird = {
      source  = "netbirdio/netbird"
      version = "0.0.11"
    }
  }
  backend "local" {}
}

provider "netbird" {}

variable "app_domain" {
  description = "The apps' base domain, e.g. home.example.com: the zone only VPN peers resolve."
  type        = string

  validation {
    condition     = can(regex("^([a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?\\.)+[a-z][a-z0-9-]*[a-z0-9]$", var.app_domain))
    error_message = "app_domain must be a lowercase domain name such as home.example.com."
  }
}

variable "hosts" {
  description = "The names served under app_domain (hsctl passes the apps' names plus netbird-admin)."
  type        = list(string)

  validation {
    condition     = length(var.hosts) > 0 && alltrue([for h in var.hosts : can(regex("^[a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?$", h))])
    error_message = "hosts must be single lowercase DNS labels, e.g. vault."
  }
}

variable "homeserver_ip" {
  description = "The homeserver's NetBird IP, which every app name points at. Empty until it has joined."
  type        = string
  default     = ""

  validation {
    condition     = var.homeserver_ip == "" || can(cidrnetmask("${var.homeserver_ip}/32"))
    error_message = "homeserver_ip must be an IPv4 address."
  }
}

variable "control_plane_on_vps" {
  description = "Whether the control plane runs on a VPS, which then joins the VPN itself so the homeserver can reach its admin listener."
  type        = bool
  default     = false
}

variable "setup_key_days" {
  description = "How long a setup key stays usable: long enough to join, short enough not to linger."
  type        = number
  default     = 7
}

# --- Groups ---

resource "netbird_group" "homeserver" {
  name = "homeserver"
}

resource "netbird_group" "family" {
  name = "family"
}

resource "netbird_group" "controlplane" {
  count = var.control_plane_on_vps ? 1 : 0
  name  = "controlplane"
}

# --- Policies: nothing is allowed unless listed here ---

resource "netbird_policy" "family_to_homeserver" {
  name        = "family to homeserver"
  description = "People's devices reach the apps over HTTPS. Managed by hsctl."
  enabled     = true

  rule {
    name          = "https"
    action        = "accept"
    enabled       = true
    bidirectional = false
    protocol      = "tcp"
    ports         = ["443"]
    sources       = [netbird_group.family.id]
    destinations  = [netbird_group.homeserver.id]
  }
}

resource "netbird_policy" "homeserver_to_controlplane" {
  count       = var.control_plane_on_vps ? 1 : 0
  name        = "homeserver to controlplane"
  description = "The homeserver's Caddy reaches the VPS's admin listener for netbird-admin. Managed by hsctl."
  enabled     = true

  rule {
    name          = "admin"
    action        = "accept"
    enabled       = true
    bidirectional = false
    protocol      = "tcp"
    ports         = ["8450"]
    sources       = [netbird_group.homeserver.id]
    destinations  = [netbird_group.controlplane[0].id]
  }
}

# --- Setup keys: machines join with these, so they never hit a login expiry ---

resource "netbird_setup_key" "homeserver" {
  name           = "homeserver"
  type           = "one-off"
  auto_groups    = [netbird_group.homeserver.id]
  ephemeral      = false
  expiry_seconds = var.setup_key_days * 86400
}

resource "netbird_setup_key" "controlplane" {
  count          = var.control_plane_on_vps ? 1 : 0
  name           = "controlplane"
  type           = "one-off"
  auto_groups    = [netbird_group.controlplane[0].id]
  ephemeral      = false
  expiry_seconds = var.setup_key_days * 86400
}

# --- The VPN-only names ---

# Only people's devices resolve the zone. It never goes to public DNS: off the VPN, the names don't
# exist at all.
resource "netbird_dns_zone" "apps" {
  name                 = "homeserver"
  domain               = var.app_domain
  distribution_groups  = [netbird_group.family.id]
  enabled              = true
  enable_search_domain = false
}

resource "netbird_dns_record" "app" {
  for_each = var.homeserver_ip == "" ? toset([]) : toset(var.hosts)

  zone_id = netbird_dns_zone.apps.id
  name    = "${each.key}.${var.app_domain}"
  type    = "A"
  content = var.homeserver_ip
  ttl     = 300
}

output "homeserver_setup_key" {
  description = "The key the homeserver joins with (hsctl vpn join)."
  value       = netbird_setup_key.homeserver.key
  sensitive   = true
}

output "controlplane_setup_key" {
  description = "The key the VPS joins with, when the control plane runs on one."
  value       = var.control_plane_on_vps ? netbird_setup_key.controlplane[0].key : ""
  sensitive   = true
}

output "records" {
  description = "Every app name and the address it resolves to on the VPN."
  value       = { for h, r in netbird_dns_record.app : r.name => r.content }
}
