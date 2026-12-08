// The e2e rig's "internet" (e2e/README.md): public DNS for the test zone, a pretend Cloudflare API,
// a pretend 1.1.1.1/cdn-cgi/trace, Let's Encrypt's names in front of the Pebble test ACME server,
// and AWS's names in front of the pretend AWS. Test rig only: it checks no credentials.
package main

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/json"
	"encoding/pem"
	"fmt"
	"io"
	"log"
	"math/big"
	"net"
	"net/http"
	"net/http/httputil"
	"net/url"
	"os"
	"strings"
	"sync"
	"time"

	"github.com/miekg/dns"
)

var (
	zone     = env("ZONE", "homelab.test")
	selfIP   = env("SELF_IP", "203.0.113.53")
	pebble   = env("PEBBLE", "203.0.113.14")
	upstream = env("UPSTREAM", "8.8.8.8:53")
	floci    = env("FLOCI", "203.0.113.66")
	outDir   = env("OUT", "/out")
	zoneID   = strings.Repeat("0123456789abcdef", 2) // the shape of a Cloudflare zone id; it names nothing real
)

func env(k, d string) string {
	if v := os.Getenv(k); v != "" {
		return v
	}
	return d
}

type record struct {
	ID         string         `json:"id"`
	Name       string         `json:"name"`
	Type       string         `json:"type"`
	Content    string         `json:"content"`
	TTL        float64        `json:"ttl"`
	Proxied    bool           `json:"proxied"`
	Proxiable  bool           `json:"proxiable"`
	Comment    string         `json:"comment,omitempty"`
	Tags       []string       `json:"tags"`
	Settings   map[string]any `json:"settings"`
	Meta       map[string]any `json:"meta"`
	CreatedOn  string         `json:"created_on"`
	ModifiedOn string         `json:"modified_on"`
}

var (
	mu      sync.Mutex
	records = map[string]*record{}
	seq     int
)

// ---- DNS ----

func hijacked(name string) bool {
	switch strings.TrimSuffix(strings.ToLower(name), ".") {
	case "api.cloudflare.com", "acme-v02.api.letsencrypt.org", "acme-staging-v02.api.letsencrypt.org":
		return true
	}
	return false
}

// aws reports whether name is an AWS API endpoint: the rig answers those from the fake AWS (floci),
// so the throwaway keys never reach the real one.
func aws(name string) bool {
	return strings.HasSuffix(strings.TrimSuffix(strings.ToLower(name), "."), ".amazonaws.com")
}

// blocked are the other cloud APIs hsctl knows how to ask: in the rig they don't exist.
func blocked(name string) bool {
	n := strings.TrimSuffix(strings.ToLower(name), ".")
	return n == "digitalocean.com" || strings.HasSuffix(n, ".digitalocean.com")
}

func soa() dns.RR {
	rr, _ := dns.NewRR(fmt.Sprintf("%s. 60 IN SOA ns1.%s. hostmaster.%s. 1 3600 600 86400 60", zone, zone, zone))
	return rr
}

