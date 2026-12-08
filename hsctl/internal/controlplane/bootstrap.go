package controlplane

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"

	"github.com/Rishikesh01/homeserver/hsctl/internal/secret"
)

// Client talks to a control plane's REST API through its admin listener, never the public name
// (which doesn't serve /api).
type Client struct {
	// AdminURL is where the admin listener answers this box: http://127.0.0.1:8450 on the
	// homeserver, http://<VPS NetBird IP>:8450 over the VPN.
	AdminURL string
	HTTP     *http.Client
}

// Owner is the first account: the person who runs the control plane.
type Owner struct {
	Email, Name, Password string
}

// NewOwner makes the owner's login, with a password NetBird accepts (at least 8 characters with
// an uppercase letter, a digit and a symbol).
func NewOwner(email string) Owner {
	name, _, _ := strings.Cut(email, "@")
	for {
		pw := secret.Password(12) + "-" + secret.Password(12)
		if strings.ContainsAny(pw, "ABCDEFGHIJKLMNOPQRSTUVWXYZ") && strings.ContainsAny(pw, "0123456789") &&
			strings.ContainsAny(pw, "abcdefghijklmnopqrstuvwxyz") {
			return Owner{Email: email, Name: name, Password: pw}
		}
	}
}

// Setup is what the bootstrap leaves hsctl with.
type Setup struct {
	OwnerID string
	// Token is an admin token for the first Terraform apply, which makes hsctl's own service user
	// and token. It expires after a day.
	Token string
}

// ErrSetupDone is the setup call refusing: the control plane already has its owner.
var ErrSetupDone = errors.New("this control plane is already set up (it has an owner)")

// WaitReady waits until the API answers through the admin listener.
func (c *Client) WaitReady(timeout time.Duration) error {
	deadline := time.Now().Add(timeout)
	var last error
	for time.Now().Before(deadline) {
		resp, err := c.HTTP.Get(c.AdminURL + "/api/users")
		if err == nil {
			resp.Body.Close()
			if resp.StatusCode == http.StatusUnauthorized {
				return nil
			}
			err = fmt.Errorf("answered %s", resp.Status)
		}
		last = err
		time.Sleep(time.Second)
	}
	return fmt.Errorf("NetBird's API didn't answer at %s within %s: %v", c.AdminURL, timeout, last)
}

// Bootstrap makes the owner through NetBird's setup call, which only works while the control
// plane has no account, and returns the owner's ID and a one-day admin token. The server must run
// with the setup token switched on (SetSetupToken). It then deletes NetBird's default policy,
// which lets every device reach every other: the policies hsctl declares are the only ones. The
// setup call works once only, so when that last step fails the returned Setup is still filled in:
// keep it, and retry RemoveDefaultPolicy.
func (c *Client) Bootstrap(o Owner) (Setup, error) {
	body, _ := json.Marshal(map[string]any{
		"email": o.Email, "name": o.Name, "password": o.Password,
		"create_pat": true, "pat_expire_in": 1,
	})
	resp, err := c.HTTP.Post(c.AdminURL+"/api/setup", "application/json", bytes.NewReader(body))
	if err != nil {
		return Setup{}, fmt.Errorf("NetBird's setup call: %w", err)
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	switch {
	case resp.StatusCode == http.StatusPreconditionFailed:
		return Setup{}, ErrSetupDone
	case resp.StatusCode != http.StatusOK:
		return Setup{}, fmt.Errorf("NetBird's setup call answered %s: %s", resp.Status, strings.TrimSpace(string(b)))
	}
	var out struct {
		UserID string `json:"user_id"`
		Token  string `json:"personal_access_token"`
	}
	if err := json.Unmarshal(b, &out); err != nil {
		return Setup{}, fmt.Errorf("NetBird's setup call: %w", err)
	}
	if out.Token == "" {
		return Setup{}, fmt.Errorf("NetBird made the owner but returned no token: the server must run with %s=true", KeySetupToken)
	}
	s := Setup{OwnerID: out.UserID, Token: out.Token}
	if _, err := c.RemoveDefaultPolicy(s.Token); err != nil {
		return s, err
	}
	return s, nil
}

// RemoveDefaultPolicy deletes NetBird's built-in "Default" policy (every device to every other,
// both ways), if it's still there, and reports whether it did.
func (c *Client) RemoveDefaultPolicy(token string) (bool, error) {
	var policies []struct {
		ID    string `json:"id"`
		Name  string `json:"name"`
		Rules []struct {
			Sources      []struct{ Name string } `json:"sources"`
			Destinations []struct{ Name string } `json:"destinations"`
		} `json:"rules"`
	}
	if err := c.api(token, http.MethodGet, "/api/policies", &policies); err != nil {
		return false, err
	}
	for _, p := range policies {
		if p.Name != "Default" || len(p.Rules) != 1 {
			continue
		}
		r := p.Rules[0]
		if len(r.Sources) != 1 || len(r.Destinations) != 1 || r.Sources[0].Name != "All" || r.Destinations[0].Name != "All" {
			continue
		}
		if err := c.api(token, http.MethodDelete, "/api/policies/"+p.ID, nil); err != nil {
			return false, err
		}
		return true, nil
	}
	return false, nil
}

// StatusError is NetBird's API answering a request with anything but success.
type StatusError struct {
	Method, Path string
	Code         int    // the HTTP status code
	Status       string // and its line, e.g. "401 Unauthorized"
	Body         string
}

func (e *StatusError) Error() string {
	return fmt.Sprintf("NetBird's API (%s %s) answered %s: %s", e.Method, e.Path, e.Status, e.Body)
}

func (c *Client) api(token, method, path string, out any) error {
	req, err := http.NewRequest(method, c.AdminURL+path, nil)
	if err != nil {
		return err
	}
	req.Header.Set("Authorization", "Token "+token)
	req.Header.Set("Accept", "application/json")
	resp, err := c.HTTP.Do(req)
	if err != nil {
		return fmt.Errorf("NetBird's API (%s %s): %w", method, path, err)
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(io.LimitReader(resp.Body, 4<<20))
	if resp.StatusCode/100 != 2 {
		return &StatusError{Method: method, Path: path, Code: resp.StatusCode, Status: resp.Status, Body: strings.TrimSpace(string(b))}
	}
	if out != nil {
		return json.Unmarshal(b, out)
	}
	return nil
}
