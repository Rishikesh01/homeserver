// probe is what the e2e rig's scenarios look at the rig with (e2e/README.md). It is a static
// binary that the rig mounts into its containers, so a check runs where the question is asked:
// on the homeserver, on the phone, on a machine that is not on the VPN.
//
//	probe http [-k] URL      the status line's code, the Location header and the body; it gives
//	                         up after PROBE_TIMEOUT seconds (60)
//	probe tcp HOST:PORT      exits 0 when the port accepts a connection within 5 s
//	probe dns NAME           the name's addresses, one per line, from this machine's resolver
//	probe data seed          put the fake data into Vaultwarden, Nextcloud and Pi-hole
//	probe data check         verify it is all there and whole; exits 1 when it isn't
//	probe data add NAME USER PASSWORD    one more login in the vault
//	probe data put PATH CONTENT          one more file in Nextcloud
//	probe data items         the names of the vault's logins
//
// data reads where the apps are and how to log in from the environment: VW_URL, NC_URL, PH_URL,
// VW_PASS (the vault's master password), NC_PASS, PH_PASS. ONLY limits it to some apps
// ("vault,cloud,pihole"). EXTRA lists logins check expects beside the seeded ones
// ("Name:user:password,…"), EXTRA_FILES files ("path=content,…"), ABSENT logins that must not be
// there ("Name,…").
//
// A URL whose host is an IP address is the LAN side, where Caddy serves its own certificate: it
// isn't verified. A name must show a certificate the machine trusts (SSL_CERT_FILE: the rig's
// bundle, which holds the test ACME server's root).
package main

import (
	"bytes"
	"crypto/aes"
	"crypto/cipher"
	"crypto/hkdf"
	"crypto/hmac"
	"crypto/pbkdf2"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"net"
	"net/http"
	"net/url"
	"os"
	"slices"
	"strconv"
	"strings"
	"time"
)

func main() {
	if len(os.Args) < 2 {
		die("usage: probe http|tcp|dns|data …")
	}
	var err error
	switch args := os.Args[2:]; os.Args[1] {
	case "http":
		err = httpGet(args)
	case "tcp":
		err = need(args, 1, func() error {
			c, err := net.DialTimeout("tcp", args[0], 5*time.Second)
			if err == nil {
				c.Close()
			}
			return err
		})
	case "dns":
		err = need(args, 1, func() error {
			addrs, err := net.LookupHost(args[0])
			for _, a := range addrs {
				fmt.Println(a)
			}
			return err
		})
	case "data":
		err = data(args)
	default:
		die("unknown command " + os.Args[1])
	}
	if err != nil {
		die(err.Error())
	}
}

func die(msg string) {
	fmt.Fprintln(os.Stderr, "probe: "+msg)
	os.Exit(1)
}

func need(args []string, n int, run func() error) error {
	if len(args) != n {
		return fmt.Errorf("takes %d argument(s)", n)
	}
	return run()
}

// client verifies a name's certificate and not an IP address's (see the package comment), and
// follows no redirect: where an app sends its visitor is one of the things looked at.
func client(insecure bool) *http.Client {
	timeout := 60 * time.Second
	if s, err := strconv.Atoi(os.Getenv("PROBE_TIMEOUT")); err == nil && s > 0 {
		timeout = time.Duration(s) * time.Second
	}
	return &http.Client{Timeout: timeout,
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
		Transport:     &http.Transport{DisableKeepAlives: true, TLSClientConfig: &tls.Config{InsecureSkipVerify: insecure}}}
}

func isIP(rawURL string) bool {
	u, err := url.Parse(rawURL)
	return err == nil && net.ParseIP(u.Hostname()) != nil
}

func httpGet(args []string) error {
	insecure := len(args) > 0 && args[0] == "-k"
	if insecure {
		args = args[1:]
	}
	return need(args, 1, func() error {
		resp, err := client(insecure || isIP(args[0])).Get(args[0])
		if err != nil {
			return err
		}
		defer resp.Body.Close()
		body, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
		fmt.Printf("%d\nLocation: %s\n%s\n", resp.StatusCode, resp.Header.Get("Location"), body)
		return nil
	})
}

// ---- the fake data ------------------------------------------------------------

const (
	email    = "alice@family.test"
	kdfIters = 600000
	denied   = "ads.tracker-e2e.test"
)

