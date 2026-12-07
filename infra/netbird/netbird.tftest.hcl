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

run "no_app_servers_until_an_app_moves" {
  variables {
    homeserver_ip = "100.92.0.10"
  }
  assert {
    condition     = length(netbird_group.app_servers) == 0 && length(netbird_policy.family_to_app_servers) == 0 && length(netbird_setup_key.app_server) == 0
    error_message = "While every app runs on the homeserver there is no app-servers group, key or policy."
  }
  assert {
    condition     = length(output.app_server_setup_keys) == 0
    error_message = "No app server, no key."
  }
}

run "an_app_on_a_registered_server" {
  variables {
    homeserver_ip = "100.92.0.10"
    app_servers   = ["nas"]
    records       = { cloud = "100.92.0.31" }
  }
  assert {
    condition = output.records == {
      "dash.home.example.com"          = "100.92.0.10"
      "vault.home.example.com"         = "100.92.0.10"
      "cloud.home.example.com"         = "100.92.0.31"
      "netbird-admin.home.example.com" = "100.92.0.10"
    }
    error_message = "A moved app's name must point at its server, and every other name at the homeserver."
  }
  assert {
    condition     = netbird_setup_key.app_server["nas"].type == "one-off" && toset(netbird_setup_key.app_server["nas"].auto_groups) == toset([netbird_group.app_servers[0].id])
    error_message = "A server that hosts an app must get its own single-use key, which puts it in app-servers."
  }
  assert {
    condition     = keys(output.app_server_setup_keys) == ["nas"]
    error_message = "The server's key must be handed out under the server's name."
  }
  assert {
    condition = alltrue([
      for r in netbird_policy.family_to_app_servers[0].rule :
      r.protocol == "tcp" && toset(r.ports) == toset(["443"]) && !r.bidirectional &&
      toset(r.sources) == toset([netbird_group.family.id]) && toset(r.destinations) == toset([netbird_group.app_servers[0].id])
    ])
    error_message = "family may reach the app servers on TCP 443 only, one way."
  }
}

run "an_app_on_the_control_planes_vps" {
  variables {
    homeserver_ip        = "100.92.0.10"
    control_plane_on_vps = true
    apps_on_vps          = true
    records              = { vault = "100.92.0.20" }
  }
  assert {
    condition     = output.records["vault.home.example.com"] == "100.92.0.20" && output.records["cloud.home.example.com"] == "100.92.0.10"
    error_message = "The name of an app on the VPS must point at the VPS's NetBird IP."
  }
  assert {
    condition     = length(netbird_group.app_servers) == 0 && length(netbird_setup_key.app_server) == 0
    error_message = "The VPS is already on the VPN: it needs no app-servers group or key."
  }
  assert {
    condition = alltrue([
      for r in netbird_policy.family_to_app_servers[0].rule :
      toset(r.ports) == toset(["443"]) && toset(r.sources) == toset([netbird_group.family.id]) &&
      toset(r.destinations) == toset([netbird_group.controlplane[0].id])
    ])
    error_message = "With an app on the VPS, family must reach the controlplane group on TCP 443."
  }
}

run "apps_on_a_server_and_on_the_vps" {
  variables {
    control_plane_on_vps = true
    apps_on_vps          = true
    app_servers          = ["nas", "box2"]
  }
  assert {
    condition = alltrue([
      for r in netbird_policy.family_to_app_servers[0].rule :
      toset(r.destinations) == toset([netbird_group.app_servers[0].id, netbird_group.controlplane[0].id])
    ])
    error_message = "family must reach both the app servers and the VPS."
  }
  assert {
    condition     = length(netbird_setup_key.app_server) == 2
    error_message = "Every app server gets its own key."
  }
}

run "a_moved_name_before_the_homeserver_joins" {
  variables {
    records = { cloud = "100.92.0.31" }
  }
  assert {
    condition     = output.records == { "cloud.home.example.com" = "100.92.0.31" }
    error_message = "A moved app's name doesn't wait for the homeserver's address."
  }
}

run "the_vps_without_apps_is_not_open_to_family" {
  variables {
    control_plane_on_vps = true
  }
  assert {
    condition     = length(netbird_policy.family_to_app_servers) == 0
    error_message = "People's devices may not reach the VPS on 443 over the VPN unless an app runs there."
  }
}

run "rejects_a_bad_server_name" {
  command = plan
  variables {
    app_servers = ["My_Box"]
  }
  expect_failures = [var.app_servers]
}

run "rejects_a_record_that_is_not_an_address" {
  command = plan
  variables {
    records = { cloud = "nas.example.net" }
  }
  expect_failures = [var.records]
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
