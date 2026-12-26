#!/bin/bash
# Scenario: what a move must not cost when it is cut off or its server is lost
# (docs/moving-apps.md, "When a move is cut off" and "When the other server is gone").
#
# A move is killed (kill -9, as a power cut would) before it was written down, and after, on the
# way to mybox and on the way home: each time `hsctl apps where` says where the apps are, and the
# move command for that place, or the same move again, puts everything right without losing what
# was written meanwhile. Then mybox's own backup comes out with a problem: it is marked, a move
# home that would rest on such a backup undoes itself, and when mybox is lost for good the apps
# come home as its last whole backup has them, its key for the backups is taken away, and what is
# left on it when it turns up again is removed. It ends as it started: every app at home.
set -euo pipefail
. "$(dirname "$0")/../lib.sh"
. "$E2E/scenarios/_remote.sh"
. "$E2E/scenarios/_moves.sh"
SCENARIO=move-safety
secrets
mkdir -p "$LOGS/$SCENARIO"
# Whatever happens, mybox is left switched on, and its Nextcloud database with its pg_dump.
mend() {
  set +e
  docker start e2e-vps2 >/dev/null 2>&1
  dump_works >/dev/null 2>&1
  true
}
trap mend EXIT

RUNID=$(date +%s)   # a rig that was used before holds the logins of earlier runs: these are this run's
# mybox_vault CMD…: the vault on mybox asked on mybox itself, at the loopback port a moved app
# keeps: it shows what that copy holds whatever the app's name leads to.
mybox_vault() {
  docker exec -e VW_PASS="$VW_PASS" -e ONLY=vault -e EXTRA="${EXTRA:-}" -e ABSENT="${ABSENT:-}" \
    -e VW_URL="http://127.0.0.1:8443" e2e-vps2 /e2e-bin/probe data "$@"
}
# home_vault CMD…: the vault at home asked in its own container, whatever its name leads to.
home_vault() {
  local ip; ip=$(h docker inspect -f '{{range .NetworkSettings.Networks}}{{.IPAddress}}{{end}}' vaultwarden)
  docker exec -e VW_PASS="$VW_PASS" -e ONLY=vault -e EXTRA="${EXTRA:-}" -e ABSENT="${ABSENT:-}" \
    -e VW_URL="http://$ip:80" e2e-home /e2e-bin/probe data "$@"
}
# held: the mark that makes mybox's nightly backup wait for a move is there.
held() { on e2e-vps2 docker exec homeserver-backup test -e /job/moving; }
# dump_fails / dump_works: Nextcloud's database on mybox loses its pg_dump, as on a night its dump
# fails, and gets it back.
dump_fails() { on e2e-vps2 docker exec nextcloud-db sh -c 'p=$(command -v pg_dump) && mv "$p" "$p.away"'; }
dump_works() { on e2e-vps2 docker exec nextcloud-db sh -c 'p=$(command -v pg_dump.away) && mv "$p" "${p%.away}"'; }
wrote() { ALL="${ALL:+$ALL,}$1"; export EXTRA="$ALL"; }
ALL=""

step "what it starts from: remote access, the phone on the VPN, every app at home, mybox registered"
start_at_home
servers_ready
nothing_on e2e-vps2 "nothing of the apps is on mybox"
eventually "the phone opens the vault and Nextcloud" 120 data_vpn vault,cloud check

step "1. a move killed before it was written down: the apps are on record at home, and the move command for home puts them back"
check "a login is written to the vault at home" data_vpn vault add "Before the kill $RUNID" ann pretend-before-the-kill
wrote "Before the kill $RUNID:ann:pretend-before-the-kill"
# (The second app is on its way: the vault already stands on mybox. The kill comes at a moment the
# backup program isn't at work.)
( for _ in $(seq 1 3000); do grep -q '^== stopping vaultwarden' "$LOGS/$SCENARIO/killed-1.log" 2>/dev/null && break; sleep 0.2; done
  held && echo held ) > "$LOGS/$SCENARIO/held-1.log" 2>&1 &
