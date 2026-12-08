// Package vetmanager reads a clinic's data from VetManager's REST API: a
// patient's record and medical history. Aura only reads and keeps no copy:
// answers live in a short in-memory cache.
package vetmanager

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"sort"
	"strconv"
	"strings"
	"time"
	_ "time/tzdata" // clinics' time zones must resolve on a bare server too
)

var (
	// ErrUnavailable: VetManager did not answer, or answered with a server error.
	ErrUnavailable = errors.New("vetmanager is unavailable")
	// ErrUnauthorized: the clinic's API key was refused.
	ErrUnauthorized = errors.New("vetmanager rejected the api key")
	// ErrNotFound: the record does not exist in VetManager.
	ErrNotFound = errors.New("not found in vetmanager")
)

// pageSize is how many records one request asks for (VetManager's maximum).
// A variable so tests can make pages small.
var pageSize = 100

const (
	patientTTL   = 5 * time.Minute
	referenceTTL = time.Hour
)

type Config struct {
	// BaseURL is the clinic's address, like https://clinic.vetmanager2.ru.
	BaseURL  string
	APIKey   string
	TimeZone string
	HTTP     *http.Client
	// Cache is shared between clients; Scope keeps clinics apart in it.
	Cache *Cache
	Scope string
	// Domain names the VetManager account, like "medvezo52".
	Domain string
}

type Client struct {
	base   string
	key    string
	tz     string
	loc    *time.Location
	hc     *http.Client
	cache  *Cache
	scope  string
	domain string
}

func NewClient(cfg Config) (*Client, error) {
	tz := cfg.TimeZone
	if tz == "" {
		tz = "Europe/Moscow"
	}
	loc, err := time.LoadLocation(tz)
	if err != nil {
		return nil, fmt.Errorf("unknown time zone %q", tz)
	}
	hc := cfg.HTTP
	if hc == nil {
		hc = &http.Client{Timeout: 15 * time.Second}
	}
	return &Client{
		base: strings.TrimRight(cfg.BaseURL, "/"), key: cfg.APIKey, tz: tz, loc: loc, hc: hc,
		cache: cfg.Cache, scope: cfg.Scope, domain: cfg.Domain,
	}, nil
}

// Domain names the VetManager account the client works in; empty when unknown.
func (c *Client) Domain() string { return c.domain }

// Location is the clinic's time zone: times in VetManager have no zone of their own.
func (c *Client) Location() *time.Location { return c.loc }

type cond struct {
	Property string `json:"property"`
	Value    any    `json:"value"`
	Operator string `json:"operator"`
}

func filterParam(conds ...cond) string {
	var b bytes.Buffer
	enc := json.NewEncoder(&b)
	enc.SetEscapeHTML(false)
	_ = enc.Encode(conds)
	return strings.TrimSpace(b.String())
}

func sortParam(property, direction string) string {
	raw, _ := json.Marshal([]map[string]string{{"property": property, "direction": direction}})
	return string(raw)
}

