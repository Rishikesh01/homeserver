package web

// The pages. The frame they share — the stylesheet, the admin sidebar, the job dock and the
// script behind the buttons — is in layout.go.
//
// Careful editing: these are html/template sources, so a literal "{{" or "}}" in a script is a
// template delimiter.

var homeTmpl = `{{head "Home server"}}{{top "home"}}
<div class="head"><div><h1>Your apps</h1><p class="sub">Private to this home. Pick one to open it.</p></div></div>

<div class="note"><b>First time on this device?</b> <a href="/root.crt">Install the certificate</a> once, so the apps below load without warnings.</div>

<div class="tiles">
  {{range .Services}}<a class="tile" href="{{.URL}}"><span class="emoji">{{.Icon}}</span><div><h3>{{.Name}}</h3>
    <p>{{.Desc}}</p></div></a>
  {{end}}</div>

<h3>This device</h3>
<div class="tiles">
  <a class="tile" href="/root.crt"><span class="emoji">` + icon("cert") + `</span><div><h3>Certificate</h3>
    <p>Install once per device so the apps load without warnings.</p></div></a>
  <a class="tile" href="/help"><span class="emoji">` + icon("guide") + `</span><div><h3>Setup guide</h3>
    <p>First-time and per-device help: certificate, accounts, the apps.</p></div></a>
  <a class="tile" href="/admin/backup"><span class="emoji">` + icon("backup") + `</span><div><h3>Backups</h3>
    <p>Back the server up or restore it (admin login).</p></div></a>
</div>
<p class="foot">Trouble? Open the <a href="/help">Setup guide</a>, or ask your admin.</p>
` + topEnd

// adminLiveTmpl is the part of the Overview that is re-rendered while the page is open: the
// meters and the services table.
const adminLiveTmpl = `<div class="stats">
  {{if .Sys.CPUOK}}<div class="stat"><div class="k">CPU</div><div class="v">{{.Sys.CPUPct}}% busy</div>
    <div class="meter"><i class="{{meterClass .Sys.CPUPct}}" style="width:{{.Sys.CPUPct}}%"></i></div>
    <div class="d">{{.Sys.Cores}} cores{{if .Sys.Load1}} · load {{.Sys.Load1}}{{end}}</div></div>{{end}}
  {{if .Sys.MemOK}}<div class="stat"><div class="k">Memory</div><div class="v">{{.Sys.MemPct}}% used</div>
    <div class="meter"><i class="{{meterClass .Sys.MemPct}}" style="width:{{.Sys.MemPct}}%"></i></div>
    <div class="d">{{.Sys.MemUsed}} of {{.Sys.MemTotal}}</div></div>{{end}}
  {{if .Sys.RootDisk.OK}}<div class="stat"><div class="k">Disk space · system</div><div class="v">{{.Sys.RootDisk.Pct}}% used</div>
    <div class="meter"><i class="{{meterClass .Sys.RootDisk.Pct}}" style="width:{{.Sys.RootDisk.Pct}}%"></i></div>
    <div class="d">{{.Sys.RootDisk.Used}} of {{.Sys.RootDisk.Total}}</div></div>{{end}}
  {{if .Sys.BackupDisk.OK}}<div class="stat"><div class="k">Disk space · backup disk</div><div class="v">{{.Sys.BackupDisk.Pct}}% used</div>
    <div class="meter"><i class="{{meterClass .Sys.BackupDisk.Pct}}" style="width:{{.Sys.BackupDisk.Pct}}%"></i></div>
    <div class="d">{{.Sys.BackupDisk.Used}} of {{.Sys.BackupDisk.Total}}</div></div>{{else if .Sys.BackupGuard}}<div class="stat"><div class="k">Backup disk</div><div class="v poor">Not mounted</div>
    <div class="d">Nothing at <code>{{.Sys.BackupGuard}}</code> — mount it on the <a href="/admin/devices">Drives</a> page, or backups will fail</div></div>{{end}}
  <div class="stat"><div class="k">Last backup</div>
    <div class="v">{{if .Backup.Failed}}<span class="poor">Failed {{.Backup.FailedAge}}</span>{{else if not .Backup.Known}}<span class="poor">Never</span>{{else if .Backup.Stale}}<span class="poor">{{.Backup.Age}}</span>{{else}}<span class="good">{{.Backup.Age}}</span>{{end}}</div>
    <div class="d">{{if .Backup.Failed}}{{.Backup.FailedErr}}{{if .Backup.Known}} · last good one {{.Backup.Age}}{{end}} — see <a href="/admin/backup">Backups</a>{{else if .Backup.Stale}}Overdue — run one on the <a href="/admin/backup">Backups</a> page{{else if not .Backup.Known}}Set one up on the <a href="/admin/backup">Backups</a> page{{else}}<a href="/admin/backup">Backups</a>{{end}}</div></div>
  {{range .Sys.Disks}}{{if or .OK (eq .Status "FAILING") (not $.Sys.SmartMsg)}}<div class="stat"><div class="k">Disk health · <code>{{.Path}}</code></div>
    <div class="v">{{if .OK}}<span class="good">Healthy</span>{{else if eq .Status "FAILING"}}<span class="poor">FAILING — back up now</span>{{else}}<span class="muted">Unknown</span>{{end}}</div>
    <div class="d">{{if .Model}}{{.Model}} · {{end}}{{.Size}}</div></div>{{end}}{{end}}
</div>
{{if .Sys.SmartMsg}}<div class="note">{{.Sys.SmartMsg}}</div>{{end}}
{{if .Sys.DisksErr}}<div class="banner">Couldn't check the disks: {{.Sys.DisksErr}}</div>{{end}}

<section class="panel">
<h2>Services</h2>
<div class="scroll"><table><tr><th>Container</th><th>State</th><th>Status</th></tr>
{{range .Containers}}<tr><td>{{.Name}}</td>
<td>{{if .Running}}<span class="tag ok">running</span>{{else}}<span class="tag bad">{{.State}}</span>{{end}}</td>
<td class="muted">{{.Status}}</td></tr>{{else}}<tr><td colspan="3">No stack containers yet.{{if not .SetupDone}} Finish the <a href="/setup">setup wizard</a> first.{{end}}</td></tr>{{end}}
</table></div>
</section>
`