killed_at killed-1 '^waiting for nextcloud to answer there' --to mybox
wait
ok "the move to mybox is killed (kill -9) while the second app starts there"
has "while it ran, mybox's nightly backup was told to wait for it (/job/moving)" "$(log_of held-1)" "held"
recorded homeserver "apps where: the apps are on record at home, where they were"
runs_on e2e-home vaultwarden && fail "the vault is stopped at home, as the move left it" "$(what_runs)"
ok "the vault is stopped at home, as the move left it"
[ -n "$(left_on e2e-vps2)" ] && ok "and part of the apps stands on mybox" || fail "part of the apps stands on mybox" "$(what_runs)"
must back-1 "hsctl apps move --to homeserver" hsctl apps move --to homeserver
has "it says they are on record here, and makes things match" "$(log_of back-1)" "The apps are on record as running on this server. Making sure that is how things are"
has "it removes what the killed move left on mybox" "$(log_of back-1)" "removing what is left of vaultwarden on mybox"
are_on e2e-home "the apps run at home again"
nothing_on e2e-vps2 "nothing of the apps is left on mybox, the backup job included"
[ "$(keys_of mybox)" = 0 ] && ok "and mybox holds no key for the backup repository" || fail "mybox holds no key for the backup repository" "$(keys_of mybox) keys"
eventually "the apps' names lead home" 120 names_lead_to e2e-home
eventually "the phone opens the vault and Nextcloud, with the login written before" 180 data_vpn vault,cloud check
must backup-1 "hsctl backup run passes" hsctl backup run

step "2. killed before it was written down again: the same move again clears what was left and goes through"
killed_at killed-2 '^waiting for nextcloud to answer there' --to mybox
ok "the move to mybox is killed (kill -9) while the second app starts there"
recorded homeserver "apps where: the apps are on record at home"
must again-2 "hsctl apps move --to mybox, the same command again" hsctl apps move --to mybox
has "it clears what the killed move left on mybox" "$(log_of again-2)" "clearing what an earlier move left there"
are_on e2e-vps2 "the apps run on mybox"
recorded mybox "apps where: the apps on mybox"
eventually "the apps' names lead to mybox" 120 names_lead_to e2e-vps2
eventually "the phone opens the vault and Nextcloud there" 180 data_vpn vault,cloud check
if held; then fail "the mark that held mybox's nightly backup is gone" "/job/moving is still there"; fi
ok "the mark that held mybox's nightly backup is gone"
check "the data the apps left on the homeserver is still in its volumes: a move away deletes none of it" h sh -c \
  'test -s "$(docker volume inspect -f "{{.Mountpoint}}" vaultwarden_vw-data)/db.sqlite3" && docker volume inspect nextcloud_nc-data >/dev/null'

step "3. a move home killed after it was written down: the apps are at home, and the same command finishes it"
check "a login is written to the vault on mybox" data_vpn vault add "On mybox $RUNID" bob pretend-on-mybox
wrote "On mybox $RUNID:bob:pretend-on-mybox"
killed_at killed-3 '^== the apps are on record as running on this server' --to homeserver
ok "the move home is killed (kill -9) right after it was written down"
out=$(hsctl apps where)
has "apps where: the vault is on record at home" "$(grep '^vaultwarden ' <<<"$out" | tr -s ' ')" "vaultwarden homeserver "
has "and it says how to finish what was cut off" "$out" "sudo hsctl apps move --to homeserver"
runs_on e2e-home vaultwarden && ok "the vault runs at home" || fail "the vault runs at home" "$(what_runs)"
# (Its name may not lead home yet: it is asked in its own container.)
check "with the login written on mybox" home_vault check
check "a login is written to it there" home_vault add "At home after the kill $RUNID" carol pretend-at-home-after-the-kill
wrote "At home after the kill $RUNID:carol:pretend-at-home-after-the-kill"
must finish-3 "hsctl apps move --to homeserver, the same command again" hsctl apps move --to homeserver
has "it only makes things match the record" "$(log_of finish-3)" "The apps are on record as running on this server. Making sure that is how things are"
lacks "and moves nothing a second time" "$(log_of finish-3)" "== a backup of the apps"
are_on e2e-home "the apps run at home, and nowhere else"
recorded homeserver "apps where: everything at home, no warning"
nothing_on e2e-vps2 "nothing of the apps is left on mybox"
[ "$(keys_of mybox)" = 0 ] && ok "mybox's key for the backup repository is taken away" || fail "mybox's key for the backup repository is taken away" "$(keys_of mybox) keys"
eventually "the apps' names lead home" 120 names_lead_to e2e-home
eventually "the phone opens the vault, with the login written after the kill" 180 data_vpn vault,cloud check
must backup-3 "hsctl backup run passes" hsctl backup run