var (
	files = map[string]string{
		"Family/holiday-plan.md": "# Holiday\n- book the ferry\n- pack the tent\n",
		"Family/budget.csv":      "month,rent,food\njan,900,410\nfeb,900,385\n",
		"Photos/readme.txt":      "a pretend photo folder for the e2e test\n",
		"notes.txt":              "written before remote access was switched on\n",
	}
	// Pretend logins: what a family's vault might hold. They open nothing.
	logins = map[string][2]string{
		"Home router":         {"admin", "pretend-router-login"},
		"Electricity account": {"alice", "pretend-electricity-login"},
		"Streaming":           {"family@family.test", "pretend-streaming-login"},
	}
)

type apps struct {
	vw, nc, ph             string
	vwPass, ncPass, phPass string
	only                   map[string]bool
}

func fromEnv() apps {
	a := apps{vw: os.Getenv("VW_URL"), nc: os.Getenv("NC_URL"), ph: os.Getenv("PH_URL"),
		vwPass: os.Getenv("VW_PASS"), ncPass: os.Getenv("NC_PASS"), phPass: os.Getenv("PH_PASS"), only: map[string]bool{}}
	only := os.Getenv("ONLY")
	if only == "" {
		only = "vault,cloud,pihole"
	}
	for _, o := range strings.Split(only, ",") {
		a.only[o] = true
	}
	return a
}

func data(args []string) error {
	if len(args) == 0 {
		return errors.New("data seed|check|add|put|items")
	}
	a := fromEnv()
	switch args[0] {
	case "seed":
		return a.seed()
	case "check":
		return a.check()
	case "items":
		v, err := a.openVault(false)
		if err != nil {
			return err
		}
		got, err := v.logins()
		fmt.Println(strings.Join(slices.Sorted(maps.Keys(got)), ", "))
		return err
	case "add":
		return need(args[1:], 3, func() error {
			v, err := a.openVault(false)
			if err != nil {
				return err
			}
			return v.add(args[1], args[2], args[3], "added by the e2e rig")
		})
	case "put":
		return need(args[1:], 2, func() error { return a.put(args[1], args[2]) })
	}
	return errors.New("data seed|check|add|put|items")
}

// do sends one request and returns the status and the body.
func do(method, rawURL string, hdr map[string]string, body []byte) (int, []byte, error) {
	req, err := http.NewRequest(method, rawURL, bytes.NewReader(body))
	if err != nil {
		return 0, nil, err
	}
	for k, v := range hdr {
		req.Header.Set(k, v)
	}
	resp, err := client(isIP(rawURL)).Do(req)
	if err != nil {
		return 0, nil, err
	}
	defer resp.Body.Close()
	out, err := io.ReadAll(resp.Body)
	return resp.StatusCode, out, err
}

func doJSON(method, rawURL string, hdr map[string]string, in, out any) error {
	var body []byte
	h := map[string]string{}
	maps.Copy(h, hdr)
	if in != nil {
		body, _ = json.Marshal(in)
		h["Content-Type"] = "application/json"
	}
	code, resp, err := do(method, rawURL, h, body)
	if err != nil {
		return err
	}
	if code >= 400 {
		return fmt.Errorf("%s %s: %d %.300s", method, rawURL, code, resp)
	}
	if out != nil {
		return json.Unmarshal(resp, out)
	}
	return nil
}

func basic(user, pass string) map[string]string {
	return map[string]string{"Authorization": "Basic " + base64.StdEncoding.EncodeToString([]byte(user+":"+pass))}
}

func (a apps) put(path, content string) error {
	code, body, err := do("PUT", a.nc+"/remote.php/dav/files/admin/"+path, basic("admin", a.ncPass), []byte(content))
	if err == nil && code >= 400 {
		err = fmt.Errorf("%d %.200s", code, body)
	}
	if err != nil {
		return fmt.Errorf("nextcloud put %s: %w", path, err)
	}
	return nil
}