const adminTmpl = `{{head "Admin · Home server"}}{{shell "overview"}}
<div class="head">
  <div><h1>Overview</h1><p class="sub">Server {{.Cfg.ServerIP}} · timezone {{.Cfg.TZ}} &nbsp; <span class="live" id="ovstamp">Live · rechecked every 15 seconds</span></p></div>
  <div class="row">
    <button class="btn" data-slug="up" data-confirm="" data-reload="1">Start all</button>
    <button class="btn gray" data-slug="restart" data-confirm="Restart all apps? They go offline for a minute or so. This dashboard stays up." data-reload="1">Restart apps</button>
    <button class="btn gray" data-slug="down" data-confirm="Stop all apps? They stay offline (even after a reboot) until you start them again here. This dashboard stays up." data-reload="1">Stop apps</button>
  </div>
</div>

{{with .Flash}}{{if .Msg}}<div class="flash{{if .Err}} err{{end}}" role="status">{{.Msg}}</div>{{end}}{{end}}
{{if and .Busy (not .JobID)}}<div class="note" role="status">Running now: {{.Busy}}</div>{{end}}
{{if not .SetupDone}}<div class="note"><b>Setup isn't finished</b> — the apps aren't configured yet. <a href="/setup">Continue the setup wizard →</a></div>{{end}}
{{if .DockerErr}}<div class="banner">{{.DockerErr}}</div>{{end}}

<div data-live="/admin/live" data-stamp="ovstamp">` + adminLiveTmpl + `</div>

<section class="panel danger">
<div class="ph" style="margin:0"><div><h2>Power</h2><p class="hint">Powers the machine off. Someone has to switch it back on by hand; the apps then start on their own.</p></div>
<form method="post" action="/admin/action" data-confirm="Shut down the whole server? It powers off and someone has to switch it back on by hand. The apps come back automatically once it boots.">
  <input type="hidden" name="do" value="shutdown"><button class="btn red">Shut down server</button></form></div>
</section>
{{foot .JobID "reload"}}` + shellEnd

const loginTmpl = `{{head "Admin login"}}{{top "" "narrow"}}
<h1>Admin login</h1>
<p class="sub">Sign in to manage the home server.</p>
{{if .Err}}<div class="banner">{{.Err}}</div>{{end}}
<form method="post" action="/login" class="panel">
  <input type="hidden" name="next" value="{{.Next}}">
  <div class="field"><label for="username">Username</label>
  <input class="in" id="username" name="username" autocomplete="username" value="admin"></div>
  <div class="field"><label for="password">Password</label>
  <input class="in" id="password" type="password" name="password" autocomplete="current-password" autofocus></div>
  <button class="btn" style="width:100%">Sign in</button>
</form>
<details class="more"><summary>Where's the password?</summary>
<p>The user is <code>admin</code>. The password was printed by <code>sudo hsctl install</code> and is kept on the server in <code>.ui-password</code> in the homeserver folder — show it with <code>hsctl secrets show</code>, or set a new one with <code>hsctl secrets set-ui-password</code>.</p></details>
` + topEnd

