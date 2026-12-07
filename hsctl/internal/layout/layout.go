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
	NetBirdServer     = "netbird-server"            // the control plane's container
	NetBirdVolume     = "controlplane_netbird-data" // its databases
	Vaultwarden       = "vaultwarden"               // container
	VaultwardenVolume = "vaultwarden_vw-data"       // its data volume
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

// Web is how an app's web interface is reached: its name under the app domain in VPN mode, the
// compose service (and its port) Caddy forwards to, and the HTTPS port Caddy serves it on at the
// LAN address — the key that holds it in caddy/.env, and the default when the key is unset.
type Web struct {
	Host    string // its VPN name's first label: vault.<app domain>
	Service string // the compose service that answers
	Port    int    // the port it answers on, inside its container
	PortKey string // caddy/.env's key for the app's HTTPS port on the LAN
	LANPort int    // that port's default
}

// AppWeb is each app's web interface, by compose folder (the same names, upstreams and ports as
// caddy/vpn.caddy and caddy/docker-compose.yml give Caddy).
var AppWeb = map[string]Web{
	"vaultwarden": {"vault", "vaultwarden", 80, "VAULT_HTTPS", 8443},
	"nextcloud":   {"cloud", "app", 80, "CLOUD_HTTPS", 8444},
	"pihole":      {"pihole", "pihole", 80, "PIHOLE_HTTPS", 8445},
	"stirling":    {"pdf", "stirling-pdf", 8080, "STIRLING_HTTPS", 8446},
	"it-tools":    {"tools", "it-tools", 80, "ITTOOLS_HTTPS", 8447},
	"imagetools":  {"image", "imagetools", 80, "IMAGETOOLS_HTTPS", 8448},
}

// What hsctl keeps on another server an app was moved to (hsctl apps move), in the login user's home.
const (
	// ServerBase is the folder the compose folders go under there: each moved app's, the front
	// door's and, on a machine of the operator's own, the NetBird client's. It's hsctl's own, and
	// not the ~/homeserver the control plane's bundle lives under on its VPS: a machine of the
	// operator's may well have a checkout by that name.
	ServerBase = "homeserver-apps"
	// ServerMarker is the file in a folder there that says hsctl put the folder there, so that it
	// — and the containers and volumes that go with it — are hsctl's to replace and delete.
	ServerMarker = ".moved-by-hsctl"
	// FrontDoor is the compose folder, and FrontDoorContainer the container, of the Caddy that
	// serves the VPN names of the apps on that server.
	FrontDoor          = "front-door"
	FrontDoorContainer = "homeserver-front-door"
)

// HomeOnly are the apps that only make sense on the home network, with the reason: they can't be
// moved to another server.
var HomeOnly = map[string]string{
	"pihole": "it answers the home network's DNS, so it has to stay on the home network",
}

// AppContainers are the fixed container names of one app's compose project.
func AppContainers(app string) []string {
	var out []string
	for _, c := range Containers {
		if FolderFor(c) == app {
			out = append(out, c)
		}
	}
	return out
}
