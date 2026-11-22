package infra

import (
	"encoding/json"
	"fmt"
	"slices"
	"sort"
	"strings"
)

// Action is what a plan does to one resource.
type Action string

// The actions, as Plan reports them ("no-op" and data reads are left out).
const (
	Create  Action = "create"
	Update  Action = "update"
	Replace Action = "replace" // delete and create again: what the old one held is gone
	Delete  Action = "delete"
)

// Change is one resource a plan would change.
type Change struct {
	Address string // e.g. aws_lightsail_instance.control_plane
	Type    string // e.g. aws_lightsail_instance
	Action  Action
	// Before is the resource now; After is what it becomes, without the values that are only
	// known once it's applied (a new server's IP).
	Before, After map[string]any
}

// Plan is a saved plan's changes, in address order.
type Plan struct {
	Root    Root
	Changes []Change
}

// Empty reports whether the plan changes nothing.
func (p *Plan) Empty() bool { return len(p.Changes) == 0 }

// Losses are the changes that delete something, a replacement included: a server and what's on
// it, an IP address that can't be had back. Callers must have these confirmed separately.
func (p *Plan) Losses() []Change {
	var out []Change
	for _, c := range p.Changes {
		if c.Action == Delete || c.Action == Replace {
			out = append(out, c)
		}
	}
	return out
}

// servers are the resource types that are a whole server: deleting one deletes the control plane
// on it. One per VPS provider.
var servers = map[string]bool{"aws_lightsail_instance": true}

// Confirmation is what the operator has to type before Apply carries out a plan that loses
// something: the name of the server it deletes or replaces, else the root's name. It's "" when
// nothing is lost.
func (p *Plan) Confirmation() string {
	losses := p.Losses()
	if len(losses) == 0 {
		return ""
	}
	for _, c := range losses {
		if n, _ := c.Before["name"].(string); servers[c.Type] && n != "" {
			return n
		}
	}
	return string(p.Root)
}

// Sentences describes every change in plain words, one line each.
func (p *Plan) Sentences() []string {
	out := make([]string, len(p.Changes))
	for i, c := range p.Changes {
		out[i] = Describe(c)
	}
	return out
}

// parsePlan reads `terraform show -json <plan>`.
func parsePlan(b []byte) (*Plan, error) {
	var doc struct {
		ResourceChanges []struct {
			Address string `json:"address"`
			Type    string `json:"type"`
			Mode    string `json:"mode"`
			Change  struct {
				Actions []string       `json:"actions"`
				Before  map[string]any `json:"before"`
				After   map[string]any `json:"after"`
			} `json:"change"`
		} `json:"resource_changes"`
	}
	if err := json.Unmarshal(b, &doc); err != nil {
		return nil, err
	}
	p := &Plan{}
	for _, rc := range doc.ResourceChanges {
		if rc.Mode != "managed" {
			continue
		}
		var a Action
		switch acts := rc.Change.Actions; {
		case slices.Equal(acts, []string{"create"}):
			a = Create
		case slices.Equal(acts, []string{"update"}):
			a = Update
		case slices.Equal(acts, []string{"delete"}):
			a = Delete
		case len(acts) == 2 && slices.Contains(acts, "create") && slices.Contains(acts, "delete"):
			a = Replace
		default: // no-op, read, forget
			continue
		}
		p.Changes = append(p.Changes, Change{Address: rc.Address, Type: rc.Type, Action: a,
			Before: rc.Change.Before, After: rc.Change.After})
	}
	sort.Slice(p.Changes, func(i, j int) bool { return p.Changes[i].Address < p.Changes[j].Address })
	return p, nil
}

