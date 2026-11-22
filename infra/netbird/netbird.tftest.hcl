# `terraform test` with a mocked NetBird: checks the groups, policies, keys and VPN-only names, no
# control plane needed.

mock_provider "netbird" {}

variables {
  app_domain = "home.example.com"
  hosts      = ["dash", "vault", "cloud", "netbird-admin"]
}

run "before_the_homeserver_joins" {
  assert {
    condition     = length(netbird_dns_record.app) == 0
    error_message = "No records may exist before the homeserver's NetBird IP is known."
  }
  assert {
    condition     = netbird_dns_zone.apps.domain == "home.example.com" && netbird_dns_zone.apps.enabled
    error_message = "The zone must be the app domain, switched on."
  }
  assert {
    condition     = toset(netbird_dns_zone.apps.distribution_groups) == toset([netbird_group.family.id])
    error_message = "Only people's devices (family) may resolve the app names."
  }
  assert {
    condition     = netbird_setup_key.homeserver.type == "one-off" && toset(netbird_setup_key.homeserver.auto_groups) == toset([netbird_group.homeserver.id])
    error_message = "The homeserver's key must be single-use and put it in the homeserver group."
  }
  assert {
    condition     = length(netbird_group.controlplane) == 0 && length(netbird_policy.homeserver_to_controlplane) == 0 && length(netbird_setup_key.controlplane) == 0
    error_message = "Without a VPS there is no controlplane group, key or policy."
  }
}

run "family_reaches_only_https_on_the_homeserver" {
  assert {
    condition = alltrue([
      for r in netbird_policy.family_to_homeserver.rule :
      r.protocol == "tcp" && toset(r.ports) == toset(["443"]) && !r.bidirectional &&
      toset(r.sources) == toset([netbird_group.family.id]) && toset(r.destinations) == toset([netbird_group.homeserver.id])
    ])
    error_message = "family may reach the homeserver on TCP 443 only, one way."
  }
}

run "after_the_homeserver_joins" {
  variables {
    homeserver_ip = "100.92.0.10"
  }
  assert {
    condition = output.records == {
      "dash.home.example.com"          = "100.92.0.10"
      "vault.home.example.com"         = "100.92.0.10"
      "cloud.home.example.com"         = "100.92.0.10"
      "netbird-admin.home.example.com" = "100.92.0.10"
    }
    error_message = "Every name must point at the homeserver's NetBird IP, as a full name in the zone."
  }
  assert {
    condition     = alltrue([for r in netbird_dns_record.app : r.type == "A" && r.zone_id == netbird_dns_zone.apps.id])
    error_message = "The records must be A records in the app zone."
  }
}

run "control_plane_on_a_vps" {
  variables {
    control_plane_on_vps = true
  }
  assert {
    condition     = length(netbird_group.controlplane) == 1 && toset(netbird_setup_key.controlplane[0].auto_groups) == toset([netbird_group.controlplane[0].id])
    error_message = "The VPS must get its own group and key."
  }
  assert {
    condition = alltrue([
      for r in netbird_policy.homeserver_to_controlplane[0].rule :
      r.protocol == "tcp" && toset(r.ports) == toset(["8450"]) &&
      toset(r.sources) == toset([netbird_group.homeserver.id]) && toset(r.destinations) == toset([netbird_group.controlplane[0].id])
    ])
    error_message = "Only the homeserver may reach the VPS's admin listener, on TCP 8450."
  }
}

run "hsctl_manages_it_with_its_own_service_user" {
  assert {
    condition     = netbird_user.hsctl.is_service_user && netbird_user.hsctl.role == "admin"
    error_message = "hsctl's login must be an admin service user, not a person's."
  }
  assert {
    condition     = netbird_token.hsctl.user_id == netbird_user.hsctl.id && output.hsctl_token != ""
    error_message = "hsctl's token must belong to its service user."
  }
  assert {
    condition     = length(netbird_user.owner) == 0
    error_message = "Without an owner ID nothing is taken over."
  }
}

run "the_owners_devices_land_in_family" {
  variables {
    owner_user_id = "owner-id"
  }
  # Mocks can't import; this stands in for the owner NetBird's setup call made.
  override_resource {
    target = netbird_user.owner
    values = { id = "owner-id", email = "owner@example.com", role = "owner" }
  }
  assert {
    condition     = netbird_user.owner["owner-id"].role == "owner" && toset(netbird_user.owner["owner-id"].auto_groups) == toset([netbird_group.family.id])
    error_message = "The owner must stay owner and get family as their devices' group."
  }
}

run "rejects_a_bad_domain" {
  command = plan
  variables {
    app_domain = "Home.Example.com"
  }
  expect_failures = [var.app_domain]
}

run "rejects_a_bad_host" {
  command = plan
  variables {
    hosts = ["vault.home"]
  }
  expect_failures = [var.hosts]
}