func (a apps) seed() error {
	v, err := a.openVault(true)
	if err != nil {
		return err
	}
	have, err := v.logins()
	if err != nil {
		return err
	}
	for name, l := range logins {
		if _, ok := have[name]; ok {
			continue
		}
		if err := v.add(name, l[0], l[1], "seeded by the e2e rig"); err != nil {
			return err
		}
	}
	for _, dir := range []string{"Family", "Photos"} {
		_, _, _ = do("MKCOL", a.nc+"/remote.php/dav/files/admin/"+dir, basic("admin", a.ncPass), nil) // 405 when it's there
	}
	for path, content := range files {
		if err := a.put(path, content); err != nil {
			return err
		}
	}
	sid, err := a.pihole()
	if err != nil {
		return err
	}
	code, body, err := do("POST", a.ph+"/api/domains/deny/exact", map[string]string{"sid": sid, "Content-Type": "application/json"},
		[]byte(`{"domain":"`+denied+`","comment":"e2e"}`))
	if err != nil || code >= 500 {
		return fmt.Errorf("pihole deny: %d %.200s %v", code, body, err)
	}
	fmt.Println("seeded: the vault's logins, Nextcloud's files, Pi-hole's deny entry")
	return nil
}

func (a apps) pihole() (string, error) {
	var auth struct {
		Session struct {
			SID string `json:"sid"`
		} `json:"session"`
	}
	if err := doJSON("POST", a.ph+"/api/auth", nil, map[string]string{"password": a.phPass}, &auth); err != nil {
		return "", fmt.Errorf("pihole: %w", err)
	}
	return auth.Session.SID, nil
}

func (a apps) check() error {
	var bad, ok []string
	if a.only["vault"] {
		want := map[string][2]string{}
		maps.Copy(want, logins)
		for _, x := range strings.Split(os.Getenv("EXTRA"), ",") {
			if p := strings.SplitN(x, ":", 3); len(p) == 3 {
				want[p[0]] = [2]string{p[1], p[2]}
			}
		}
		v, err := a.openVault(false)
		var got map[string][2]string
		if err == nil {
			got, err = v.logins()
		}
		// Every wanted login is there and decrypts to what was put in; none of the ABSENT ones is.
		// More than that is fine: a rig that was used before holds what earlier runs added.
		whole := err == nil
		for name, l := range want {
			whole = whole && got[name] == l
		}
		for _, name := range strings.Split(os.Getenv("ABSENT"), ",") {
			if _, there := got[name]; there && name != "" {
				whole = false
			}
		}
		switch {
		case err != nil:
			bad = append(bad, "vaultwarden: "+err.Error())
		case !whole:
			bad = append(bad, fmt.Sprintf("the vault's logins are %v, want %v and not %q", slices.Sorted(maps.Keys(got)), slices.Sorted(maps.Keys(want)), os.Getenv("ABSENT")))
		default:
			ok = append(ok, fmt.Sprintf("%d vault logins decrypt (%s)", len(want), a.vw))
		}
	}
	if a.only["cloud"] {
		want := map[string]string{}
		maps.Copy(want, files)
		for _, x := range strings.Split(os.Getenv("EXTRA_FILES"), ",") {
			if k, v, found := strings.Cut(x, "="); found {
				want[k] = v
			}
		}
		n := len(bad)
		for _, path := range slices.Sorted(maps.Keys(want)) {
			code, body, err := do("GET", a.nc+"/remote.php/dav/files/admin/"+path, basic("admin", a.ncPass), nil)
			if err != nil || code != 200 || string(body) != want[path] {
				bad = append(bad, fmt.Sprintf("nextcloud %s: %d %v", path, code, err))
			}
		}
		if len(bad) == n {
			ok = append(ok, fmt.Sprintf("%d Nextcloud files match (%s)", len(want), a.nc))
		}
	}
	if a.only["pihole"] {
		var list struct {
			Domains []struct {
				Domain string `json:"domain"`
			} `json:"domains"`
		}
		sid, err := a.pihole()
		if err == nil {
			err = doJSON("GET", a.ph+"/api/domains/deny/exact", map[string]string{"sid": sid}, nil, &list)
			_, _, _ = do("DELETE", a.ph+"/api/auth", map[string]string{"sid": sid}, nil)
		}
		found := false
		for _, d := range list.Domains {
			found = found || d.Domain == denied
		}
		switch {
		case err != nil:
			bad = append(bad, "pihole: "+err.Error())
		case !found:
			bad = append(bad, "pihole's deny list lacks "+denied)
		default:
			ok = append(ok, "Pi-hole's deny entry is there")
		}
	}
	if len(bad) > 0 {
		return errors.New("DATA PROBLEMS:\n  " + strings.Join(bad, "\n  "))
	}
	fmt.Println("DATA OK: " + strings.Join(ok, ", "))
	return nil
}

