package provider

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"regexp"
	"sort"
	"strings"
	"time"
)

// Live is how a provider's current regions and plans are asked from the provider itself, so the
// lists in the manifest are only what's shown until its keys are there (or when it can't be
// reached). Either may be left out.
type Live struct {
	Regions *Listing `json:"regions,omitempty"`
	Plans   *Listing `json:"plans,omitempty"`
}

// Listing is one request to the provider's API and how to read the list out of its JSON answer.
type Listing struct {
	// URL is the https address to ask. Method is GET unless Body is given, then POST.
	URL     string            `json:"url"`
	Method  string            `json:"method,omitempty"`
	Body    string            `json:"body,omitempty"`
	Headers map[string]string `json:"headers,omitempty"`
	// Auth says how the request proves who asks, with the provider's own keys.
	Auth Auth `json:"auth"`
	// Items is the field of the answer that holds the list. ID is the field of each item that is
	// the value Terraform takes. Name is what the dashboard shows: text with {field} placeholders.
	Items string `json:"items"`
	ID    string `json:"id"`
	Name  string `json:"name,omitempty"`
	// Where keeps only the items whose fields have these values. A field that is a list matches
	// when it contains the value.
	Where map[string]any `json:"where,omitempty"`
}

// Auth is how a Listing's request is authenticated.
type Auth struct {
	// Type is "bearer" (an Authorization: Bearer header with the key named by Token) or "aws"
	// (AWS's request signature for Service in Region, with AWS_ACCESS_KEY_ID and
	// AWS_SECRET_ACCESS_KEY).
	Type    string `json:"type"`
	Token   string `json:"token,omitempty"`
	Service string `json:"service,omitempty"`
	Region  string `json:"region,omitempty"`
}

const (
	awsID     = "AWS_ACCESS_KEY_ID"
	awsSecret = "AWS_SECRET_ACCESS_KEY"
)

// check reports what is wrong with a listing, given the names of the provider's keys.
func (l *Listing) check(what string, keys map[string]bool) []string {
	var bad []string
	add := func(format string, a ...any) {
		bad = append(bad, fmt.Sprintf(`"live" %s: `+format, append([]any{what}, a...)...))
	}
	if u, err := url.Parse(l.URL); err != nil || u.Host == "" || (u.Scheme != "https" && (u.Scheme != "http" || !loopback(u.Hostname()))) {
		add("url %q isn't an https:// address", l.URL)
	}
	if l.Items == "" || l.ID == "" {
		add(`"items" and "id" say where the list and each entry's value are: both are needed`)
	}
	switch l.Auth.Type {
	case "bearer":
		if !keys[l.Auth.Token] {
			add("auth token %q isn't one of this provider's keys", l.Auth.Token)
		}
	case "aws":
		if !keys[awsID] || !keys[awsSecret] || l.Auth.Service == "" || l.Auth.Region == "" {
			add("aws auth needs a service, a region, and the keys %s and %s", awsID, awsSecret)
		}
	default:
		add(`auth type %q isn't "bearer" or "aws"`, l.Auth.Type)
	}
	return bad
}

func loopback(host string) bool {
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}