const backupTmpl = `{{head "Backups"}}{{shell "backup"}}
<div class="head">
  <div><h1>Backups</h1><p class="sub">Encrypted snapshots of your passwords, files and settings, made with restic.</p></div>
  <div class="row"><button class="btn green" {{if not .ResticOK}}data-off="1" disabled {{end}}data-slug="backup-run" data-confirm="" data-reload="1">Back up now</button></div>
</div>
{{with .Flash}}{{if .Msg}}<div class="flash{{if .Err}} err{{end}}" role="status">{{.Msg}}</div>{{end}}{{end}}
{{if not .ResticOK}}<div class="banner">restic isn't installed on the server yet.
Install it: <code>sudo apt-get install -y restic</code>, then reload this page.</div>{{end}}
{{if and .Busy (not .JobID)}}<div class="note" role="status">Running now: {{.Busy}}</div>{{end}}
{{if not .Last.Known}}<div class="note"><b>First time:</b> set a destination under Settings{{if .S3}}, store the storage's keys under S3 storage keys{{end}}, click <b>Initialize repo</b>, then <b>Back up now</b>.</div>{{end}}
{{if and .S3 (not .Keys.Stored)}}<div class="note">The backups go to S3 storage, but its keys aren't stored yet, so nothing can be backed up there. Store them under <a href="#storage">S3 storage keys</a> below.</div>{{end}}

<div class="stats">
  <div class="stat"><div class="k">Last backup</div>
    <div class="v">{{if .Last.Known}}{{if .Last.Stale}}<span class="poor">{{.Last.Age}}</span>{{else}}<span class="good">{{.Last.Age}}</span>{{end}}{{else}}<span class="poor">Never</span>{{end}}</div>
    <div class="d">{{if .Last.Failed}}<span class="poor">Last attempt failed {{.Last.FailedAge}}:</span> {{.Last.FailedErr}}{{else if and .Last.Known .Last.Stale}}Overdue{{else if .Last.Known}}Up to date{{else}}No snapshot yet{{end}}</div></div>
  <div class="stat"><div class="k">Nightly backups</div>
    <div class="v">{{if .Timer.Enabled}}<span class="good">On</span>{{else if .Timer.Installed}}<span class="poor">Off</span>{{else}}<span class="poor">Not set up</span>{{end}}</div>
    <div class="d">{{if .Timer.Enabled}}{{if .Timer.Next}}Next run {{.Timer.Next}}{{end}}{{else if .Timer.Installed}}Enable with <code>sudo systemctl enable --now hsctl-backup.timer</code>{{else}}Install with <code>sudo hsctl install</code>{{end}}</div></div>
  <div class="stat"><div class="k">Off-site replica</div>
    <div class="v">{{if .Replica}}{{if .ReplicaAge}}<span class="good">{{.ReplicaAge}}</span>{{else}}<span class="poor">Never copied</span>{{end}}{{else}}<span class="muted">None</span>{{end}}</div>
    <div class="d">{{if .Replica}}<code>{{.Replica}}</code>{{else}}Add one under Settings to survive fire or theft{{end}}</div></div>
</div>

<section class="panel">
<h2>Where and how</h2>
<div class="kv">
  <div class="k">Destination</div><div><code>{{.Repo}}</code>{{if .SystemDisk}}<br><span class="poor">This is on the same disk as {{.SystemDisk}} — that protects against mistakes, not against the disk dying. Point it at an external disk or another machine.</span>{{end}}{{if .GuardWarn}}<br><span class="poor">{{.GuardWarn}}</span>{{end}}</div>
  <div class="k">Disk guard</div><div>{{if .GuardPath}}<code>{{.GuardPath}}</code> {{if .GuardOK}}<span class="tag ok">mounted</span>{{else}}<span class="tag bad">NOT mounted</span> — backups refuse to run until you mount it on the <a href="/admin/devices">Drives</a> page{{end}}{{else}}<span class="muted">none</span>{{end}}</div>
  <div class="k">Retention</div><div>{{.Retention}}{{if .RetentionErr}}<br><span class="poor">{{.RetentionErr}} — nothing is pruned until it's fixed under Settings.</span>{{end}}</div>
  <div class="k">Failure alerts</div><div>{{if .Notify}}<code>{{.Notify}}</code>{{else}}<span class="muted">none</span>{{end}}</div>
  {{if or .S3 .Keys.ID}}<div class="k">S3 storage keys</div><div>{{if .Keys.Stored}}<span class="tag ok">stored</span> <code>{{.Keys.ID}}</code>{{if .Keys.Region}} · region <code>{{.Keys.Region}}</code>{{end}}{{else}}<span class="tag bad">not stored</span>{{end}}</div>{{end}}
  <div class="k">Backup password</div><div>{{if .HasPassword}}<span class="tag ok">set</span>{{else}}<span class="tag bad">not set</span>{{end}}</div>
  <div class="k">restic</div><div>{{if .ResticOK}}installed{{if .ResticVersion}} · v{{.ResticVersion}}{{end}}{{else}}<span class="poor">not installed</span>{{end}}</div>
  {{if .Stats}}<div class="k">Repo size</div><div class="muted">{{.Stats}}</div>{{end}}
</div>
</section>

<section class="panel">
<div class="ph"><h2>Snapshots</h2>
<div class="row">
<button class="btn gray sm" {{if not .ResticOK}}data-off="1" disabled {{end}}data-slug="backup-init" data-confirm="" data-reload="1">Initialize repo</button>
<button class="btn gray sm" {{if not .ResticOK}}data-off="1" disabled {{end}}data-slug="backup-list" data-confirm="">List snapshots</button>
<button class="btn gray sm" {{if not .ResticOK}}data-off="1" disabled {{end}}data-slug="backup-verify" data-confirm="">Self-test backups</button>
<button class="btn gray sm" {{if not .ResticOK}}data-off="1" disabled {{end}}data-slug="backup-check" data-confirm="">Check backups</button>
<button class="btn gray sm" {{if not .ResticOK}}data-off="1" disabled {{end}}data-slug="backup-replicate" data-confirm="">Copy off-site</button>
<button class="btn gray sm" {{if not .ResticOK}}data-off="1" disabled {{end}}data-slug="backup-forget" data-confirm="Prune old snapshots beyond the retention policy? Pruned snapshots are gone for good." data-reload="1">Prune old snapshots</button>
</div></div>
<pre class="box">{{if .Snapshots}}{{.Snapshots}}{{else}}(no snapshots yet — set a destination, Initialize, then Back up now){{end}}</pre>
</section>

<section class="panel">
<div class="ph"><h2>Keep a copy yourself</h2>
<div class="row">
<button class="btn gray sm" {{if not .ResticOK}}data-off="1" disabled {{end}}data-slug="backup-download" data-confirm="" data-reload="1">Prepare download</button>
{{if .Download}}<a class="btn green sm" href="/admin/backup/download">Save {{.Download}}.tar ({{.DownloadSize}})</a>{{end}}
</div></div>
<p class="sub">The latest backup as one file, to keep on your own disk or computer. <b>Prepare download</b> copies the newest snapshot
into a small repository on this server (it needs room for one copy of your data); then save it from here. The file is encrypted:
it opens with the backup password, so keep that with it. To restore from it, unpack it and point the backups at the folder
(<code>hsctl backup config --repo &lt;folder&gt;</code>).</p>
</section>

<details class="panel"{{if not .Last.Known}} open{{end}}><summary>Settings</summary>
<form method="post" action="/admin/backup/config">
  <div class="field"><label for="repo">Destination</label>
  <input class="in" id="repo" name="repo" value="{{.Repo}}">
  <p class="hint">An external disk or another machine is strongly recommended. External disk: <code>/mnt/backup/restic</code> · another host: <code>sftp:user@host:/backups</code> · S3 storage, from any S3-compatible provider: <code>s3:https://&lt;endpoint&gt;/&lt;bucket&gt;/homeserver</code> (its keys go under S3 storage keys below). Only S3 storage can be reached by a server the apps are moved to.{{if .AwayOn}} The apps run on <b>{{.AwayOn}}</b>, which backs them up into this destination too: after changing it, move the apps to {{.AwayOn}} again on the <a href="/admin/apps#move">Apps</a> page.{{end}}</p></div>
  <div class="field"><label for="require_mount">Disk guard</label>
  <input class="in" id="require_mount" name="require_mount" value="{{.GuardPath}}" placeholder="/mnt/backup">
  <p class="hint">Backups refuse to run unless a disk is mounted here. Set automatically for <code>/mnt/…</code> and <code>/media/…</code> destinations; empty turns it off.</p></div>
  <fieldset><legend>How many snapshots to keep</legend>
  <div class="row">
  <label>Daily <input class="in" name="keep_daily" type="number" min="-1" value="{{.KeepDaily}}" style="width:6em"></label>
  <label>Weekly <input class="in" name="keep_weekly" type="number" min="-1" value="{{.KeepWeekly}}" style="width:6em"></label>
  <label>Monthly <input class="in" name="keep_monthly" type="number" min="-1" value="{{.KeepMonthly}}" style="width:6em"></label>
  </div>
  <input type="hidden" name="keep_rest" value="{{.KeepRest}}">
  <p class="hint">Older snapshots are pruned after each backup. Empty or 0 keeps none of that kind; -1 keeps all of them.{{if .KeepRest}} Also kept, from your config: <code>{{.KeepRest}}</code>.{{end}}</p>
  </fieldset>
  <div class="field"><label for="replica">Off-site replica (optional)</label>
  <input class="in" id="replica" name="replica" value="{{.Replica}}" placeholder="sftp:user@nas:/backups">
  <p class="hint">A second copy on another machine (SFTP) or S3 storage, made after every backup. A replica in S3 storage (<code>s3:https://&lt;endpoint&gt;/&lt;bucket&gt;/homeserver</code>) uses the keys stored under S3 storage keys below.</p></div>
  <div class="field"><label for="notify">Tell me when a backup fails (optional)</label>
  <input class="in" id="notify" name="notify" value="{{.Notify}}" placeholder="https://ntfy.sh/your-secret-topic">
  <p class="hint">A URL that gets a message, e.g. an <a href="https://ntfy.sh">ntfy</a> topic. Clearing this or the replica box and saving turns it off.</p></div>
  <button class="btn">Save settings</button>
</form>
</details>

<details class="panel" id="storage"{{if and .S3 (not .Keys.Stored)}} open{{end}}><summary>S3 storage keys {{if .Keys.Stored}}<span class="tag ok">stored</span>{{else if .S3}}<span class="tag bad">not stored</span>{{else}}<span class="tag">not needed</span>{{end}}</summary>
<p class="muted">Only for backups kept in S3 storage, or copied there as the off-site replica: the two keys your storage provider gave you for the bucket. They are kept on this server in <code>.backup-env</code>, and the secret is never shown again. A server the apps are moved to gets a copy, so that it can back them up itself.{{if not .S3}} Neither the destination nor the replica is in S3 storage right now, so none are needed.{{end}}</p>
<form method="post" action="/admin/backup/storage" autocomplete="off">
  <div class="cols">
  <div class="field"><label for="s3id">Access key ID</label>
  <input class="in" id="s3id" name="key_id" value="{{.Keys.ID}}" autocomplete="off" spellcheck="false"{{if not .Keys.ID}} required{{end}}></div>
  <div class="field"><label for="s3secret">Secret access key</label>
  <input class="in" id="s3secret" type="password" name="secret" autocomplete="new-password"{{if .Keys.HasSecret}} placeholder="(stored — leave empty to keep it)"{{else}} required{{end}}></div>
  </div>
  <div class="field"><label for="s3region">Region (optional)</label>
  <input class="in" id="s3region" name="region" value="{{.Keys.Region}}" autocomplete="off" spellcheck="false" placeholder="e.g. eu-central-1" style="max-width:20em">
  <p class="hint">Only if your provider asks for one. Emptying the box takes it out.</p></div>
  {{if .AwayOn}}<p class="hint" style="margin:0 0 12px">The apps run on <b>{{.AwayOn}}</b>, which backs them up with the keys it was given. After changing them here, move the apps to {{.AwayOn}} again on the <a href="/admin/apps#move">Apps</a> page: it moves nothing, and gives that server the new keys.</p>{{end}}
  <button class="btn gray">Save keys</button>
</form>
<p class="hint">After saving: <b>Initialize repo</b> makes the repository in a new bucket, <b>Back up now</b> takes the first backup, and <b>Check backups</b> shows whether the storage answers with these keys.</p>
</details>

<details class="panel"{{if not .HasPassword}} open{{end}}><summary>Backup password {{if .HasPassword}}<span class="tag ok">set</span>{{else}}<span class="tag bad">not set</span>{{end}}</summary>
<p class="muted">{{if .HasPassword}}It encrypts every backup — see it with Command Center → <b>Show logins</b>.{{else}}<b>Initialize repo</b> generates one. Have backups already (a new machine, a reinstall)? Enter the password they were made with.{{end}} Keep a copy off this machine: without it the backups can't be read.</p>
<form method="post" action="/admin/backup/password" autocomplete="off"{{if .HasPassword}} data-confirm="Change the backup password? The old one stops working for every snapshot."{{end}}>
  <div class="cols">
  <div class="field"><label for="bpw">{{if .HasPassword}}New password{{else}}Password{{end}}</label>
  <input class="in" id="bpw" type="password" name="password" autocomplete="new-password" required>
  <p class="hint">At least 12 characters for a new one.</p></div>
  <div class="field"><label for="bpw2">Again</label><input class="in" id="bpw2" type="password" name="confirm" autocomplete="new-password" required></div>
  </div>
  {{if .HasPassword}}<p class="hint" style="margin:0 0 12px">Changing it changes the repository's own password — and the off-site replica's — so every existing snapshot stays readable with the new one.</p>{{end}}
  <button class="btn gray">{{if .HasPassword}}Change password{{else}}Save password{{end}}</button>
</form>
</details>

<section class="panel danger">
<div class="ph" style="margin:0"><div><h2>Restore</h2><p class="hint">Recover the whole server from a snapshot: stops the stack, puts every volume back, starts it again.</p></div>
<a class="btn gray" href="/admin/backup/restore">Restore from a backup…</a></div>
</section>
{{foot .JobID}}` + shellEnd

