package vetmanager

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"

	"github.com/nikenesx/aura-server/internal/secretbox"
	"github.com/nikenesx/aura-server/internal/store"
)

// ErrNotConnected: the clinic has no working VetManager connection.
var ErrNotConnected = errors.New("vetmanager is not connected")

// Resolver finds a clinic's VetManager address. The host varies (vetmanager.ru,
// vetmanager2.ru, ...), and the lookup is limited to 20 a minute per IP, so
// answers are kept for a day.
type Resolver struct {
	HTTP       *http.Client
	BillingURL string
	// AllowedSuffixes limits where the clinic's key may be sent, should the
	// lookup service ever answer with something unexpected.
	AllowedSuffixes []string
	AllowHTTP       bool

	mu sync.Mutex
	m  map[string]resolved
}

type resolved struct {
	base    string
	expires time.Time
}

func NewResolver() *Resolver {
	return &Resolver{
		HTTP:            &http.Client{Timeout: 10 * time.Second},
		BillingURL:      "https://billing-api.vetmanager.ru/host/",
		AllowedSuffixes: []string{".vetmanager.ru", ".vetmanager2.ru", ".vetmanager.cloud"},
	}
}

func (r *Resolver) Resolve(ctx context.Context, domain string) (string, error) {
	r.mu.Lock()
	if e, ok := r.m[domain]; ok && time.Now().Before(e.expires) {
		r.mu.Unlock()
		return e.base, nil
	}
	r.mu.Unlock()

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, r.BillingURL+url.PathEscape(domain), nil)
	if err != nil {
		return "", err
	}
	resp, err := r.HTTP.Do(req)
	if err != nil {
		if ctx.Err() != nil {
			return "", ctx.Err()
		}
		return "", fmt.Errorf("%w: host lookup: %v", ErrUnavailable, errors.Unwrap(err))
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return "", fmt.Errorf("%w: host lookup status %d", ErrUnavailable, resp.StatusCode)
	}
	var out struct {
		Success  bool   `json:"success"`
		Protocol string `json:"protocol"`
		URL      string `json:"url"`
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, 1<<16)).Decode(&out); err != nil {
		return "", fmt.Errorf("vetmanager: unreadable host lookup: %w", err)
	}
	if !out.Success || out.URL == "" {
		return "", fmt.Errorf("vetmanager: the clinic %q is not found", domain)
	}
	if out.Protocol != "https" && !(r.AllowHTTP && out.Protocol == "http") {
		return "", fmt.Errorf("vetmanager: unexpected protocol %q", out.Protocol)
	}
	host := out.URL
	if i := strings.IndexByte(host, ':'); i >= 0 {
		host = host[:i]
	}
	if !strings.HasPrefix(host, strings.ToLower(domain)+".") || !hasSuffix(host, r.AllowedSuffixes) {
		return "", fmt.Errorf("vetmanager: unexpected clinic host %q", host)
	}
	base := out.Protocol + "://" + out.URL

	r.mu.Lock()
	if r.m == nil {
		r.m = map[string]resolved{}
	}
	r.m[domain] = resolved{base: base, expires: time.Now().Add(24 * time.Hour)}
	r.mu.Unlock()
	return base, nil
}

func hasSuffix(host string, suffixes []string) bool {
	for _, s := range suffixes {
		if strings.HasSuffix(host, s) {
			return true
		}
	}
	return false
}

// HostResolver finds a clinic's VetManager address from its domain name.
type HostResolver interface {
	Resolve(ctx context.Context, domain string) (string, error)
}

// IntegrationStore is the part of the database the registry reads.
type IntegrationStore interface {
	Integration(ctx context.Context, clinicID string) (store.Integration, error)
	UserIntegration(ctx context.Context, userID string) (store.Integration, error)
}

// Registry hands out a ready client for a doctor: their own VetManager account
// when they have one, otherwise the clinic's. A change made from the
// command line (connect, disconnect) reaches a running server within clientTTL.
type Registry struct {
	db       IntegrationStore
	box      *secretbox.Box
	resolver HostResolver
	cache    *Cache
	hc       *http.Client

	mu      sync.Mutex
	clients map[string]clientEntry
}