func serveDNS(w dns.ResponseWriter, r *dns.Msg) {
	q := r.Question[0]
	name := strings.TrimSuffix(strings.ToLower(q.Name), ".")
	m := new(dns.Msg)
	m.SetReply(r)
	m.Authoritative = true
	switch {
	case blocked(name):
		m.Rcode = dns.RcodeNameError
	case hijacked(name), aws(name):
		if q.Qtype == dns.TypeA {
			rr, _ := dns.NewRR(fmt.Sprintf("%s 60 IN A %s", q.Name, selfIP))
			m.Answer = append(m.Answer, rr)
		}
	case name == zone || strings.HasSuffix(name, "."+zone):
		found := false
		mu.Lock()
		for _, rec := range records {
			if strings.ToLower(rec.Name) != name {
				continue
			}
			found = true
			if dns.StringToType[rec.Type] != q.Qtype {
				continue
			}
			var rr dns.RR
			switch rec.Type {
			case "A":
				rr, _ = dns.NewRR(fmt.Sprintf("%s 60 IN A %s", q.Name, rec.Content))
			case "TXT":
				rr = &dns.TXT{Hdr: dns.RR_Header{Name: q.Name, Rrtype: dns.TypeTXT, Class: dns.ClassINET, Ttl: 1},
					Txt: []string{strings.Trim(rec.Content, `"`)}}
			}
			if rr != nil {
				m.Answer = append(m.Answer, rr)
			}
		}
		mu.Unlock()
		switch {
		case name == zone && q.Qtype == dns.TypeSOA:
			m.Answer = append(m.Answer, soa())
		case name == zone && q.Qtype == dns.TypeNS:
			rr, _ := dns.NewRR(fmt.Sprintf("%s. 60 IN NS ns1.%s.", zone, zone))
			m.Answer = append(m.Answer, rr)
		case name == "ns1."+zone && q.Qtype == dns.TypeA:
			rr, _ := dns.NewRR(fmt.Sprintf("%s 60 IN A %s", q.Name, selfIP))
			m.Answer = append(m.Answer, rr)
		case len(m.Answer) == 0:
			m.Ns = append(m.Ns, soa())
			if !found && name != zone && name != "ns1."+zone {
				m.Rcode = dns.RcodeNameError
			}
		}
		log.Printf("dns %s %s from %s -> rcode %d, %d answers", dns.TypeToString[q.Qtype], name, w.RemoteAddr(), m.Rcode, len(m.Answer))
	default:
		c := &dns.Client{Timeout: 4 * time.Second}
		resp, _, err := c.Exchange(r, upstream)
		if err == nil && resp.Truncated {
			c.Net = "tcp"
			resp, _, err = c.Exchange(r, upstream)
		}
		if err != nil {
			m.Rcode = dns.RcodeServerFailure
			break
		}
		_ = w.WriteMsg(resp)
		return
	}
	_ = w.WriteMsg(m)
}

// ---- Cloudflare API ----

