# Caddy with the Cloudflare DNS module — the image VPN mode runs (caddy/docker-compose.vpn.yml).
#
# In VPN mode every app has its own name, and those names don't resolve in public DNS: only NetBird
# peers can look them up. A public CA can then only check that we own them through the DNS-01
# challenge (a TXT record written through the DNS provider's API), and stock Caddy ships no DNS
# provider modules. So this is the stock release with exactly one module compiled in; nothing else
# differs.
#
# .github/workflows/caddy-image.yml publishes it for linux/amd64 + linux/arm64 as
# ghcr.io/rishikesh01/homeserver-caddy:<tag in ./tag>. The tag is the Caddy version plus a fourth
# build number (2.11.7.1), not a suffix, so `hsctl updates` orders these tags like any other pin — it
# only compares versions of the same shape. Bump the build number when only the module changes; go
# back to .1 with a new Caddy release, which must match the stock pin in caddy/docker-compose.yml.
ARG CADDY_VERSION=2.11.7

FROM caddy:${CADDY_VERSION}-builder-alpine AS build
ARG CLOUDFLARE_DNS_VERSION=v0.2.4
RUN xcaddy build --with github.com/caddy-dns/cloudflare@${CLOUDFLARE_DNS_VERSION}

FROM caddy:${CADDY_VERSION}-alpine
COPY --from=build /usr/bin/caddy /usr/bin/caddy
LABEL org.opencontainers.image.source="https://github.com/Rishikesh01/homeserver" \
      org.opencontainers.image.description="Caddy with the Cloudflare DNS module, for homeserver's VPN mode"
