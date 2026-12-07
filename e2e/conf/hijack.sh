#!/bin/sh
# Runs inside each of the rig's machines (never on the host): the public resolvers, and 1.1.1.1's
# "what is my address" page, lead to the rig's stub instead of the internet.
STUB=203.0.113.53
iptables -t nat -N E2E 2>/dev/null || iptables -t nat -F E2E
for d in 1.1.1.1 1.0.0.1 8.8.8.8 8.8.4.4; do
  iptables -t nat -A E2E -d $d -p udp --dport 53 -j DNAT --to-destination $STUB:53
  iptables -t nat -A E2E -d $d -p tcp --dport 53 -j DNAT --to-destination $STUB:53
done
iptables -t nat -A E2E -d 1.1.1.1 -p tcp --dport 443 -j DNAT --to-destination $STUB:443
iptables -t nat -C PREROUTING -j E2E 2>/dev/null || iptables -t nat -I PREROUTING -j E2E
iptables -t nat -C OUTPUT -j E2E 2>/dev/null || iptables -t nat -I OUTPUT -j E2E
for i in eth0 eth1; do iptables -t nat -C POSTROUTING -o $i -j MASQUERADE 2>/dev/null || iptables -t nat -A POSTROUTING -o $i -j MASQUERADE; done
