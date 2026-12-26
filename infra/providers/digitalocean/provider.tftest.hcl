# `terraform test` with a mocked DigitalOcean: checks the server, its address and its firewall, no
# account needed.

mock_provider "digitalocean" {
  mock_resource "digitalocean_reserved_ip" {
    defaults = {
      ip_address = "203.0.113.7"
    }
  }
  mock_resource "digitalocean_droplet" {
    defaults = {
      id = "4242"
    }
  }
  mock_resource "digitalocean_ssh_key" {
    defaults = {
      fingerprint = "aa:bb:cc"
    }
  }
}

variables {
  region         = "fra1"
  ssh_public_key = "ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAIGVzdGtleWZvcnRlc3RzMDEyMzQ1Njc4OTAxMjM0NTY3 hsctl"
  ssh_from       = ["198.51.100.4/32"]
}

run "creates_a_debian_server_with_a_reserved_ip" {
  assert {
    condition     = digitalocean_droplet.control_plane.region == "fra1" && digitalocean_droplet.control_plane.size == "s-1vcpu-2gb"
    error_message = "The Droplet must be in the region given, on the default plan."
  }
  assert {
    condition     = startswith(digitalocean_droplet.control_plane.image, "debian-")
    error_message = "launch.sh expects Debian."
  }
  assert {
    condition     = digitalocean_droplet.control_plane.ssh_keys == toset([digitalocean_ssh_key.hsctl[0].fingerprint])
    error_message = "The server must take hsctl's key."
  }
  assert {
    condition     = digitalocean_reserved_ip_assignment.control_plane.ip_address == digitalocean_reserved_ip.control_plane.ip_address
    error_message = "The reserved IP must be assigned to the server."
  }
  assert {
    condition     = output.ipv4 == "203.0.113.7" && output.ssh_user == "root" && output.name == "homeserver-netbird"
    error_message = "The outputs must be the reserved IP, the login user and the server's name."
  }
}

run "opens_only_what_devices_and_hsctl_need" {
  assert {
    condition = toset([
      for r in digitalocean_firewall.control_plane.inbound_rule : "${r.protocol}/${r.port_range}"
    ]) == toset(["tcp/443", "udp/3478", "tcp/22"])
    error_message = "The firewall must open 443/tcp, 3478/udp and 22/tcp, nothing else (never 8450)."
  }
  assert {
    condition = alltrue([
      for r in digitalocean_firewall.control_plane.inbound_rule :
      r.port_range != "22" || toset(r.source_addresses) == toset(["198.51.100.4/32"])
    ])
    error_message = "SSH must be open only to the homeserver."
  }
}

run "uses_the_plan_given" {
  variables {
    plan = "s-2vcpu-4gb"
  }
  assert {
    condition     = digitalocean_droplet.control_plane.size == "s-2vcpu-4gb"
    error_message = "An explicit plan must be used as given."
  }
}

run "never_opens_ssh_to_everyone" {
  command = plan
  variables {
    ssh_from = ["0.0.0.0/0"]
  }
  expect_failures = [var.ssh_from]
}

run "never_leaves_ssh_without_addresses" {
  command = plan
  variables {
    ssh_from = []
  }
  expect_failures = [var.ssh_from]
}

run "an_app_server_opens_only_ssh_from_the_homeserver" {
  # A state of its own, as each app server has: not the control plane's server changed over.
  state_key = "apps"
  variables {
    role = "apps"
    name = "homeserver-apps-media"
  }
  assert {
    condition = toset([
      for r in digitalocean_firewall.control_plane.inbound_rule : "${r.protocol}/${r.port_range}"
    ]) == toset(["tcp/22"])
    error_message = "An app server's firewall must open SSH and nothing else: its apps are reached over the VPN."
  }
  assert {
    condition     = length(digitalocean_ssh_key.hsctl) == 0 && length(digitalocean_droplet.control_plane.ssh_keys) == 0
    error_message = "An app server must not upload hsctl's key again: DigitalOcean takes a public key once per account."
  }
  assert {
    condition = (strcontains(digitalocean_droplet.control_plane.user_data, var.ssh_public_key)
    && strcontains(digitalocean_droplet.control_plane.user_data, "docker-compose-plugin"))
    error_message = "An app server's first boot must install hsctl's key, then run launch.sh."
  }
  assert {
    condition     = strcontains(digitalocean_droplet.control_plane.user_data, "chage -d")
    error_message = "An app server has no key record, so DigitalOcean expires its root password: the first boot must lift that, or hsctl's logins are refused."
  }
  assert {
    condition     = digitalocean_tag.hsctl.name == "managed-by-hsctl-homeserver-apps-media"
    error_message = "An app server's tag must be its own, so deleting it leaves the others' tags alone."
  }
  assert {
    condition     = output.ipv4 == "203.0.113.7" && output.ssh_user == "root" && output.name == "homeserver-apps-media"
    error_message = "The outputs must be the reserved IP, the login user and the server's name."
  }
}

run "the_control_plane_keeps_its_key_record_and_tag" {
  assert {
    condition     = length(digitalocean_ssh_key.hsctl) == 1 && digitalocean_tag.hsctl.name == "managed-by-hsctl"
    error_message = "The control plane's server keeps its key record and the tag it always had."
  }
  assert {
    condition     = !strcontains(digitalocean_droplet.control_plane.user_data, var.ssh_public_key)
    error_message = "The control plane's first boot is launch.sh alone."
  }
}

run "takes_no_other_role" {
  command = plan
  variables {
    role = "web"
  }
  expect_failures = [var.role]
}