// ---- the vault, as Bitwarden's clients use it -----------------------------------

// vault is a session with Vaultwarden. Everything in a vault is encrypted on the client with a
// key only the master password opens, so reading a login back proves the data is whole.
type vault struct {
	url, userID string
	auth        map[string]string
	sym         []byte // the account's key: 32 bytes to encrypt with, 32 to sign with
}

// masterKeys derives, from the master password, what the server is shown at login (hash) and the
// key that opens the account's key (stretched).
func (a apps) masterKeys() (hash string, stretched []byte, err error) {
	mk, err := pbkdf2.Key(sha256.New, a.vwPass, []byte(email), kdfIters, 32)
	if err != nil {
		return "", nil, err
	}
	h, _ := pbkdf2.Key(sha256.New, string(mk), []byte(a.vwPass), 1, 32)
	enc, _ := hkdf.Expand(sha256.New, mk, "enc", 32)
	mac, _ := hkdf.Expand(sha256.New, mk, "mac", 32)
	return base64.StdEncoding.EncodeToString(h), append(enc, mac...), nil
}

func (a apps) login(hash string) (map[string]string, error) {
	form := url.Values{"grant_type": {"password"}, "username": {email}, "password": {hash}, "scope": {"api offline_access"},
		"client_id": {"web"}, "deviceType": {"9"}, "deviceIdentifier": {randomUUID()}, "deviceName": {"e2e"}}
	code, body, err := do("POST", a.vw+"/identity/connect/token", map[string]string{"Content-Type": "application/x-www-form-urlencoded",
		"Bitwarden-Client-Name": "web", "Bitwarden-Client-Version": "2026.1.0", "Device-Type": "9"}, []byte(form.Encode()))
	if err != nil {
		return nil, err
	}
	var tok struct {
		AccessToken string `json:"access_token"`
	}
	if code != 200 || json.Unmarshal(body, &tok) != nil || tok.AccessToken == "" {
		return nil, fmt.Errorf("vaultwarden login: %d %.200s", code, body)
	}
	return map[string]string{"Authorization": "Bearer " + tok.AccessToken}, nil
}

// openVault logs in; with register, it makes the account first when there is none.
func (a apps) openVault(register bool) (*vault, error) {
	if a.vwPass == "" {
		return nil, errors.New("VW_PASS is not set")
	}
	hash, stretched, err := a.masterKeys()
	if err != nil {
		return nil, err
	}
	auth, err := a.login(hash)
	if err != nil && register {
		if err = a.register(hash, stretched); err == nil {
			auth, err = a.login(hash)
		}
	}
	if err != nil {
		return nil, err
	}
	var prof struct {
		ID  string `json:"id"`
		Key string `json:"key"`
	}
	if err := doJSON("GET", a.vw+"/api/accounts/profile", auth, nil, &prof); err != nil {
		return nil, err
	}
	sym, err := decrypt(prof.Key, stretched)
	if err != nil {
		return nil, fmt.Errorf("the account's key: %w", err)
	}
	return &vault{url: a.vw, userID: prof.ID, auth: auth, sym: sym}, nil
}

func (a apps) register(hash string, stretched []byte) error {
	sym := make([]byte, 64)
	_, _ = rand.Read(sym)
	priv, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		return err
	}
	pub, _ := x509.MarshalPKIXPublicKey(&priv.PublicKey)
	der, _ := x509.MarshalPKCS8PrivateKey(priv)
	code, token, err := do("POST", a.vw+"/identity/accounts/register/send-verification-email",
		map[string]string{"Content-Type": "application/json"}, []byte(`{"email":"`+email+`","name":"Alice"}`))
	if err != nil || code >= 400 {
		return fmt.Errorf("vaultwarden register: %d %.200s %v", code, token, err)
	}
	return doJSON("POST", a.vw+"/identity/accounts/register/finish", nil, map[string]any{
		"email": email, "name": "Alice", "masterPasswordHash": hash, "masterPasswordHint": "",
		"userSymmetricKey": encrypt(sym, stretched), "kdf": 0, "kdfIterations": kdfIters,
		"emailVerificationToken": strings.Trim(strings.TrimSpace(string(token)), `"`),
		"userAsymmetricKeys":     map[string]string{"publicKey": base64.StdEncoding.EncodeToString(pub), "encryptedPrivateKey": encrypt(der, sym)},
	}, nil)
}