step "4. a move to mybox killed after it was written down: the apps are on mybox, and the same command finishes it"
killed_at killed-4 '^== the apps are on record as running on mybox' --to mybox
ok "the move to mybox is killed (kill -9) right after it was written down"
has "apps where: the vault is on record on mybox" "$(hsctl apps where | grep '^vaultwarden ' | tr -s ' ')" "vaultwarden mybox "
runs_on e2e-vps2 vaultwarden && ok "the vault runs on mybox" || fail "the vault runs on mybox" "$(what_runs)"
check "a login is written to it there" mybox_vault add "On mybox after the kill $RUNID" dave pretend-on-mybox-after-the-kill
wrote "On mybox after the kill $RUNID:dave:pretend-on-mybox-after-the-kill"
must up-4 "hsctl up" hsctl up
runs_on e2e-home vaultwarden && fail "hsctl up starts no copy of the vault at home beside it" "$(what_runs)"
ok "hsctl up starts no copy of the vault at home beside it"
must finish-4 "hsctl apps move --to mybox, the same command again" hsctl apps move --to mybox
has "it only makes things match the record" "$(log_of finish-4)" "The apps are on record as running on mybox. Making sure that is how things are"
lacks "and moves nothing a second time" "$(log_of finish-4)" "== a backup of the apps"
are_on e2e-vps2 "the apps run on mybox, and nowhere else"
recorded mybox "apps where: the apps on mybox, no warning"
eventually "the apps' names lead to mybox" 120 names_lead_to e2e-vps2
eventually "the phone opens the vault there, the login written after the kill included" 180 data_vpn vault,cloud check
says "mybox's backup job runs" true on e2e-vps2 docker inspect -f '{{.State.Running}}' homeserver-backup
[ "$(keys_of mybox)" = 1 ] && ok "with one key for the backup repository" || fail "mybox has one key for the backup repository" "$(keys_of mybox) keys"

step "5. mybox's backup can't copy a database safely: the snapshot is marked, and no move rests on it"
must server-backup-whole "mybox's own backup runs: a whole one" server_backup e2e-vps2
whole=$(snapshots_of mybox | tail -1)
[ -n "$whole" ] && ok "its snapshot is $whole" || fail "its snapshot is in hsctl backup list" "$(hsctl backup list 2>&1)"
check "a login is written to the vault after it" data_vpn vault add "After the whole backup $RUNID" erin pretend-after-the-whole-backup
check "Nextcloud's database on mybox loses its pg_dump" dump_fails
if logged server-backup-problems server_backup e2e-vps2; then fail "mybox's next backup ends with a problem" "$(log_of server-backup-problems | tail -5)"; fi
ok "mybox's next backup ends with a problem"
has "it says the snapshot was saved, with Nextcloud's database not dumped" "$(log_of server-backup-problems)" "the snapshot was saved, but with problems: Nextcloud's database couldn't be dumped"
marked=$(hsctl backup list | awk '$4 == "mybox" && $5 ~ /problems/ {id=$1} END {print id}')
[ -n "$marked" ] && [ "$marked" != "$whole" ] && ok "hsctl backup list shows it with the tag problems ($marked)" || fail "hsctl backup list shows it with the tag problems" "$(hsctl backup list 2>&1)"
if logged home-refused hsctl apps move --to homeserver; then fail "a move home, whose backup comes out the same way, fails" "$(log_of home-refused | tail -5)"; fi
ok "a move home, whose backup comes out the same way, fails"
has "it says the backup before the move failed" "$(log_of home-refused)" "the backup before the move failed"
has "and that nothing was moved" "$(log_of home-refused)" "Nothing was moved: the apps run where they did before"
are_on e2e-vps2 "the apps run on mybox again, and not at home"
recorded mybox "apps where: the apps on mybox, no warning"
eventually "the apps' names lead to mybox" 120 names_lead_to e2e-vps2
eventually "the phone opens the vault and Nextcloud there" 180 eval 'EXTRA="$ALL,After the whole backup $RUNID:erin:pretend-after-the-whole-backup" data_vpn vault,cloud check'
# The homeserver's own backup is to end with an error that says so, and to prune nothing
# (docs/moving-apps.md, "Backups").
if logged backup-5 hsctl backup run; then
  not_so "the homeserver's own backup ends with an error about mybox's backup that was saved with problems (step 5)" \
    "hsctl backup run passed: $(log_of backup-5 | grep -v '^\[\|^  \|^$' | head -24)"
