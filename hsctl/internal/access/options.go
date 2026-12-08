package access

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"time"

	"github.com/Rishikesh01/homeserver/hsctl/internal/envfile"
	"github.com/Rishikesh01/homeserver/hsctl/internal/fsutil"
	"github.com/Rishikesh01/homeserver/hsctl/internal/infra"
	"github.com/Rishikesh01/homeserver/hsctl/internal/provider"
)

// ListingAge is how old a provider's own list of regions and plans may get before it's asked for
// again.
const ListingAge = 12 * time.Hour

// listing is what a provider last said its regions and plans are. It lives in the provider's
// state folder, beside its keys.
type listing struct {
	At      time.Time         `json:"at"`
	Regions []provider.Option `json:"regions,omitempty"`
	Plans   []provider.Option `json:"plans,omitempty"`
	// Err is why the last try to ask failed, "" when it worked.
	Err string `json:"error,omitempty"`
}

func (s *Service) listingPath(id string) string {
	return s.Repo.Path(infra.Folder, "state", id, "options.json")
}

// listed replaces p's regions and plans with what the provider itself last listed, and returns
// when that was (the zero time when it was never asked).
func (s *Service) listed(p *provider.Provider) time.Time {
	at, _ := s.listedWhy(p)
	return at
}

// listedWhy is listed, and why the last try to ask the provider failed ("" when it didn't).
func (s *Service) listedWhy(p *provider.Provider) (time.Time, string) {
	var l listing
	if s.readListing(p.ID, &l) != nil {
		return time.Time{}, ""
	}
	if len(l.Regions) > 0 && p.Live.Regions != nil {
		p.Regions = l.Regions
	}
	if len(l.Plans) > 0 && p.Live.Plans != nil {
		p.Plans = l.Plans
	}
	return l.At, l.Err
}

// RefreshProvider asks the provider for its current regions and plans, with its stored keys, and
// keeps the answer. A provider that doesn't say how to ask (no "live" in its manifest) or has no
// keys yet is left alone.
func (s *Service) RefreshProvider(id string) error {
	prov, err := provider.Load(s.providersDir(), id)
	if err != nil {
		return err
	}
	if (prov.Live.Regions == nil && prov.Live.Plans == nil) || !s.HasProviderKeys(prov) {
		return nil
	}
	keys, _ := envfile.Read(s.keysPath(id))
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	var l listing
	_ = s.readListing(id, &l) // what one request can't refresh keeps its last answer
	var errs []error
	for _, q := range []struct {
		what string
		ask  *provider.Listing
		into *[]provider.Option
	}{{"regions", prov.Live.Regions, &l.Regions}, {"plans", prov.Live.Plans, &l.Plans}} {
		if q.ask == nil {
			continue
		}
		got, err := s.Ask(ctx, q.ask, keys)
		if err != nil {
			errs = append(errs, fmt.Errorf("%s's %s couldn't be listed: %w", prov.Name, q.what, err))
			continue
		}
		*q.into = got
	}
	failed := errors.Join(errs...)
	l.Err = ""
	if failed != nil {
		l.Err = failed.Error()
	}
	// When nothing new came back, the last answer keeps its date.
	if nothing := len(errs) == 2 || (len(errs) == 1 && (prov.Live.Regions == nil || prov.Live.Plans == nil)); !nothing {
		l.At = time.Now().UTC().Truncate(time.Second)
	}
	b, _ := json.MarshalIndent(l, "", "  ")
	if err := fsutil.WritePrivate(s.listingPath(id), string(b)+"\n"); err != nil {
		return err
	}
	return failed
}

func (s *Service) readListing(id string, l *listing) error {
	b, err := os.ReadFile(s.listingPath(id))
	if err != nil {
		return err
	}
	return json.Unmarshal(b, l)
}

// RefreshProviders refreshes every provider whose list is older than maxAge.
func (s *Service) RefreshProviders(maxAge time.Duration) error {
	var errs []error
	for _, p := range provider.List(s.providersDir()) {
		if p.Problem != "" || time.Since(s.listed(&p)) < maxAge {
			continue
		}
		errs = append(errs, s.RefreshProvider(p.ID))
	}
	return errors.Join(errs...)
}