const restoreTmpl = `{{head "Restore"}}{{shell "backup"}}
<div class="head"><div><h1>Restore from backup</h1><p class="sub">Disaster recovery — put a snapshot's data back into the stack.</p></div>
<a class="btn gray" href="/admin/backup">Cancel</a></div>
{{with .Flash}}{{if .Msg}}<div class="flash{{if .Err}} err{{end}}" role="status">{{.Msg}}</div>{{end}}{{end}}
<div class="banner"><b>This is destructive.</b> It stops all services, wipes every data volume and replaces it with the snapshot's contents, then starts everything again. Anything not in the snapshot is lost. The apps — including this dashboard — are offline for a few minutes; the next page tracks progress on its own.</div>

<section class="panel"><h2>Available snapshots</h2>
<pre class="box">{{if .Snapshots}}{{.Snapshots}}{{else}}(no snapshots / restic not available){{end}}</pre></section>

<section class="panel danger">
<form method="post" action="/admin/backup/restore" data-confirm="Really restore? All services will stop and their data will be overwritten from the backup.">
  <div class="cols">
  <div class="field"><label for="snapshot">Snapshot to restore</label>
  <input class="in" id="snapshot" name="snapshot" placeholder="latest" autocomplete="off"><p class="hint">Blank restores the latest.</p></div>
  <div class="field"><label for="confirm">Type <b>RESTORE</b> to confirm</label>
  <input class="in" id="confirm" name="confirm" autocomplete="off"></div>
  </div>
  <button class="btn red">Restore now</button>
</form>
</section>
{{foot ""}}` + shellEnd