func envelope(w http.ResponseWriter, code int, result any, extra map[string]any) {
	body := map[string]any{"success": code < 400, "errors": []any{}, "messages": []any{}, "result": result}
	if code >= 400 {
		body["errors"] = []any{map[string]any{"code": 81044, "message": fmt.Sprint(result)}}
		body["result"] = nil
	}
	for k, v := range extra {
		body[k] = v
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	_ = json.NewEncoder(w).Encode(body)
}

func zoneObj() map[string]any {
	now := "2026-01-01T00:00:00Z"
	return map[string]any{"id": zoneID, "name": zone, "status": "active", "paused": false, "type": "full",
		"development_mode": 0, "name_servers": []string{"ns1." + zone}, "original_name_servers": []string{},
		"original_registrar": nil, "original_dnshost": nil, "created_on": now, "modified_on": now, "activated_on": now,
		"account": map[string]any{"id": "e2e-account", "name": "e2e"},
		"owner":   map[string]any{"id": "e2e-owner", "name": "e2e", "type": "user"},
		"meta": map[string]any{"cdn_only": false, "custom_certificate_quota": 0, "dns_only": true, "foundation_dns": false,
			"page_rule_quota": 3, "phishing_detected": false, "step": 4},
		"plan":        map[string]any{"id": "free", "name": "Free", "price": 0, "currency": "USD", "frequency": "", "is_subscribed": false, "can_subscribe": false, "legacy_id": "free", "legacy_discount": false, "externally_managed": false},
		"permissions": []string{"#dns_records:edit", "#zone:read"}, "vanity_name_servers": []string{}, "cname_suffix": nil, "verification_key": nil, "tenant": map[string]any{}, "tenant_unit": map[string]any{}}
}

func page(n int) map[string]any {
	return map[string]any{"result_info": map[string]any{"page": 1, "per_page": 100, "count": n, "total_count": n, "total_pages": 1}}
}

func saveRecords() {
	b, _ := json.Marshal(struct {
		Seq     int
		Records map[string]*record
	}{seq, records})
	_ = os.WriteFile(outDir+"/stub-records.json", b, 0600)
}

func loadRecords() {
	var st struct {
		Seq     int
		Records map[string]*record
	}
	if b, err := os.ReadFile(outDir + "/stub-records.json"); err == nil && json.Unmarshal(b, &st) == nil && st.Records != nil {
		seq, records = st.Seq, st.Records
	}
}

func cloudflare(w http.ResponseWriter, r *http.Request) {
	body, _ := io.ReadAll(r.Body)
	if r.Method != "GET" {
		defer func() { mu.Lock(); saveRecords(); mu.Unlock() }()
	}
	log.Printf("cf %s %s?%s %s", r.Method, r.URL.Path, r.URL.RawQuery, strings.ReplaceAll(string(body), "\n", " "))
	if !strings.HasPrefix(r.Header.Get("Authorization"), "Bearer ") {
		envelope(w, 401, "no token", nil)
		return
	}
	p := strings.Split(strings.Trim(strings.TrimPrefix(r.URL.Path, "/client/v4"), "/"), "/")
	q := r.URL.Query()
	now := time.Now().UTC().Format(time.RFC3339)
	mu.Lock()
	defer mu.Unlock()
	switch {
	case len(p) == 1 && p[0] == "zones":
		zs := []any{}
		if n := strings.TrimSuffix(q.Get("name"), "."); n == "" || n == zone {
			zs = append(zs, zoneObj())
		}
		envelope(w, 200, zs, page(len(zs)))
	case len(p) == 2 && p[0] == "zones" && p[1] == zoneID:
		envelope(w, 200, zoneObj(), nil)
	case len(p) == 3 && p[1] == zoneID && p[2] == "dns_records" && r.Method == "GET":
		out := []*record{}
		name := q.Get("name")
		if name == "" {
			name = q.Get("name.exact")
		}
		for _, rec := range records {
			if (name == "" || strings.EqualFold(rec.Name, name)) && (q.Get("type") == "" || q.Get("type") == rec.Type) {
				out = append(out, rec)
			}
		}
		envelope(w, 200, out, page(len(out)))
	case len(p) == 3 && p[1] == zoneID && p[2] == "dns_records" && r.Method == "POST":
		rec := &record{TTL: 1}
		if err := json.Unmarshal(body, rec); err != nil {
			envelope(w, 400, err, nil)
			return
		}
		if rec.Name != zone && !strings.HasSuffix(rec.Name, "."+zone) { // relative names are accepted, as at Cloudflare
			rec.Name += "." + zone
		}
		for _, o := range records {
			if o.Name == rec.Name && o.Type == rec.Type && o.Content == rec.Content {
				envelope(w, 400, "An identical record already exists.", nil)
				return
			}
		}
		seq++
		rec.ID = fmt.Sprintf("%032x", seq)
		rec.Proxiable, rec.CreatedOn, rec.ModifiedOn = rec.Type == "A", now, now
		if rec.Tags == nil {
			rec.Tags = []string{}
		}
		if rec.Settings == nil {
			rec.Settings = map[string]any{}
		}
		rec.Meta = map[string]any{}
		records[rec.ID] = rec
		envelope(w, 200, rec, nil)
	case len(p) == 4 && p[1] == zoneID && p[2] == "dns_records":
		rec := records[p[3]]
		if rec == nil {
			envelope(w, 404, "Record does not exist.", nil)
			return
		}
		switch r.Method {
		case "GET":
			envelope(w, 200, rec, nil)
		case "PUT", "PATCH":
			if err := json.Unmarshal(body, rec); err != nil {
				envelope(w, 400, err, nil)
				return
			}
			rec.ModifiedOn = now
			envelope(w, 200, rec, nil)
		case "DELETE":
			delete(records, p[3])
			envelope(w, 200, map[string]any{"id": p[3]}, nil)
		}
	default:
		envelope(w, 404, "no such route in the stub: "+r.URL.Path, nil)
	}
}

// ---- TLS front ----

func makeCerts() (tls.Certificate, []byte) {
	if c, err := tls.LoadX509KeyPair(outDir+"/stub-leaf.pem", outDir+"/stub-leaf.key"); err == nil {
		if ca, err := os.ReadFile(outDir + "/test-ca.pem"); err == nil {
			return c, ca
		}
	}
	caKey, _ := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	caT := &x509.Certificate{SerialNumber: big.NewInt(1), Subject: pkix.Name{CommonName: "e2e test CA"},
		NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(30 * 24 * time.Hour), IsCA: true,
		KeyUsage: x509.KeyUsageCertSign, BasicConstraintsValid: true}
	caDER, _ := x509.CreateCertificate(rand.Reader, caT, caT, &caKey.PublicKey, caKey)
	key, _ := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	t := &x509.Certificate{SerialNumber: big.NewInt(2), Subject: pkix.Name{CommonName: "e2e stub"},
		NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(30 * 24 * time.Hour),
		KeyUsage: x509.KeyUsageDigitalSignature, ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
		DNSNames: []string{"api.cloudflare.com", "acme-v02.api.letsencrypt.org", "acme-staging-v02.api.letsencrypt.org",
			"*.amazonaws.com", "*.us-east-1.amazonaws.com", "*.eu-central-1.amazonaws.com"},
		IPAddresses: []net.IP{net.ParseIP("1.1.1.1"), net.ParseIP("1.0.0.1"), net.ParseIP(selfIP)}}
	der, _ := x509.CreateCertificate(rand.Reader, t, caT, &key.PublicKey, caKey)
	kb, _ := x509.MarshalECPrivateKey(key)
	_ = os.WriteFile(outDir+"/stub-leaf.pem", pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}), 0600)
	_ = os.WriteFile(outDir+"/stub-leaf.key", pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: kb}), 0600)
	return tls.Certificate{Certificate: [][]byte{der}, PrivateKey: key}, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: caDER})
}

