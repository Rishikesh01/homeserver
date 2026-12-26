# `terraform test` with a mocked AWS: checks the server, its address and its firewall, no account
# needed.

mock_provider "aws" {
  mock_resource "aws_lightsail_static_ip" {
    defaults = {
      ip_address = "203.0.113.7"
    }
  }
  mock_resource "aws_lightsail_instance" {
    defaults = {
      username = "admin"
    }
  }
}

variables {
  region         = "eu-central-1"
  ssh_public_key = "ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAIGVzdGtleWZvcnRlc3RzMDEyMzQ1Njc4OTAxMjM0NTY3 hsctl"
  ssh_from       = ["198.51.100.4/32"]
}

run "creates_a_debian_server_with_a_static_ip" {
  assert {
    condition     = aws_lightsail_instance.control_plane.availability_zone == "eu-central-1a"
    error_message = "The zone must default to the region's first."
  }
  assert {
    condition     = startswith(aws_lightsail_instance.control_plane.blueprint_id, "debian_")
    error_message = "launch.sh expects Debian."
  }
  assert {
    condition     = aws_lightsail_instance.control_plane.key_pair_name == aws_lightsail_key_pair.hsctl[0].name
    error_message = "The server must take hsctl's key."
  }
  assert {
    condition     = aws_lightsail_static_ip_attachment.control_plane.instance_name == aws_lightsail_instance.control_plane.name
    error_message = "The static IP must be attached to the server."
  }
  assert {
    condition     = output.ipv4 == "203.0.113.7" && output.ssh_user == "admin"
    error_message = "The outputs must be the static IP and the login user."
  }
}

run "opens_only_what_devices_and_hsctl_need" {
  assert {
    condition = toset([
      for p in aws_lightsail_instance_public_ports.control_plane.port_info : "${p.protocol}/${p.from_port}-${p.to_port}"
    ]) == toset(["tcp/443-443", "udp/3478-3478", "tcp/22-22"])
    error_message = "The firewall must open 443/tcp, 3478/udp and 22/tcp, nothing else (never 8450)."
  }
  assert {
    condition = alltrue([
      for p in aws_lightsail_instance_public_ports.control_plane.port_info :
      p.from_port != 22 || (toset(p.cidrs) == toset(["198.51.100.4/32"]) && toset(p.cidr_list_aliases) == toset(["lightsail-connect"]))
    ])
    error_message = "SSH must be open only to the homeserver and Lightsail's browser console."
  }
}

run "uses_the_zone_given" {
  variables {
    availability_zone = "eu-central-1b"
  }
  assert {
    condition     = aws_lightsail_instance.control_plane.availability_zone == "eu-central-1b"
    error_message = "An explicit zone must be used as given."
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

run "rejects_a_non_debian_image" {
  command = plan
  variables {
    blueprint = "ubuntu_24_04"
  }
  expect_failures = [var.blueprint]
}

run "rejects_a_malformed_key" {
  command = plan
  variables {
    ssh_public_key = "not a key"
  }
  expect_failures = [var.ssh_public_key]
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
      for p in aws_lightsail_instance_public_ports.control_plane.port_info : "${p.protocol}/${p.from_port}-${p.to_port}"
    ]) == toset(["tcp/22-22"])
    error_message = "An app server's firewall must open SSH and nothing else: its apps are reached over the VPN."
  }
  assert {
    condition     = length(aws_lightsail_key_pair.hsctl) == 0
    error_message = "An app server gets hsctl's key from its first boot, not from a key pair."
  }
  assert {
    condition = (strcontains(aws_lightsail_instance.control_plane.user_data, var.ssh_public_key)
    && strcontains(aws_lightsail_instance.control_plane.user_data, "docker-compose-plugin"))
    error_message = "An app server's first boot must install hsctl's key, then run launch.sh."
  }
  assert {
    condition     = aws_lightsail_static_ip.control_plane.name == "homeserver-apps-media-ip"
    error_message = "An app server's static IP is named after it."
  }
}

run "the_control_plane_keeps_its_key_pair" {
  assert {
    condition     = length(aws_lightsail_key_pair.hsctl) == 1 && !strcontains(aws_lightsail_instance.control_plane.user_data, var.ssh_public_key)
    error_message = "The control plane's server keeps its key pair, and its first boot is launch.sh alone."
  }
}

run "takes_no_other_role" {
  command = plan
  variables {
    role = "web"
  }
  expect_failures = [var.role]
}