// call makes one GET and returns the "data" object of the answer.
func (c *Client) call(ctx context.Context, path string, q url.Values) (map[string]json.RawMessage, error) {
	link := c.base + path
	if len(q) > 0 {
		link += "?" + q.Encode()
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, link, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("X-REST-API-KEY", c.key)
	req.Header.Set("X-REST-TIME-ZONE", c.tz)
	req.Header.Set("Accept", "application/json")
	resp, err := c.hc.Do(req)
	if err != nil {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		// A *url.Error carries the whole URL, which may hold a search for a person.
		var ue *url.Error
		if errors.As(err, &ue) {
			err = ue.Err
		}
		return nil, fmt.Errorf("%w: %v", ErrUnavailable, err)
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(io.LimitReader(resp.Body, 16<<20))
	if err != nil {
		return nil, fmt.Errorf("%w: %v", ErrUnavailable, err)
	}
	switch {
	case resp.StatusCode == http.StatusUnauthorized || resp.StatusCode == http.StatusForbidden:
		return nil, ErrUnauthorized
	case resp.StatusCode == http.StatusNotFound:
		return nil, ErrNotFound
	case resp.StatusCode == http.StatusTooManyRequests || resp.StatusCode >= 500:
		return nil, fmt.Errorf("%w: status %d", ErrUnavailable, resp.StatusCode)
	case resp.StatusCode/100 != 2:
		return nil, fmt.Errorf("vetmanager: status %d", resp.StatusCode)
	}
	var env envelope
	if err := json.Unmarshal(body, &env); err != nil {
		return nil, fmt.Errorf("vetmanager: unreadable answer: %w", err)
	}
	if !env.Success {
		return nil, fmt.Errorf("vetmanager: %s", Shorten(env.Message, 200))
	}
	data := map[string]json.RawMessage{}
	if len(env.Data) > 0 && string(env.Data) != "null" {
		if err := json.Unmarshal(env.Data, &data); err != nil {
			return nil, fmt.Errorf("vetmanager: unexpected data: %w", err)
		}
	}
	return data, nil
}

// list reads every page of a list endpoint (at most max items) into out.
func list[T any](ctx context.Context, c *Client, path, entity string, q url.Values, max int) ([]T, error) {
	var all []T
	for offset := 0; ; offset += pageSize {
		page := url.Values{}
		for k, v := range q {
			page[k] = v
		}
		page.Set("limit", strconv.Itoa(pageSize))
		page.Set("offset", strconv.Itoa(offset))
		data, err := c.call(ctx, path, page)
		if err != nil {
			return nil, err
		}
		var items []T
		if raw, ok := data[entity]; ok {
			if err := json.Unmarshal(raw, &items); err != nil {
				return nil, fmt.Errorf("vetmanager: unexpected %s list: %w", entity, err)
			}
		}
		all = append(all, items...)
		var total int
		if raw, ok := data["totalCount"]; ok {
			var n flexInt
			_ = json.Unmarshal(raw, &n)
			total = int(n)
		}
		if len(items) == 0 || len(all) >= total || len(all) >= max {
			break
		}
	}
	if len(all) > max {
		all = all[:max]
	}
	return all, nil
}

// one reads a single record from data.<entity>, which is an object (or a
// one-element list).
func one[T any](ctx context.Context, c *Client, path, entity string) (T, error) {
	var out T
	data, err := c.call(ctx, path, nil)
	if err != nil {
		return out, err
	}
	raw := bytes.TrimSpace(data[entity])
	if len(raw) == 0 || string(raw) == "null" {
		return out, ErrNotFound
	}
	if raw[0] == '[' {
		var items []T
		if err := json.Unmarshal(raw, &items); err != nil || len(items) == 0 {
			return out, ErrNotFound
		}
		return items[0], nil
	}
	if err := json.Unmarshal(raw, &out); err != nil {
		return out, fmt.Errorf("vetmanager: unexpected %s: %w", entity, err)
	}
	return out, nil
}

func cached[T any](c *Client, key string, ttl time.Duration, load func() (T, error)) (T, error) {
	key = c.scope + "|" + key
	if v, ok := c.cache.get(key); ok {
		if t, ok := v.(T); ok {
			return t, nil
		}
	}
	v, err := load()
	if err == nil {
		c.cache.set(key, v, ttl)
	}
	return v, err
}

// Users lists the clinic's employees.
func (c *Client) Users(ctx context.Context) ([]User, error) {
	return cached(c, "users", referenceTTL, func() ([]User, error) {
		raw, err := list[rawUser](ctx, c, "/rest/api/user", "user", nil, 1000)
		if err != nil {
			return nil, err
		}
		out := make([]User, len(raw))
		for i, u := range raw {
			out[i] = u.user()
		}
		return out, nil
	})
}

// MedicalCards returns the patient's medical history, the latest entry first,
// at most limit entries. Entries with no date are dropped: they cannot be put
// in order. The answer is read leniently, since the entity's field names have
// only been checked against clinics that keep few records (see cmd/vmcheck).
func (c *Client) MedicalCards(ctx context.Context, petID int64, limit int) ([]MedicalCard, error) {
	key := fmt.Sprintf("medcards|%d|%d", petID, limit)
	return cached(c, key, patientTTL, func() ([]MedicalCard, error) {
		q := url.Values{
			"filter": {filterParam(cond{"patient_id", petID, "="})},
			"sort":   {sortParam("date_create", "DESC")},
			"limit":  {strconv.Itoa(limit)},
		}
		data, err := c.call(ctx, "/rest/api/MedicalCards", q)
		if err != nil {
			return nil, err
		}
		var raw []rawMedicalCard
		for name, v := range data {
			// The list sits under the entity's name, in whatever case VetManager spells it.
			if strings.EqualFold(name, "medicalcards") {
				if err := json.Unmarshal(v, &raw); err != nil {
					return nil, fmt.Errorf("vetmanager: unexpected medical cards: %w", err)
				}
			}
		}
		out := make([]MedicalCard, 0, len(raw))
		for _, r := range raw {
			if m := r.medicalCard(c.loc); !m.At.IsZero() {
				out = append(out, m)
			}
		}
		sort.SliceStable(out, func(i, j int) bool { return out[i].At.After(out[j].At) })
		if len(out) > limit {
			out = out[:limit]
		}
		return out, nil
	})
}

// Pet returns one patient with the owner's name.
func (c *Client) Pet(ctx context.Context, id int64) (Pet, error) {
	return cached(c, fmt.Sprintf("pet|%d", id), patientTTL, func() (Pet, error) {
		raw, err := one[rawPet](ctx, c, "/rest/api/pet/"+strconv.FormatInt(id, 10), "pet")
		if err != nil {
			return Pet{}, err
		}
		return raw.pet(c.loc), nil
	})
}

// Search finds owners and their pets by name, pet name or phone. It is not
// cached: the query may be a person's name or number.
func (c *Client) Search(ctx context.Context, query string, limit int) ([]SearchResult, error) {
	q := url.Values{"search_query": {query}, "limit": {strconv.Itoa(limit)}}
	data, err := c.call(ctx, "/rest/api/client/clientsSearchData", q)
	if err != nil {
		return nil, err
	}
	var raw []rawSearchClient
	if r, ok := data["client"]; ok {
		if err := json.Unmarshal(r, &raw); err != nil {
			return nil, fmt.Errorf("vetmanager: unexpected search answer: %w", err)
		}
	}
	out := make([]SearchResult, 0, len(raw))
	for _, r := range raw {
		out = append(out, r.result(c.loc))
	}
	return out, nil
}

// RecentPatients returns the patients who had a visit that starts in [from, to),
// the latest visit first, each once, at most max of them. Deleted visits do not count.
func (c *Client) RecentPatients(ctx context.Context, from, to time.Time, max int) ([]Pet, error) {
	key := fmt.Sprintf("recent|%d|%d|%d", from.Unix()/3600, to.Unix()/3600, max)
	return cached(c, key, patientTTL, func() ([]Pet, error) {
		q := url.Values{
			"filter": {filterParam(
				cond{"admission_date", from.In(c.loc).Format(timeLayout), ">="},
				cond{"admission_date", to.In(c.loc).Format(timeLayout), "<"},
			)},
			"sort": {sortParam("admission_date", "DESC")},
		}
		raw, err := list[rawAdmission](ctx, c, "/rest/api/admission", "admission", q, 1000)
		if err != nil {
			return nil, err
		}
		seen := map[int64]bool{}
		var out []Pet
		for _, a := range raw {
			if a.Status == "deleted" {
				continue
			}
			pet, ok := a.pet(c.loc)
			if !ok || seen[pet.ID] {
				continue
			}
			seen[pet.ID] = true
			out = append(out, pet)
			if len(out) >= max {
				break
			}
		}
		return out, nil
	})
}

// MedicalCardsSince is the patient's medical history from the given moment on,
// the latest entry first.
func (c *Client) MedicalCardsSince(ctx context.Context, petID int64, since time.Time) ([]MedicalCard, error) {
	all, err := c.MedicalCards(ctx, petID, 50)
	if err != nil {
		return nil, err
	}
	var out []MedicalCard
	for _, m := range all {
		if !m.At.Before(since) {
			out = append(out, m)
		}
	}
	return out, nil
}