// Fetch asks the provider for the list, with its keys. Entries whose value isn't one plain word
// are left out; the list comes back sorted by value.
func (l *Listing) Fetch(ctx context.Context, keys map[string]string) ([]Option, error) {
	method := l.Method
	if method == "" {
		method = map[bool]string{true: http.MethodPost, false: http.MethodGet}[l.Body != ""]
	}
	req, err := http.NewRequestWithContext(ctx, method, l.URL, strings.NewReader(l.Body))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Accept", "application/json")
	req.Header.Set("User-Agent", "hsctl")
	for k, v := range l.Headers {
		req.Header.Set(k, v)
	}
	switch l.Auth.Type {
	case "bearer":
		req.Header.Set("Authorization", "Bearer "+keys[l.Auth.Token])
	case "aws":
		signAWS(req, []byte(l.Body), keys[awsID], keys[awsSecret], l.Auth.Service, l.Auth.Region, time.Now().UTC())
	}
	// Redirects aren't followed: the keys go to the address the manifest names and nowhere else.
	client := &http.Client{Timeout: 15 * time.Second, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	resp, err := client.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	b, err := io.ReadAll(io.LimitReader(resp.Body, 4<<20))
	if err != nil {
		return nil, err
	}
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("%s answered %s: %s", req.URL.Host, resp.Status, firstLine(b))
	}
	var doc map[string]any
	if err := json.Unmarshal(b, &doc); err != nil {
		return nil, fmt.Errorf("%s didn't answer with JSON: %w", req.URL.Host, err)
	}
	items, ok := doc[l.Items].([]any)
	if !ok {
		return nil, fmt.Errorf("%s's answer has no list %q", req.URL.Host, l.Items)
	}
	var out []Option
	for _, it := range items {
		m, ok := it.(map[string]any)
		if !ok || !l.keeps(m) {
			continue
		}
		id := text(m[l.ID])
		if !OptionShape.MatchString(id) {
			continue
		}
		name := placeholder.ReplaceAllStringFunc(l.Name, func(p string) string { return text(m[p[1:len(p)-1]]) })
		out = append(out, Option{ID: id, Name: strings.TrimSpace(name)})
	}
	if len(out) == 0 {
		return nil, fmt.Errorf("%s's answer lists nothing usable", req.URL.Host)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].ID < out[j].ID })
	return out, nil
}

var placeholder = regexp.MustCompile(`\{[A-Za-z0-9_]+\}`)

func (l *Listing) keeps(item map[string]any) bool {
	for field, want := range l.Where {
		got := item[field]
		if list, ok := got.([]any); ok {
			found := false
			for _, v := range list {
				found = found || text(v) == text(want)
			}
			if !found {
				return false
			}
		} else if text(got) != text(want) {
			return false
		}
	}
	return true
}

// text is a JSON value as people write it: 12 rather than 12.000000, true, a string as it is.
func text(v any) string {
	switch v := v.(type) {
	case nil:
		return ""
	case string:
		return v
	case float64:
		return strings.TrimSuffix(strings.TrimRight(fmt.Sprintf("%.2f", v), "0"), ".")
	}
	return fmt.Sprint(v)
}

func firstLine(b []byte) string {
	s, _, _ := strings.Cut(strings.TrimSpace(string(b)), "\n")
	if len(s) > 200 {
		s = s[:200] + "…"
	}
	return s
}

// signAWS adds AWS's Signature Version 4 to req.
func signAWS(req *http.Request, body []byte, id, secret, service, region string, now time.Time) {
	sum := func(b []byte) string { h := sha256.Sum256(b); return hex.EncodeToString(h[:]) }
	mac := func(key []byte, s string) []byte {
		h := hmac.New(sha256.New, key)
		h.Write([]byte(s))
		return h.Sum(nil)
	}
	stamp, day := now.Format("20060102T150405Z"), now.Format("20060102")
	req.Header.Set("X-Amz-Date", stamp)
	req.Header.Set("Host", req.URL.Host)
	var names []string
	for k := range req.Header {
		names = append(names, strings.ToLower(k))
	}
	sort.Strings(names)
	var headers bytes.Buffer
	for _, n := range names {
		fmt.Fprintf(&headers, "%s:%s\n", n, strings.TrimSpace(req.Header.Get(n)))
	}
	req.Header.Del("Host") // Go sends req.Host; the header was only there to be signed
	path := req.URL.EscapedPath()
	if path == "" {
		path = "/"
	}
	signed := strings.Join(names, ";")
	canonical := strings.Join([]string{req.Method, path, req.URL.Query().Encode(), headers.String(), signed, sum(body)}, "\n")
	scope := strings.Join([]string{day, region, service, "aws4_request"}, "/")
	toSign := strings.Join([]string{"AWS4-HMAC-SHA256", stamp, scope, sum([]byte(canonical))}, "\n")
	key := mac(mac(mac(mac([]byte("AWS4"+secret), day), region), service), "aws4_request")
	req.Header.Set("Authorization", fmt.Sprintf("AWS4-HMAC-SHA256 Credential=%s/%s, SignedHeaders=%s, Signature=%s",
		id, scope, signed, hex.EncodeToString(mac(key, toSign))))
}