else
  ok "the homeserver's own backup ends with an error about it"
  has "it says mybox's newest backup had problems" "$(log_of backup-5)" "the newest backup that server took of them"
fi

step "6. mybox is lost for good: the apps come home as its last whole backup has them (--source-gone)"
docker stop -t 20 e2e-vps2 >/dev/null
if logged home-unreachable hsctl apps move --to homeserver; then fail "with mybox off, a plain move home fails" "$(log_of home-unreachable | tail -5)"; fi
ok "with mybox off, a plain move home fails"
has "and names --source-gone for a server that is gone for good" "$(log_of home-unreachable)" "sudo hsctl apps move --to homeserver --source-gone"
refused "--source-gone asks for the lost server's name first" "--confirm mybox" hsctl apps move --to homeserver --source-gone
out=$(hsctl apps move --to homeserver --source-gone 2>&1 || true)
has "it names the snapshot the apps come back as: the last whole one" "$out" "home as snapshot $whole has them"
has "and says the newer one, saved with problems, is passed over" "$out" "is NOT the one used: it was saved with problems"
has "and that what was written after it is given up" "$out" "is NOT in it, and is given up"
refused "another word than the server's name is not taken" "--confirm mybox" hsctl apps move --to homeserver --source-gone --confirm homeserver
if logged source-gone hsctl apps move --to homeserver --source-gone --confirm mybox; then
  ok "hsctl apps move --to homeserver --source-gone --confirm mybox"
  has "it says what to do if mybox ever comes back" "$(log_of source-gone)" "if that machine ever comes back, what is left there is removed by: sudo hsctl apps move --to homeserver"
  has "the homeserver took a backup of its own with the apps on it again" "$(log_of source-gone)" "== a backup of this server, with the apps on it again =="
else
  # (It brought the apps home all the same, which is what the checks below are about.)
  not_so "hsctl apps move --to homeserver --source-gone --confirm mybox ends without an error, with mybox switched off (step 6)" \
    "$(log_of source-gone | grep -A8 '^error:' | cut -c1-600)"
fi
has "no backup was taken on mybox" "$(log_of source-gone)" "No backup is taken: mybox can't be asked"
runs_on e2e-home $APP_CONTAINERS && ok "the apps run at home" || fail "the apps run at home" "$(what_runs)"
recorded homeserver "apps where: everything at home"
check "the vault at home is as mybox's last whole backup had it: without the login written after it" eval 'ABSENT="After the whole backup $RUNID" data_lan check'
eventually "the apps' names lead home" 120 names_lead_to e2e-home
eventually "the phone opens the vault and Nextcloud at home" 180 data_vpn vault,cloud check
[ "$(keys_of mybox)" = 0 ] && ok "mybox's key for the backup repository is taken away" || fail "mybox's key for the backup repository is taken away" "$(keys_of mybox) keys"
must backup-6 "hsctl backup run passes" hsctl backup run

step "7. mybox turns up again: it can't write to the backups, and what is left on it is removed"
docker start e2e-vps2 >/dev/null
eventually "mybox answers again" 240 hsctl server check mybox
eventually "the apps it was left with run on it again" 240 runs_on e2e-vps2 vaultwarden homeserver-backup
check_not "its backup job can no longer open the repository" on e2e-vps2 docker exec homeserver-backup sh /job/backup.sh check
eventually "the apps' names still lead home, not to it" 60 names_lead_to e2e-home
runs_on e2e-home $APP_CONTAINERS && ok "the apps at home were left alone" || fail "the apps at home were left alone" "$(what_runs)"
must clean-7 "hsctl apps move --to homeserver" hsctl apps move --to homeserver
has "it removes what is left of the apps on mybox" "$(log_of clean-7)" "removing what is left of vaultwarden on mybox"
nothing_on e2e-vps2 "nothing of the apps is left on mybox: no container, volume, folder or backup job"
are_on e2e-home "the apps run at home, and nowhere else"

step "as it started: every app at home, nothing kept elsewhere"
recorded homeserver "apps where: everything at home, no warning"
check "the data on the LAN" data_lan check
eventually "the apps' names lead home" 120 names_lead_to e2e-home
eventually "and the phone opens them" 120 data_vpn vault,cloud check
verdict
