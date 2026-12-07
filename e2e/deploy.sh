#!/bin/bash
# For work on hsctl with the rig up: builds the working tree's hsctl and puts it, and the repo's
# files as git sees them (compose files, Caddy's rules, the Terraform roots), into the running
# homeserver. Its settings and state in /repo are left alone.
set -euo pipefail
. "$(dirname "$0")/lib.sh"
CGO_ENABLED=0 go build -C "$REPO/hsctl" -ldflags "-X main.version=e2e" -o "$RUN/bin/hsctl.new" .
(cd "$REPO" && git ls-files -z -co --exclude-standard | grep -zv '^hsctl/' | tar --null --ignore-failed-read -T - -cf - 2>/dev/null) | docker exec -i e2e-home tar -C /repo -xf - --no-same-owner
docker cp -q "$RUN/bin/hsctl.new" e2e-home:/usr/local/bin/hsctl.new && mv "$RUN/bin/hsctl.new" "$RUN/bin/hsctl"
docker exec e2e-home sh -c 'mv /usr/local/bin/hsctl.new /usr/local/bin/hsctl && pkill -f "^hsctl ui" ; true'
echo "deployed: $(docker exec e2e-home hsctl --version 2>/dev/null | head -1)"