func main() {
	log.SetFlags(log.Ltime)
	cert, caPEM := makeCerts()
	loadRecords()

	dns.HandleFunc(".", serveDNS)
	for _, n := range []string{"udp", "tcp"} {
		go func() { log.Fatal((&dns.Server{Addr: ":53", Net: n}).ListenAndServe()) }()
	}

	insecure := &http.Transport{TLSClientConfig: &tls.Config{InsecureSkipVerify: true}}
	target, _ := url.Parse("https://" + pebble + ":14000")
	acme := httputil.NewSingleHostReverseProxy(target)
	acme.Transport = insecure
	flociURL, _ := url.Parse("http://" + floci + ":4566")
	fakeAWS := httputil.NewSingleHostReverseProxy(flociURL)
	mux := http.NewServeMux()
	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		host, _, _ := net.SplitHostPort(r.Host)
		if host == "" {
			host = r.Host
		}
		switch {
		case strings.HasPrefix(r.URL.Path, "/client/v4"):
			cloudflare(w, r)
		case r.URL.Path == "/cdn-cgi/trace":
			ip, _, _ := net.SplitHostPort(r.RemoteAddr)
			log.Printf("trace from %s", ip)
			fmt.Fprintf(w, "fl=e2e\nh=1.1.1.1\nip=%s\nts=%d\n", ip, time.Now().Unix())
		case aws(host):
			log.Printf("aws %s %s %s", host, r.Method, r.Header.Get("X-Amz-Target"))
			fakeAWS.ServeHTTP(w, r)
		case strings.Contains(host, "letsencrypt.org"):
			if r.URL.Path == "/directory" {
				r.URL.Path = "/dir"
			}
			log.Printf("acme %s %s", r.Method, r.URL.Path)
			acme.ServeHTTP(w, r)
		default:
			http.NotFound(w, r)
		}
	})
	go func() {
		log.Fatal((&http.Server{Addr: ":443", Handler: mux, TLSConfig: &tls.Config{Certificates: []tls.Certificate{cert}}}).ListenAndServeTLS("", ""))
	}()

	// The trust bundle everyone in the rig mounts: the real roots, this stub's CA, Pebble's root.
	sys, _ := os.ReadFile(env("SYSTEM_CA", "/etc/ssl/certs/ca-certificates.crt")) // this container's own
	var root []byte
	c := &http.Client{Transport: insecure, Timeout: 5 * time.Second}
	for i := 0; i < 60; i++ {
		if resp, err := c.Get("https://" + pebble + ":15000/roots/0"); err == nil {
			root, _ = io.ReadAll(resp.Body)
			resp.Body.Close()
			break
		}
		time.Sleep(time.Second)
	}
	if len(root) == 0 {
		log.Fatal("no root from pebble")
	}
	_ = os.WriteFile(outDir+"/test-ca.pem", caPEM, 0644)
	_ = os.WriteFile(outDir+"/pebble-root.pem", root, 0644)
	_ = os.WriteFile(outDir+"/ca-bundle.crt", append(append(append(sys, '\n'), caPEM...), root...), 0644)
	log.Printf("ready: zone %s, bundle written", zone)
	select {}
}