// restoreProgressTmpl follows the restore job (jobs.go). It keeps polling through the window
// where Caddy (the proxy) is down mid-restore, shows the job's output as it lands, and ends with
// the outcome — including exactly what failed, if anything did.
const restoreProgressTmpl = `{{head "Restoring…"}}{{shell "backup"}}
<div class="head"><div><h1>Restoring…</h1><p class="sub">Putting your backup back into the stack.</p></div></div>
<div class="note" role="status" aria-live="polite"><span class="spin" id="spin"></span><span id="status">Restore in progress. The services — including this dashboard's proxy — go offline for a few minutes while it runs; <b>that's expected</b>. The restore runs on the server whether or not this page is open; it keeps checking on its own and updates when it's done.</span></div>
<p class="banner" id="hint" style="display:none">The server hasn't answered for a while. The stack is probably still restarting — keep waiting. If nothing changes after several more minutes, check on the server itself: <code>hsctl status</code>, and <code>journalctl -u hsctl-ui</code> for the dashboard's log.</p>
<div id="out" class="out" role="log" aria-live="polite" data-job="{{.JobID}}"></div>
<p class="foot" id="link" style="display:none"><a href="/admin/backup">← Back to Backups</a> · <a href="/admin">Overview</a></p>
<script>
(function(){
  var statusEl=document.getElementById('status'), spin=document.getElementById('spin'), out=document.getElementById('out'),
      link=document.getElementById('link'), hint=document.getElementById('hint'), id=out.dataset.job, from=0, fails=0;
  function finish(ok){
    spin.style.display='none'; hint.style.display='none'; link.style.display='';
    statusEl.textContent=ok ? 'Restore complete — every volume was put back and the stack is up.'
                            : 'Restore FAILED — the output below says what went wrong and what (if anything) was put back.';
    document.querySelector('.note').className=ok?'flash':'banner';
  }
  function poll(){
    fetch('/admin/job?id='+encodeURIComponent(id)+'&from='+from,{cache:'no-store'})
      .then(function(r){ if(r.status===404){ throw 'gone'; } if(!r.ok || r.redirected){ throw 'down'; } return r.json(); })
      .then(function(j){
        fails=0; hint.style.display='none';
        if(j.out){ out.textContent+=j.out; out.scrollTop=out.scrollHeight; }
        from=j.next;
        if(j.done){ finish(j.ok); } else { setTimeout(poll, 2000); }
      })
      .catch(function(e){
        if(e==='gone'){ spin.style.display='none'; link.style.display=''; statusEl.textContent='The dashboard restarted, so this restore\'s progress is gone. Check the Backups page and hsctl status on the server.'; return; }
        fails++; if(fails>=40){ hint.style.display=''; } setTimeout(poll, 3000); // proxy down mid-restore; keep trying
      });
  }
  poll();
})();
</script>
<div style="height:32px"></div>` + shellEnd