// Describe puts one change in plain words, for the preview someone confirms before Apply.
func Describe(c Change) string {
	now := c.After
	if c.Action == Delete {
		now = c.Before
	}
	get := func(m map[string]any, k string) string {
		switch v := m[k].(type) {
		case string:
			return v
		case float64:
			return fmt.Sprint(v)
		}
		return "?"
	}
	name := get(now, "name")

	switch c.Type {
	case "cloudflare_dns_record":
		switch c.Action {
		case Create:
			return fmt.Sprintf("Create the public DNS record %s → %s", name, get(now, "content"))
		case Delete:
			return fmt.Sprintf("Remove the public DNS record %s", name)
		default:
			return fmt.Sprintf("Point %s at %s instead of %s", name, get(now, "content"), get(c.Before, "content"))
		}
	case "aws_lightsail_instance":
		switch c.Action {
		case Create:
			return fmt.Sprintf("Create the Lightsail server %s (plan %s, %s) in %s", name,
				get(now, "bundle_id"), get(now, "blueprint_id"), get(now, "availability_zone"))
		case Delete:
			return fmt.Sprintf("Delete the Lightsail server %s and everything on it", name)
		case Replace:
			return fmt.Sprintf("Replace the Lightsail server %s: everything on it is lost", name)
		default:
			return fmt.Sprintf("Change the Lightsail server %s", name)
		}
	case "aws_lightsail_static_ip":
		switch c.Action {
		case Create:
			return fmt.Sprintf("Reserve a static IP (%s)", name)
		default:
			return fmt.Sprintf("Release the static IP %s (%s): that address can't be had back", name, get(c.Before, "ip_address"))
		}
	case "aws_lightsail_static_ip_attachment":
		if c.Action == Delete {
			return fmt.Sprintf("Detach the static IP from %s", get(now, "instance_name"))
		}
		return fmt.Sprintf("Attach the static IP to %s", get(now, "instance_name"))
	case "aws_lightsail_key_pair":
		if c.Action == Delete {
			return fmt.Sprintf("Remove the SSH key %s from Lightsail", name)
		}
		return fmt.Sprintf("Give Lightsail hsctl's SSH key (%s)", name)
	case "aws_lightsail_instance_public_ports":
		if c.Action == Delete {
			return fmt.Sprintf("Remove %s's firewall rules", get(now, "instance_name"))
		}
		return fmt.Sprintf("Set %s's firewall to open only %s", get(now, "instance_name"), ports(now["port_info"]))
	case "netbird_group":
		return fmt.Sprintf("%s the NetBird group %s", verb(c.Action), name)
	case "netbird_policy":
		return fmt.Sprintf("%s the NetBird access policy %q%s", verb(c.Action), name, rules(now["rule"]))
	case "netbird_setup_key":
		return fmt.Sprintf("%s the NetBird setup key %s", verb(c.Action), name)
	case "netbird_dns_zone":
		return fmt.Sprintf("%s the VPN-only DNS zone %s", verb(c.Action), get(now, "domain"))
	case "netbird_dns_record":
		switch c.Action {
		case Create:
			return fmt.Sprintf("Point %s at %s on the VPN", name, get(now, "content"))
		case Delete:
			return fmt.Sprintf("Remove %s from the VPN's DNS", name)
		default:
			return fmt.Sprintf("Point %s at %s on the VPN instead of %s", name, get(now, "content"), get(c.Before, "content"))
		}
	}
	return fmt.Sprintf("%s %s", verb(c.Action), c.Address)
}

func verb(a Action) string {
	switch a {
	case Create:
		return "Create"
	case Delete:
		return "Delete"
	case Replace:
		return "Replace"
	}
	return "Change"
}

// ports lists a Lightsail firewall's rules: "443/tcp, 3478/udp, 22/tcp from 198.51.100.4/32 and
// lightsail-connect".
func ports(v any) string {
	rules, _ := v.([]any)
	var out []string
	for _, r := range rules {
		m, _ := r.(map[string]any)
		from, to := fmt.Sprint(m["from_port"]), fmt.Sprint(m["to_port"])
		s := from
		if from != to {
			s += "-" + to
		}
		s += "/" + fmt.Sprint(m["protocol"])
		var who []string
		for _, k := range []string{"cidrs", "cidr_list_aliases"} {
			l, _ := m[k].([]any)
			for _, x := range l {
				who = append(who, fmt.Sprint(x))
			}
		}
		if len(who) > 0 && !slices.Equal(who, []string{"0.0.0.0/0"}) {
			s += " from " + strings.Join(who, " and ")
		}
		out = append(out, s)
	}
	sort.Strings(out)
	if len(out) == 0 {
		return "nothing"
	}
	return strings.Join(out, ", ")
}

// rules sums up a NetBird policy's rules: " (tcp 443)".
func rules(v any) string {
	list, _ := v.([]any)
	var out []string
	for _, r := range list {
		m, _ := r.(map[string]any)
		s := fmt.Sprint(m["protocol"])
		if ps, _ := m["ports"].([]any); len(ps) > 0 {
			var p []string
			for _, x := range ps {
				p = append(p, fmt.Sprint(x))
			}
			s += " " + strings.Join(p, ",")
		}
		out = append(out, s)
	}
	if len(out) == 0 {
		return ""
	}
	return " (" + strings.Join(out, "; ") + ")"
}
