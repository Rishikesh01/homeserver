// Package layout is the stack's shape: which compose projects (folders) make it up and in what
// order they start, which containers and volumes belong to it, and the network they share.
package layout

// Services are the compose project folders in start order. Caddy is last so it can proxy the rest;
// stopping reverses the order.
var Services = []string{"vaultwarden", "nextcloud", "pihole", "stirling", "it-tools", "imagetools", "caddy"}

// Proxy is the reverse proxy's folder and container: the HTTPS front door, never an app.
const Proxy = "caddy"

// Core are the apps that need a generated .env (the tools run from compose defaults).
var Core = []string{"vaultwarden", "nextcloud", "pihole"}

// ContainerFilters match the stack's containers by name (docker matches substrings, so
// "nextcloud" covers nextcloud-app/-db/-redis).
var ContainerFilters = []string{"vaultwarden", "nextcloud", "pihole", "caddy", "stirling-pdf", "it-tools", "imagetools", "netbird", "nb-proxy"}

// Containers are every compose file's fixed container_name.
var Containers = []string{"caddy", "vaultwarden", "nextcloud-app", "nextcloud-db", "nextcloud-redis", "pihole", "stirling-pdf", "it-tools", "imagetools",
	"netbird-client", "netbird-server", "netbird-dashboard", "nb-proxy"}

// ComposeProjects are the volume-name prefixes compose has ever used for the stack
// ("<project>_<volume>", project = folder name).
var ComposeProjects = []string{"caddy", "vaultwarden", "nextcloud", "pihole", "stirling", "it-tools", "imagetools", "netbird-client", "controlplane"}

// EdgeNetwork is the shared reverse-proxy network Caddy and every app attach to (declared
// `external` in the compose files). It replaces host-published app ports: Caddy reaches each app
// by its container name over this network, so the apps expose no plaintext HTTP on the LAN.
const EdgeNetwork = "homeserver-edge"

// VPNOverlay is Caddy's VPN-mode compose overlay (the image with the DNS module, the VPN sites).
// VPN mode switches it on by naming it in caddy/.env's COMPOSE_FILE — VPNComposeFiles — which
// compose reads for every run in that folder.
const (
	VPNOverlay      = "docker-compose.vpn.yml"
	VPNComposeFiles = "docker-compose.yml:" + VPNOverlay
)

// ComposeOverride is the local override compose merges in by itself — but only while COMPOSE_FILE
// is unset, so VPN mode names it too when there is one.
const ComposeOverride = "docker-compose.override.yml"

// VPNHosts are the names VPN mode serves under the app domain, as caddy/vpn.caddy routes them:
// the dashboard, then each app's tile key (services.json).
var VPNHosts = []string{"dash", "vault", "cloud", "pihole", "pdf", "tools", "image"}

// NetBirdAdminHost is the VPN-only name, under the app domain, of a self-hosted control plane's
// admin dashboard. Caddy forwards it to the control plane's admin listener.
const NetBirdAdminHost = "netbird-admin"

// The NetBird projects. They're infrastructure like the proxy: never an app, never stopped with
// the apps, and only there once remote access is set up.
const (
	NetBirdClient = "netbird-client" // this box's own connection to the VPN (folder and container)
	ControlPlane  = "controlplane"   // the control plane's bundle, when it runs on this box
)

// Infra are the NetBird projects, in start order. Backups take their volumes and settings along
// with the apps': this box's identity on the VPN, and the control plane's database when it runs
// here (losing that means every device joining again).
var Infra = []string{ControlPlane, NetBirdClient}

// InfraFiles are the settings files of the NetBird projects that backups keep (the secrets among
// them: the control plane's database key, the setup key).
var InfraFiles = []string{"controlplane/.env", "controlplane/config.yaml", "netbird-client/.env"}

// The apps whose data needs special care in a backup.
const (
	Vaultwarden       = "vaultwarden"         // container
	VaultwardenVolume = "vaultwarden_vw-data" // its data volume
	NextcloudApp      = "nextcloud-app"
	NextcloudDB       = "nextcloud-db" // the Postgres container
	NextcloudFolder   = "nextcloud"    // its compose project (holds nextcloud/.env)
	NextcloudDBSvc    = "db"           // the database's compose service
)

// NextcloudDBVolumes are the names Nextcloud's Postgres data volume has had, newest first: the
// compose file moved to a fresh volume for the Postgres 18 data layout.
var NextcloudDBVolumes = []string{"nextcloud_db-data-v18", "nextcloud_db-data"}

// CacheVolumes are volumes a backup skips: pure caches the service rebuilds on its own.
var CacheVolumes = map[string]bool{
	"nextcloud_redis-data": true, // Nextcloud's Redis cache + file locks; rebuilt on start
}

// CaddyCA is where Caddy keeps the root certificate of its local CA, inside its container.
const CaddyCA = "/data/caddy/pki/authorities/local/root.crt"

// Apps are the switchable compose projects, in start order: everything but the proxy.
func Apps() []string {
	var out []string
	for _, s := range Services {
		if s != Proxy {
			out = append(out, s)
		}
	}
	return out
}

// IsApp reports whether dir is one of the switchable apps.
func IsApp(dir string) bool {
	for _, d := range Apps() {
		if d == dir {
			return true
		}
	}
	return false
}

// FolderFor maps a container name to its compose folder (nextcloud-db -> nextcloud,
// stirling-pdf -> stirling; the rest match).
func FolderFor(container string) string {
	switch {
	case len(container) >= 9 && container[:9] == "nextcloud":
		return "nextcloud"
	case container == "stirling-pdf":
		return "stirling"
	case container == "netbird-server", container == "netbird-dashboard", container == "nb-proxy":
		return ControlPlane
	}
	return container
}
