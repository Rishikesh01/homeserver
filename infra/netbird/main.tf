# NetBird's own network configuration: who may reach what, the keys machines join with, and the
# VPN-only DNS zone that gives every app its name. The same code applies to a control plane on the
# homeserver, on a VPS, or NetBird Cloud.
#
# Auth: NB_MANAGEMENT_URL (the control plane's admin API, reached over the VPN or locally — never
# the public name, which doesn't serve /api) and NB_PAT, an admin token made at bootstrap.
#
# A fresh control plane is bootstrapped by hsctl: NetBird's setup call makes the owner and a
# one-day token, and hsctl deletes NetBird's default All ↔ All policy. The first apply here runs
# on that token and makes hsctl's own service user and token, which hsctl keeps from then on. A
# second apply, once the homeserver has joined with its key, adds the zone's records.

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

variable "app_servers" {
  description = "The machines of the operator's own that host an app (hsctl apps move), by the name they were registered under. Each joins the VPN with its own key."
  type        = set(string)
  default     = []

  validation {
    condition     = alltrue([for n in var.app_servers : can(regex("^[a-z][a-z0-9-]{1,30}$", n))])
    error_message = "app_servers must be server names as hsctl registers them, e.g. nas."
  }
}

variable "apps_on_vps" {
  description = "Whether an app runs on the control plane's VPS, which people's devices then reach on 443 like any app server."
  type        = bool
  default     = false
}

variable "records" {
  description = "Names (from hosts) that lead somewhere other than the homeserver: the name's label to the NetBird IP of the server its app runs on."
  type        = map(string)
  default     = {}

  validation {
    condition     = alltrue([for h, ip in var.records : can(cidrnetmask("${ip}/32"))])
    error_message = "records must map a name to an IPv4 address."
  }
}

variable "owner_user_id" {
  description = "The owner NetBird's setup call made. Taken over here so their devices land in family."
  type        = string
  default     = ""
}

variable "token_days" {
  description = "How long hsctl's own token lasts. hsctl renews it before it runs out."
  type        = number
  default     = 365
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

# The machines apps were moved to. Only there while one hosts something.
resource "netbird_group" "app_servers" {
  count = length(var.app_servers) > 0 ? 1 : 0
  name  = "app-servers"

  lifecycle {
    # When the last machine leaves while an app is still on the control plane's VPS, the policy
    # below stays and only loses this group. NetBird refuses to delete a group a policy still
    # names, so the policy has to be changed first: this makes Terraform delete the group last.
    create_before_destroy = true
  }
}

locals {
  # Who people's devices reach an app on besides the homeserver: the app servers, and the
  # control plane's VPS while an app runs on it.
  app_hosts = concat(
    netbird_group.app_servers[*].id,
    var.apps_on_vps ? netbird_group.controlplane[*].id : [],
  )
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

resource "netbird_policy" "family_to_app_servers" {
  count       = length(local.app_hosts) > 0 ? 1 : 0
  name        = "family to app servers"
  description = "People's devices reach the apps that were moved to another server over HTTPS. Managed by hsctl."
  enabled     = true

  rule {
    name          = "https"
    action        = "accept"
    enabled       = true
    bidirectional = false
    protocol      = "tcp"
    ports         = ["443"]
    sources       = [netbird_group.family.id]
    destinations  = local.app_hosts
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

resource "netbird_setup_key" "app_server" {
  for_each       = var.app_servers
  name           = "app-server-${each.key}"
  type           = "one-off"
  auto_groups    = [netbird_group.app_servers[0].id]
  ephemeral      = false
  expiry_seconds = var.setup_key_days * 86400
}

# --- Who manages it ---

# hsctl's own login: a service user with an admin token, so nothing depends on a person's login
# or on the one-day setup token.
resource "netbird_user" "hsctl" {
  name            = "hsctl"
  is_service_user = true
  role            = "admin"
}

resource "netbird_token" "hsctl" {
  user_id         = netbird_user.hsctl.id
  name            = "hsctl"
  expiration_days = var.token_days

  # This is the token Terraform itself is logged in with when hsctl renews it (-replace): the new
  # one is made first, with the old one, and the old one is deleted last. The other way round the
  # create call would go out with a token that no longer exists.
  lifecycle {
    create_before_destroy = true
  }
}

# The owner exists before Terraform does (NetBird's setup call makes them), so it's imported.
import {
  for_each = var.owner_user_id == "" ? toset([]) : toset([var.owner_user_id])
  to       = netbird_user.owner[each.key]
  id       = each.key
}

resource "netbird_user" "owner" {
  for_each        = var.owner_user_id == "" ? toset([]) : toset([var.owner_user_id])
  is_service_user = false
  # Stated, or the provider would ask for "user" (which NetBird refuses for the owner anyway).
  role        = "owner"
  auto_groups = [netbird_group.family.id]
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

# Every name points at the homeserver, except the ones whose app runs on another server
# (var.records). A name without an address yet (the homeserver hasn't joined) has no record.
locals {
  addresses = { for h in var.hosts : h => lookup(var.records, h, var.homeserver_ip) }
}

resource "netbird_dns_record" "app" {
  for_each = { for h, ip in local.addresses : h => ip if ip != "" }

  zone_id = netbird_dns_zone.apps.id
  name    = "${each.key}.${var.app_domain}"
  type    = "A"
  content = each.value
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

output "app_server_setup_keys" {
  description = "The key each app server joins with, by the server's name."
  value       = { for name, key in netbird_setup_key.app_server : name => key.key }
  sensitive   = true
}

output "hsctl_token" {
  description = "hsctl's own admin token, which replaces the setup token."
  value       = netbird_token.hsctl.token
  sensitive   = true
}

output "hsctl_token_expires" {
  description = "When hsctl's token runs out (RFC 3339)."
  value       = netbird_token.hsctl.expiration_date
}

output "records" {
  description = "Every app name and the address it resolves to on the VPN."
  value       = { for h, r in netbird_dns_record.app : r.name => r.content }
}