type clientEntry struct {
	client  *Client
	err     error
	expires time.Time
}

const clientTTL = time.Minute

// NewRegistry builds a registry; box may be nil, which leaves every clinic not connected.
func NewRegistry(db IntegrationStore, box *secretbox.Box) *Registry {
	return &Registry{
		db: db, box: box, resolver: NewResolver(), cache: NewCache(), clients: map[string]clientEntry{},
		hc: &http.Client{Timeout: 15 * time.Second},
	}
}

// SetResolver replaces how clinics' addresses are found; for tests.
func (g *Registry) SetResolver(r HostResolver) { g.resolver = r }

// withResolver is SetResolver that returns the registry; for tests.
func (g *Registry) withResolver(r HostResolver) *Registry { g.resolver = r; return g }

// Enabled reports whether the server can talk to VetManager at all.
func (g *Registry) Enabled() bool { return g.box != nil }

// For returns the doctor's client, or ErrNotConnected. userID may be empty: then
// only the clinic's connection is looked at.
func (g *Registry) For(ctx context.Context, clinicID, userID string) (*Client, error) {
	cacheKey := clinicID + "/" + userID
	g.mu.Lock()
	if e, ok := g.clients[cacheKey]; ok && time.Now().Before(e.expires) {
		g.mu.Unlock()
		return e.client, e.err
	}
	g.mu.Unlock()

	c, err := g.build(ctx, clinicID, userID)
	if err != nil && !errors.Is(err, ErrNotConnected) {
		// A lookup that failed for a passing reason is not remembered.
		return nil, err
	}
	g.mu.Lock()
	g.clients[cacheKey] = clientEntry{client: c, err: err, expires: time.Now().Add(clientTTL)}
	g.mu.Unlock()
	return c, err
}

func (g *Registry) build(ctx context.Context, clinicID, userID string) (*Client, error) {
	if g.box == nil {
		return nil, ErrNotConnected
	}
	scope := clinicID
	in, err := store.Integration{}, error(store.ErrNotFound)
	if userID != "" {
		in, err = g.db.UserIntegration(ctx, userID)
		scope = userID
		// A doctor whose own connection is switched off falls back to the clinic's.
		if err == nil && !in.Enabled {
			err = store.ErrNotFound
		}
	}
	if errors.Is(err, store.ErrNotFound) {
		scope = clinicID
		in, err = g.db.Integration(ctx, clinicID)
	}
	if errors.Is(err, store.ErrNotFound) {
		return nil, ErrNotConnected
	}
	if err != nil {
		return nil, err
	}
	if !in.Enabled || in.Kind != store.KindVetManager || len(in.APIKeyEnc) == 0 {
		return nil, ErrNotConnected
	}
	key, err := g.box.Open(in.APIKeyEnc)
	if err != nil {
		return nil, fmt.Errorf("the stored VetManager key cannot be read (was INTEGRATIONS_KEY changed?): %w", err)
	}
	base, err := g.resolver.Resolve(ctx, in.Domain)
	if err != nil {
		return nil, err
	}
	return NewClient(Config{
		BaseURL: base, APIKey: string(key), TimeZone: in.TimeZone, HTTP: g.hc, Cache: g.cache, Scope: scope, Domain: in.Domain,
	})
}

// Forget drops what is kept for a clinic: its clients and its cached answers.
// Call it after the clinic's connection changed, so the change is used at once.
func (g *Registry) Forget(clinicID string) {
	g.mu.Lock()
	for k := range g.clients {
		if strings.HasPrefix(k, clinicID+"/") {
			delete(g.clients, k)
		}
	}
	g.mu.Unlock()
	g.cache.forgetPrefix(clinicID + "|")
}

// Resolver is how the registry finds clinics' addresses.
func (g *Registry) Resolver() HostResolver { return g.resolver }
