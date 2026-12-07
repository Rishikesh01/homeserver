#!/bin/bash
# Removes what the rig made, and nothing else: its containers and its networks — everything
# carrying the rig's label — and the run's credentials and records in e2e/_run. The volumes that
# hold each machine's downloaded images are kept, so the next run doesn't download them again.
#   --purge   also remove those volumes, the image the rig built, and all of e2e/_run
set -u
. "$(dirname "$0")/lib.sh"
ids=$(docker ps -aq --filter label=$LABEL)
[ -n "$ids" ] && docker rm -f -v $ids >/dev/null
nets=$(docker network ls -q --filter label=$LABEL)
[ -n "$nets" ] && docker network rm $nets >/dev/null
if [ "${1:-}" = "--purge" ]; then
  vols=$(docker volume ls -q --filter label=$LABEL)
  [ -n "$vols" ] && docker volume rm $vols >/dev/null
  docker image rm "$SANDBOX_IMAGE" >/dev/null 2>&1
  rm -rf "$RUN"
  echo "the e2e rig is gone: its containers, networks, volumes, image and e2e/_run"
else
  rm -rf "$RUN/out" "$RUN/ctx" "$RUN/secrets.env" "$RUN/app-passwords.env" "$RUN/first-snapshot" "$RUN/phonekey" "$RUN/setup-output.txt"
  echo "the e2e rig is down (its downloaded images are kept in the volumes $VOLUMES: make e2e-purge removes them)"
fi