// certMissingTmpl is shown instead of the certificate when Caddy (which makes it) isn't running —
// the first thing a new household member clicks, so it explains rather than erroring.
const certMissingTmpl = `{{head "Certificate not ready"}}{{top "cert" "mid"}}
<h1>Certificate not ready yet</h1>
<p class="sub">There's nothing to download right now.</p>
<div class="panel">The server makes its certificate when its HTTPS proxy (Caddy) first starts, and that hasn't happened yet.
Ask whoever runs the server to start it (the admin page's <b>Start all</b>, or <code>hsctl up</code>), then try again.</div>
<p><a class="btn gray" href="/">Back to the apps</a></p>
` + topEnd

const helpTmpl = `{{head "Setup guide"}}{{top "guide" "mid"}}
<div class="md">{{.Body}}</div>
<p class="foot"><a href="/">← Back to the apps</a></p>
` + topEnd

const commandsTmpl = `{{head "Command Center"}}{{shell "commands"}}
<div class="head">
  <div><h1>Command Center</h1><p class="sub">Everything the server's control tool can do, one click each. Commands keep running if you leave this page.</p></div>
  <a class="btn gray" href="/admin/terminal">Open a terminal</a>
</div>
{{if and .Busy (not .JobID)}}<div class="note" role="status">Running now: {{.Busy}}</div>{{end}}
<div class="field"><input class="in" id="filter" type="search" placeholder="Find a command…" aria-label="Find a command" autocomplete="off"></div>
<p class="muted" id="nomatch" hidden>No command matches.</p>

{{range .Groups}}<section class="group"><h3>{{.Name}}</h3>
<div class="panel list">
{{range .Cmds}}<div class="item">
  <div><h4>{{.Title}}{{if .IsDestructive}}<span class="badge destructive">destructive</span>{{else if .IsCaution}}<span class="badge caution">changes things</span>{{end}}{{if .NeedsRoot}}<span class="badge root">needs root</span>{{end}}{{if .Slow}}<span class="badge slow">may take a while</span>{{end}}</h4>
  <p>{{.Desc}}</p></div>
  <button class="btn sm {{.BtnClass}}" data-slug="{{.Slug}}" data-confirm="{{.Confirm}}" data-ok="{{.Title}}" aria-label="Run: {{.Title}}">Run</button>
</div>
{{end}}</div></section>
{{end}}
{{foot .JobID}}
<script>
(function(){
  var box=document.getElementById('filter'), none=document.getElementById('nomatch');
  box.addEventListener('input',function(){
    var q=box.value.trim().toLowerCase(), any=false;
    document.querySelectorAll('section.group').forEach(function(g){
      var shown=0;
      g.querySelectorAll('.item').forEach(function(it){
        var hit=!q || it.textContent.toLowerCase().indexOf(q)>=0;
        it.hidden=!hit; if(hit) shown++;
      });
      g.hidden=!shown; if(shown) any=true;
    });
    none.hidden=any;
  });
})();
</script>` + shellEnd

