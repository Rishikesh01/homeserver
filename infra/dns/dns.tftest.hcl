# `terraform test` with a mocked Cloudflare: checks what the record would be, no account needed.

mock_provider "cloudflare" {
  mock_data "cloudflare_zone" {
    defaults = {
      id      = "zone-id"
      zone_id = "zone-id"
    }
  }
}

variables {
  zone = "example.com"
  name = "netbird.example.com"
  ipv4 = "203.0.113.7"
}

run "points_the_name_at_the_control_plane" {
  assert {
    condition     = cloudflare_dns_record.control_plane.zone_id == "zone-id"
    error_message = "The record must go into the zone looked up by name."
  }
  assert {
    condition     = cloudflare_dns_record.control_plane.type == "A" && cloudflare_dns_record.control_plane.content == "203.0.113.7"
    error_message = "The record must be an A record for the given IP."
  }
  assert {
    condition     = cloudflare_dns_record.control_plane.proxied == false
    error_message = "The record must not go through Cloudflare's proxy."
  }
  assert {
    condition     = cloudflare_dns_record.control_plane.ttl == 60
    error_message = "The TTL must be short by default, so a move takes effect quickly."
  }
}

run "a_move_only_changes_the_address" {
  variables {
    ipv4 = "198.51.100.4"
  }
  assert {
    condition     = output.ipv4 == "198.51.100.4" && output.name == "netbird.example.com"
    error_message = "Moving must repoint the same name."
  }
}

run "rejects_a_name_outside_the_zone" {
  command = plan
  variables {
    name = "netbird.example.org"
  }
  expect_failures = [var.name]
}

run "rejects_a_non_ipv4_address" {
  command = plan
  variables {
    ipv4 = "2001:db8::1"
  }
  expect_failures = [var.ipv4]
}