// logins is the vault's logins, decrypted: name → user, password.
func (v *vault) logins() (map[string][2]string, error) {
	var sync struct {
		Ciphers []struct {
			Name  string `json:"name"`
			Login struct {
				Username string `json:"username"`
				Password string `json:"password"`
			} `json:"login"`
		} `json:"ciphers"`
	}
	if err := doJSON("GET", v.url+"/api/sync", v.auth, nil, &sync); err != nil {
		return nil, err
	}
	out := map[string][2]string{}
	for _, c := range sync.Ciphers {
		var plain [3]string
		for i, field := range []string{c.Name, c.Login.Username, c.Login.Password} {
			b, err := decrypt(field, v.sym)
			if err != nil {
				return nil, fmt.Errorf("a login doesn't decrypt: %w", err)
			}
			plain[i] = string(b)
		}
		out[plain[0]] = [2]string{plain[1], plain[2]}
	}
	return out, nil
}

func (v *vault) add(name, user, pass, note string) error {
	return doJSON("POST", v.url+"/api/ciphers", v.auth, map[string]any{"type": 1, "name": encrypt([]byte(name), v.sym),
		"notes": encrypt([]byte(note), v.sym), "encryptedFor": v.userID,
		"login": map[string]string{"username": encrypt([]byte(user), v.sym), "password": encrypt([]byte(pass), v.sym)}}, nil)
}

// encrypt is Bitwarden's "type 2" string: AES-256-CBC with an HMAC-SHA256 over iv and ciphertext.
func encrypt(plain, key []byte) string {
	iv := make([]byte, aes.BlockSize)
	_, _ = rand.Read(iv)
	pad := aes.BlockSize - len(plain)%aes.BlockSize
	padded := append(bytes.Clone(plain), bytes.Repeat([]byte{byte(pad)}, pad)...)
	block, _ := aes.NewCipher(key[:32])
	ct := make([]byte, len(padded))
	cipher.NewCBCEncrypter(block, iv).CryptBlocks(ct, padded)
	b64 := base64.StdEncoding.EncodeToString
	return "2." + b64(iv) + "|" + b64(ct) + "|" + b64(sign(key[32:], iv, ct))
}

func decrypt(s string, key []byte) ([]byte, error) {
	parts := strings.Split(strings.TrimPrefix(s, "2."), "|")
	if !strings.HasPrefix(s, "2.") || len(parts) != 3 || len(key) != 64 {
		return nil, errors.New("not a type 2 encrypted string")
	}
	var raw [3][]byte
	for i, p := range parts {
		b, err := base64.StdEncoding.DecodeString(p)
		if err != nil {
			return nil, err
		}
		raw[i] = b
	}
	iv, ct, mac := raw[0], raw[1], raw[2]
	if !hmac.Equal(mac, sign(key[32:], iv, ct)) {
		return nil, errors.New("wrong key or damaged data (the MAC doesn't match)")
	}
	if len(iv) != aes.BlockSize || len(ct) == 0 || len(ct)%aes.BlockSize != 0 {
		return nil, errors.New("damaged data")
	}
	block, _ := aes.NewCipher(key[:32])
	plain := make([]byte, len(ct))
	cipher.NewCBCDecrypter(block, iv).CryptBlocks(plain, ct)
	pad := int(plain[len(plain)-1])
	if pad == 0 || pad > aes.BlockSize || pad > len(plain) {
		return nil, errors.New("damaged data (padding)")
	}
	return plain[:len(plain)-pad], nil
}

func sign(key, iv, ct []byte) []byte {
	m := hmac.New(sha256.New, key)
	m.Write(iv)
	m.Write(ct)
	return m.Sum(nil)
}

func randomUUID() string {
	b := make([]byte, 16)
	_, _ = rand.Read(b)
	b[6], b[8] = b[6]&0x0f|0x40, b[8]&0x3f|0x80
	return fmt.Sprintf("%x-%x-%x-%x-%x", b[:4], b[4:6], b[6:8], b[8:10], b[10:])
}