const updatesTmpl = `{{head "Updates"}}{{shell "updates"}}
<div class="head">
  <div><h1>Updates</h1><p class="sub">See which apps have a newer version, and apply updates with a click.</p></div>
  <div class="row"><button class="btn" data-act="check">Check for updates</button>
  {{if .RoutineN}}<button class="btn green" data-post="/admin/updates/apply" data-body="name=all" data-reload="1" data-confirm="Apply all routine updates now? The updated apps will restart briefly. (Major upgrades are skipped.)">Apply all routine updates ({{.RoutineN}})</button>{{end}}</div>
</div>
{{if and .Busy (not .JobID)}}<div class="note" role="status">Running now: {{.Busy}}</div>{{end}}
{{if .Away}}<div class="note">Not checked or updated from here, because {{if eq (len .Away) 1}}it runs{{else}}they run{{end}} on another server: {{range $i, $a := .Away}}{{if $i}}, {{end}}{{$a}}{{end}}. An app there keeps the versions it was moved with. To update it, move it back to this server on the <a href="/admin/apps#move">Apps page</a>, update it here, and move it there again.</div>{{end}}

{{if .Checked}}
<section class="panel">
<div class="scroll"><table class="stack">
<tr><th>App</th><th>Installed</th><th>Status</th><th></th></tr>
{{range .Rows}}<tr>
  <td data-label="App">{{.Container}}</td>
  <td data-label="Installed"><code>{{.Image}}</code></td>
  <td data-label="Status">{{if .Stale}}<span class="tag warn">{{.State}}</span>{{if .Major}} <span class="badge caution">major upgrade</span>{{end}}{{else if eq .State "up to date"}}<span class="tag ok">up to date</span>{{else}}<span class="muted">{{.State}}</span>{{end}}</td>
  <td data-label="" style="text-align:right">{{if .Stale}}{{if .Major}}<button class="btn gray sm" data-post="/admin/updates/apply" data-body="name={{.Container}}" data-reload="1" data-ok="Update {{.Container}}" data-confirm="{{.Container}} is a MAJOR upgrade ({{.State}}). These can need manual migration steps and are skipped by &quot;apply all&quot; on purpose. Only continue if you have tried it in the sandbox and have a fresh backup. Apply now?">Update…</button>{{else}}<button class="btn green sm" data-post="/admin/updates/apply" data-body="name={{.Container}}" data-reload="1" data-ok="Update {{.Container}}" data-confirm="Update {{.Container}} now? It will restart briefly.">Update</button>{{end}}{{end}}</td>
</tr>{{end}}
</table></div>
<p class="hint">Checked {{.Age}} · registries are re-checked at apply time.</p>
</section>
{{if .StaleN}}<details class="more"><summary>Routine vs major updates</summary><p>Routine updates (new minor/patch versions) are safe to apply from here. <b>Major upgrades</b> — a new Nextcloud or database generation — can need manual steps, so they're never included in "apply all": try them in the sandbox first (see the README), make a fresh <a href="/admin/backup">backup</a>, then use their own Update button.</p></details>{{end}}
{{else}}
<div class="panel"><b>No check has run yet.</b> <span class="muted">Click <b>Check for updates</b> to compare every app against its registry — it takes half a minute or so.</span></div>
{{end}}
{{foot .JobID}}
<script>
async function stream(url, body, reload){
  var btns=document.querySelectorAll('button[data-act],button[data-post]');
  out.textContent=''; dockState('run','Checking for updates…'); showOut(true);
  btns.forEach(function(b){ b.disabled=true; });
  var ok=false;
  try{
    var res=await fetch(url,{method:'POST',headers:{'Content-Type':'application/x-www-form-urlencoded'},body:body});
    if(!res.ok){ out.textContent='error '+res.status+': '+(await res.text()); dockState('fail','The check did not start'); return; }
    var reader=res.body.getReader(), dec=new TextDecoder();
    for(;;){
      var step=await reader.read();
      if(step.done) break;
      out.textContent+=dec.decode(step.value,{stream:true});
      out.scrollTop=out.scrollHeight;
    }
    ok=out.textContent.trimEnd().endsWith('[done]');
    dockState(ok?'ok':'fail', ok?'Finished: Check for updates':'Failed: Check for updates');
  }catch(e){ out.textContent+='\nrequest failed: '+e; dockState('fail','Failed: Check for updates'); }
  finally{ btns.forEach(function(b){ b.disabled=false; }); }
  if(ok && reload){ setTimeout(function(){ location.href=location.pathname; }, 1200); }
}
document.querySelectorAll('button[data-act]').forEach(function(b){
  b.addEventListener('click',function(){ stream('/admin/updates/check','',true); });
});
</script>` + shellEnd

