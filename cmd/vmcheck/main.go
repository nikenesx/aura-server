// Command vmcheck probes a clinic's VetManager REST API and prints the shape
// of every answer aura-server relies on: HTTP status, totalCount and field
// names with their types. It never prints values: the clinic's data is real
// people's personal data.
//
//	VM_DOMAIN=medvezo52 VM_API_KEY=... go run ./cmd/vmcheck
//
// VM_HOST skips the billing lookup (for example https://medvezo52.vetmanager2.ru).
package main

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"regexp"
	"sort"
	"strings"
	"time"
)

func main() {
	domain := os.Getenv("VM_DOMAIN")
	key := os.Getenv("VM_API_KEY")
	if domain == "" || key == "" {
		fmt.Println("set VM_DOMAIN and VM_API_KEY")
		os.Exit(2)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()

	host := strings.TrimRight(os.Getenv("VM_HOST"), "/")
	fmt.Println("== billing host lookup")
	body, status, err := get(ctx, "https://billing-api.vetmanager.ru/host/"+url.PathEscape(domain), "")
	if err != nil {
		fmt.Println("FAIL", err)
	} else {
		fmt.Println("status", status)
		var v any
		if json.Unmarshal(body, &v) == nil {
			shape(v, "  ")
			if found := findURL(v); found != "" {
				// The host is the clinic's address, not personal data.
				fmt.Println("  host found:", found)
				if host == "" {
					host = found
				}
			}
		} else {
			fmt.Printf("  not JSON: %q\n", truncate(string(body), 200))
		}
	}
	if host == "" {
		fmt.Println("could not find the host; set VM_HOST")
		os.Exit(1)
	}
	p := prober{ctx: ctx, host: host, key: key}

	users := p.probe("users", "/rest/api/user", url.Values{"limit": {"1"}})
	p.probe("users, active only", "/rest/api/user", url.Values{"limit": {"1"},
		"filter": {`[{"property":"is_active","value":1,"operator":"="}]`}})

	last := p.probe("latest admission", "/rest/api/admission", url.Values{
		"limit": {"1"},
		"sort":  {`[{"property":"admission_date","direction":"DESC"}]`},
		"filter": {fmt.Sprintf(`[{"property":"admission_date","value":"%s","operator":"<="}]`,
			time.Now().Add(24*time.Hour).Format("2006-01-02 15:04:05"))},
	})
	adm := first(last, "admission")
	userID := num(adm, "user_id")
	petID := num(adm, "patient_id")
	clientID := num(adm, "client_id")
	if userID == "" {
		userID = num(first(users, "user"), "id")
	}
	fmt.Printf("\n(ids found: user=%v pet=%v client=%v)\n", userID != "", petID != "", clientID != "")

	from := time.Now().AddDate(0, 0, -30).Format("2006-01-02") + " 00:00:00"
	to := time.Now().AddDate(0, 0, 1).Format("2006-01-02") + " 00:00:00"
	p.probe("admissions of one doctor, last 30 days", "/rest/api/admission", url.Values{
		"limit": {"1"},
		"filter": {fmt.Sprintf(`[{"property":"user_id","value":%s,"operator":"="},`+
			`{"property":"admission_date","value":"%s","operator":">="},`+
			`{"property":"admission_date","value":"%s","operator":"<"}]`, orZero(userID), from, to)},
	})

	if petID != "" {
		p.probe("pet by id", "/rest/api/pet/"+petID, nil)
	}
	if clientID != "" {
		p.probe("client by id", "/rest/api/client/"+clientID, nil)
	}
	p.probe("pet types", "/rest/api/petType", url.Values{"limit": {"1"}})
	p.probe("breeds", "/rest/api/breed", url.Values{"limit": {"1"}})
	p.probe("combo manual names", "/rest/api/ComboManualName", url.Values{"limit": {"1"}})

	cardFilter := fmt.Sprintf(`[{"property":"patient_id","value":%s,"operator":"="}]`, orZero(petID))
	sortCards := `[{"property":"date_create","direction":"DESC"}]`
	p.probe("medical cards /MedicalCards", "/rest/api/MedicalCards", url.Values{"limit": {"1"}, "filter": {cardFilter}, "sort": {sortCards}})
	p.probe("medical cards /medicalCards", "/rest/api/medicalCards", url.Values{"limit": {"1"}, "filter": {cardFilter}, "sort": {sortCards}})
	if clientID != "" {
		p.probe("medical cards by client", "/rest/api/MedicalCards/MedicalcardsDataByClient", url.Values{"client_id": {clientID}})
	}
	if petID != "" {
		p.probe("vaccinations by pet", "/rest/api/MedicalCards/Vaccinations", url.Values{"pet_id": {petID}})
	}
	p.probe("search clients", "/rest/api/client/clientsSearchData", url.Values{"search_query": {"а"}, "limit": {"1"}})
}

type prober struct {
	ctx  context.Context
	host string
	key  string
}

func (p prober) probe(name, path string, q url.Values) any {
	fmt.Printf("\n== %s: GET %s\n", name, path)
	link := p.host + path
	if len(q) > 0 {
		link += "?" + q.Encode()
	}
	body, status, err := get(p.ctx, link, p.key)
	if err != nil {
		fmt.Println("FAIL", err)
		return nil
	}
	fmt.Println("status", status)
	var v any
	if err := json.Unmarshal(body, &v); err != nil {
		fmt.Printf("  not JSON (%d bytes)\n", len(body))
		return nil
	}
	if m, ok := v.(map[string]any); ok {
		if msg, ok := m["message"].(string); ok && status != http.StatusOK {
			fmt.Printf("  message: %q\n", truncate(msg, 200))
		}
		if d, ok := m["data"].(map[string]any); ok {
			if tc, ok := d["totalCount"]; ok {
				fmt.Println("  totalCount:", tc)
			}
		}
	}
	shape(v, "  ")
	return v
}

func get(ctx context.Context, link, key string) ([]byte, int, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, link, nil)
	if err != nil {
		return nil, 0, err
	}
	if key != "" {
		req.Header.Set("X-REST-API-KEY", key)
		req.Header.Set("X-REST-TIME-ZONE", "Europe/Moscow")
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return nil, 0, err
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(io.LimitReader(resp.Body, 8<<20))
	return body, resp.StatusCode, err
}

var (
	datelike = regexp.MustCompile(`^[0-9][0-9:\- .T+]*$`)
	digit    = regexp.MustCompile(`[0-9]`)
)

// shape prints field names and types, never values. Date-like strings show
// their layout with digits replaced by 9.
func shape(v any, indent string) {
	switch t := v.(type) {
	case map[string]any:
		keys := make([]string, 0, len(t))
		for k := range t {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		for _, k := range keys {
			switch c := t[k].(type) {
			case map[string]any:
				fmt.Printf("%s%s: object\n", indent, k)
				shape(c, indent+"  ")
			case []any:
				fmt.Printf("%s%s: array[%d]\n", indent, k, len(c))
				if len(c) > 0 {
					shape(c[0], indent+"  ")
				}
			default:
				fmt.Printf("%s%s: %s\n", indent, k, kind(c))
			}
		}
	case []any:
		fmt.Printf("%sarray[%d]\n", indent, len(t))
		if len(t) > 0 {
			shape(t[0], indent+"  ")
		}
	default:
		fmt.Printf("%s%s\n", indent, kind(t))
	}
}

func kind(v any) string {
	switch t := v.(type) {
	case nil:
		return "null"
	case bool:
		return "bool"
	case float64:
		return "number"
	case string:
		if t == "" {
			return "string(empty)"
		}
		if datelike.MatchString(t) {
			return "string " + digit.ReplaceAllString(t, "9")
		}
		return "string"
	default:
		return fmt.Sprintf("%T", v)
	}
}

// first returns data.<entity>[0] of a list answer.
func first(v any, entity string) map[string]any {
	m, _ := v.(map[string]any)
	d, _ := m["data"].(map[string]any)
	list, _ := d[entity].([]any)
	if len(list) == 0 {
		return nil
	}
	e, _ := list[0].(map[string]any)
	return e
}

func num(m map[string]any, k string) string {
	switch t := m[k].(type) {
	case string:
		if t != "" && t != "0" {
			return t
		}
	case float64:
		if t != 0 {
			return fmt.Sprintf("%.0f", t)
		}
	}
	return ""
}

func orZero(s string) string {
	if s == "" {
		return "0"
	}
	return s
}

func findURL(v any) string {
	var found string
	var walk func(any)
	walk = func(v any) {
		switch t := v.(type) {
		case map[string]any:
			for _, c := range t {
				walk(c)
			}
		case []any:
			for _, c := range t {
				walk(c)
			}
		case string:
			if found == "" && strings.HasPrefix(t, "http") {
				found = strings.TrimRight(t, "/")
			}
		}
	}
	walk(v)
	return found
}

func truncate(s string, n int) string {
	if len(s) > n {
		return s[:n] + "…"
	}
	return s
}