const devicesTmpl = `{{head "Drives"}}{{shell "drives"}}
<div class="head"><div><h1>Drives</h1><p class="sub">Storage attached to the server. Mount one to start using it — for example, as a backup destination.</p></div></div>
{{with .Flash}}{{if .Msg}}<div class="flash{{if .Err}} err{{end}}" role="status">{{.Msg}}</div>{{end}}{{end}}
{{if .Err}}<div class="banner">{{.Err}}</div>{{end}}
{{if and .GuardPath (not .GuardOK)}}<div class="note">Your backups require a disk mounted at <code>{{.GuardPath}}</code>, which isn't mounted right now — use the green <b>Mount for backups</b> button next to the right drive so the <a href="/admin/backup">Backups</a> page will run.</div>{{end}}

<section class="panel">
<div class="scroll"><table class="stack">
<tr><th>Device</th><th>Size</th><th>Format</th><th>Label</th><th>Mounted at</th><th></th></tr>
{{range .Rows}}<tr>
  <td data-label="Device"><code>{{.Path}}</code><br><span class="hint">{{.Parent}}{{if .Removable}} · removable{{end}}{{if .ReadOnly}} · read-only{{end}}</span></td>
  <td data-label="Size">{{.Size}}</td>
  <td data-label="Format">{{if .FSType}}{{.FSType}}{{else}}—{{end}}</td>
  <td data-label="Label">{{if .Label}}{{.Label}}{{else}}—{{end}}</td>
  <td data-label="Mounted at">{{if .Mountpoint}}<span class="tag ok">{{.Mountpoint}}</span>{{else}}<span class="muted">not mounted</span>{{end}}</td>
  <td data-label="">{{if .Ejectable}}<form method="post" action="/admin/devices/unmount" style="margin:0" data-confirm="Eject {{.Path}} (mounted at {{.Mountpoint}})? Make sure nothing is reading or writing it — no backup running."><input type="hidden" name="dev" value="{{.Path}}"><button class="btn gray sm">Eject</button></form>{{else if .Mountpoint}}<span class="hint">{{.Why}}</span>{{else if .Mountable}}<form method="post" action="/admin/devices/mount" class="row" style="margin:0 0 6px;flex-wrap:nowrap"><input type="hidden" name="dev" value="{{.Path}}"><input class="in" name="target" value="{{.Suggest}}" title="Mount directory — edit to mount it wherever you want" aria-label="Mount directory" style="width:170px;padding:5px 9px"><button class="btn sm">Mount</button></form>{{if and $.GuardPath (not $.GuardOK)}}<form method="post" action="/admin/devices/mount" style="margin:0" data-confirm="Mount {{.Path}} at {{$.GuardPath}} for backups?"><input type="hidden" name="dev" value="{{.Path}}"><input type="hidden" name="target" value="{{$.GuardPath}}"><button class="btn green sm">Mount for backups</button></form>{{end}}{{else}}<span class="hint">{{.Why}}</span>{{end}}</td>
</tr>{{else}}<tr><td colspan="6">No drives detected.</td></tr>{{end}}
</table></div>
</section>

<details class="more"><summary>How mounting works here</summary>
<p>You choose where each disk mounts — the box is pre-filled with a suggestion under <code>{{.MountAt}}</code>, but edit it to mount wherever you like (same as a manual <code>mount</code> on the server). Mounts are <b>temporary</b>: they clear on reboot and no permanent (fstab) entry is written, matching the by-hand way the backup disk is attached. After mounting a disk for backups, set it as the destination on the <a href="/admin/backup">Backups</a> page.</p></details>
{{foot ""}}` + shellEnd

const terminalTmpl = `{{head "Terminal"}}
<link rel="stylesheet" href="/admin/assets/xterm.css">
<style>#term{height:calc(100vh - 190px);min-height:320px;padding:8px;background:#0a0c10;border:1px solid var(--line);border-radius:var(--r)}</style>
{{shell "terminal" "wide"}}
<div class="head"><div><h1>Terminal</h1><p class="sub">A real shell on the server, running as root. Anything you type runs for real — treat it like sitting at the machine.</p></div></div>
<div id="term"></div>
<p class="foot" style="margin:10px 0 20px">Blank screen? Click it and press Enter. Only the admin login can reach this, and it isn't exposed outside your network.</p>
<script src="/admin/assets/xterm.js"></script>
<script src="/admin/assets/addon-fit.js"></script>
<script>
var term=new Terminal({cursorBlink:true,fontFamily:'ui-monospace,Menlo,Consolas,monospace',fontSize:14,theme:{background:'#0a0c10',foreground:'#e8eaf0'}});
var fit=new FitAddon.FitAddon(); term.loadAddon(fit);
term.open(document.getElementById('term')); fit.fit();
var proto=location.protocol==='https:'?'wss':'ws';
var ws=new WebSocket(proto+'://'+location.host+'/admin/terminal/ws'); ws.binaryType='arraybuffer';
var enc=new TextEncoder();
ws.onmessage=function(e){ term.write(typeof e.data==='string'?e.data:new Uint8Array(e.data)); };
function sendResize(){ if(ws.readyState===1){ fit.fit(); var inner={cols:term.cols,rows:term.rows}; ws.send(JSON.stringify({resize:inner})); } }
ws.onopen=function(){ sendResize(); term.focus(); };
ws.onclose=function(){ term.write('\r\n\r\n[disconnected — reload the page to reconnect]\r\n'); };
ws.onerror=function(){ term.write('\r\n[connection error]\r\n'); };
term.onData(function(d){ if(ws.readyState===1) ws.send(enc.encode(d)); });
addEventListener('resize',sendResize);
</script>` + shellEnd
