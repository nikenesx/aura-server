package vetmanager

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func fixture(t *testing.T, name string) []byte {
	t.Helper()
	b, err := os.ReadFile("testdata/" + name)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

// fakeVM serves handlers by path and checks the API key header.
func fakeVM(t *testing.T, routes map[string]http.HandlerFunc) (*Client, *int32) {
	t.Helper()
	var calls int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		atomic.AddInt32(&calls, 1)
		if r.Header.Get("X-REST-API-KEY") != "good-key" {
			http.Error(w, "no", http.StatusUnauthorized)
			return
		}
		if h, ok := routes[r.URL.Path]; ok {
			h(w, r)
			return
		}
		http.NotFound(w, r)
	}))
	t.Cleanup(srv.Close)
	c, err := NewClient(Config{BaseURL: srv.URL, APIKey: "good-key", Cache: NewCache(), Scope: "clinic"})
	if err != nil {
		t.Fatal(err)
	}
	return c, &calls
}

func serve(body []byte) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write(body)
	}
}

func TestAdmissionsParsesNestedPatientAndDropsDeleted(t *testing.T) {
	var gotFilter, gotSort string
	c, _ := fakeVM(t, map[string]http.HandlerFunc{
		"/rest/api/admission": func(w http.ResponseWriter, r *http.Request) {
			gotFilter, gotSort = r.URL.Query().Get("filter"), r.URL.Query().Get("sort")
			serve(fixture(t, "admissions.json"))(w, r)
		},
	})
	from := time.Date(2026, 12, 6, 0, 0, 0, 0, c.Location())
	list, err := c.Admissions(context.Background(), 7, from, from.Add(24*time.Hour))
	if err != nil {
		t.Fatal(err)
	}
	if len(list) != 1 {
		t.Fatalf("the deleted visit must be dropped, got %d", len(list))
	}
	a := list[0]
	if a.ID != 101 || a.UserID != 7 || a.PatientID != 55 || a.ClientID != 9 || a.Status != "accepted" {
		t.Fatalf("ids/status: %+v", a)
	}
	if got := a.At.Format("2006-01-02 15:04 -0700"); got != "2026-12-06 10:30 +0300" {
		t.Fatalf("time in the clinic's zone: %s", got)
	}
	if a.Length != 30*time.Minute {
		t.Fatalf("length %v", a.Length)
	}
	p := a.Pet
	if p.ID != 55 || p.Name != "Муся" || p.Species != "Кошка" || p.Breed != "Британская короткошёрстная" || p.Sex != "female" {
		t.Fatalf("pet: %+v", p)
	}
	if p.Birthday == nil || p.Birthday.Format("2006-01-02") != "2020-05-01" || p.WeightKg != 4.5 {
		t.Fatalf("pet birthday/weight: %+v", p)
	}
	if a.OwnerName != "Иванова Анна Петровна" || p.OwnerName != a.OwnerName {
		t.Fatalf("owner: %q / %q", a.OwnerName, p.OwnerName)
	}

	var conds []cond
	if err := json.Unmarshal([]byte(gotFilter), &conds); err != nil || len(conds) != 3 {
		t.Fatalf("filter %q: %v", gotFilter, err)
	}
	if conds[0].Property != "user_id" || conds[1].Operator != ">=" || conds[1].Value != "2026-12-06 00:00:00" ||
		conds[2].Operator != "<" || conds[2].Value != "2026-12-07 00:00:00" {
		t.Fatalf("filter: %+v", conds)
	}
	if !strings.Contains(gotSort, "admission_date") {
		t.Fatalf("sort %q", gotSort)
	}
}

func TestPetEndpointShape(t *testing.T) {
	c, _ := fakeVM(t, map[string]http.HandlerFunc{"/rest/api/pet/55": serve(fixture(t, "pet.json"))})
	p, err := c.Pet(context.Background(), 55)
	if err != nil {
		t.Fatal(err)
	}
	if p.Name != "Муся" || p.Breed != "Британская короткошёрстная" || p.Species != "Кошка" || p.OwnerID != 9 ||
		p.OwnerName != "Иванова Анна Петровна" || p.WeightKg != 4.5 {
		t.Fatalf("%+v", p)
	}
}

func TestZeroDatesAndWeightMeanUnknown(t *testing.T) {
	c, _ := fakeVM(t, map[string]http.HandlerFunc{"/rest/api/pet/2": serve(
		[]byte(`{"success":true,"message":"","data":{"totalCount":1,"pet":{"id":2,"alias":"Барсик","birthday":"0000-00-00","weight":"0.0000000000","note":null,"breed":null,"owner":null}}}`))})
	p, err := c.Pet(context.Background(), 2)
	if err != nil {
		t.Fatal(err)
	}
	if p.Birthday != nil || p.WeightKg != 0 || p.Breed != "" || p.OwnerName != "" {
		t.Fatalf("%+v", p)
	}
}

func TestSearch(t *testing.T) {
	var q string
	c, calls := fakeVM(t, map[string]http.HandlerFunc{
		"/rest/api/client/clientsSearchData": func(w http.ResponseWriter, r *http.Request) {
			q = r.URL.Query().Get("search_query")
			serve(fixture(t, "search.json"))(w, r)
		},
	})
	got, err := c.Search(context.Background(), "Иванова", 10)
	if err != nil || len(got) != 1 {
		t.Fatalf("%v %v", got, err)
	}
	if q != "Иванова" || got[0].ClientID != 9 || got[0].OwnerName != "Иванова Анна Петровна" || len(got[0].Pets) != 2 {
		t.Fatalf("%+v (query %q)", got, q)
	}
	if p := got[0].Pets[0]; p.ID != 55 || p.Name != "Муся" || p.Species != "Кошка" || p.Breed != "Британская" || p.Birthday == nil {
		t.Fatalf("%+v", p)
	}
	if _, err := c.Search(context.Background(), "Иванова", 10); err != nil || *calls != 2 {
		t.Fatalf("a search must not be cached (calls=%d, err=%v)", *calls, err)
	}
}

func TestUsers(t *testing.T) {
	c, calls := fakeVM(t, map[string]http.HandlerFunc{"/rest/api/user": serve(fixture(t, "users.json"))})
	list, err := c.Users(context.Background())
	if err != nil || len(list) != 2 {
		t.Fatalf("%v %v", list, err)
	}
	if u := list[0]; u.ID != 7 || u.FullName() != "Петров Пётр Петрович" || u.Login != "petrov" || !u.Active || u.Position != "Ветеринарный врач" {
		t.Fatalf("%+v", u)
	}
	if list[1].Active {
		t.Fatal("is_active 0 must be inactive")
	}
	if _, err := c.Users(context.Background()); err != nil || *calls != 1 {
		t.Fatalf("users are cached (calls=%d)", *calls)
	}
}

func TestPagination(t *testing.T) {
	old := pageSize
	pageSize = 2
	t.Cleanup(func() { pageSize = old })

	var offsets []string
	c, _ := fakeVM(t, map[string]http.HandlerFunc{"/rest/api/user": func(w http.ResponseWriter, r *http.Request) {
		off, _ := strconv.Atoi(r.URL.Query().Get("offset"))
		offsets = append(offsets, r.URL.Query().Get("offset")+"/"+r.URL.Query().Get("limit"))
		var items []string
		for i := off; i < min(off+2, 5); i++ {
			items = append(items, `{"id":`+strconv.Itoa(i+1)+`,"last_name":"U`+strconv.Itoa(i+1)+`","is_active":1}`)
		}
		_, _ = w.Write([]byte(`{"success":true,"data":{"totalCount":5,"user":[` + strings.Join(items, ",") + `]}}`))
	}})
	list, err := c.Users(context.Background())
	if err != nil || len(list) != 5 || list[4].ID != 5 {
		t.Fatalf("%v %v", list, err)
	}
	if strings.Join(offsets, " ") != "0/2 2/2 4/2" {
		t.Fatalf("requests: %v", offsets)
	}
}

func TestErrors(t *testing.T) {
	c, _ := fakeVM(t, map[string]http.HandlerFunc{
		"/rest/api/pet/1": func(w http.ResponseWriter, r *http.Request) { http.Error(w, "boom", http.StatusBadGateway) },
		"/rest/api/pet/2": func(w http.ResponseWriter, r *http.Request) { http.Error(w, "slow down", http.StatusTooManyRequests) },
		"/rest/api/pet/3": serve([]byte(`{"success":false,"message":"Pet not found"}`)),
		"/rest/api/pet/4": serve([]byte(`{"success":true,"data":{"totalCount":0}}`)),
	})
	ctx := context.Background()
	if _, err := c.Pet(ctx, 1); !errors.Is(err, ErrUnavailable) {
		t.Fatalf("5xx: %v", err)
	}
	if _, err := c.Pet(ctx, 2); !errors.Is(err, ErrUnavailable) {
		t.Fatalf("429: %v", err)
	}
	if _, err := c.Pet(ctx, 3); err == nil || errors.Is(err, ErrUnavailable) {
		t.Fatalf("success:false: %v", err)
	}
	if _, err := c.Pet(ctx, 4); !errors.Is(err, ErrNotFound) {
		t.Fatalf("missing entity: %v", err)
	}
	if _, err := c.Pet(ctx, 99); !errors.Is(err, ErrNotFound) {
		t.Fatalf("404: %v", err)
	}

	bad, err := NewClient(Config{BaseURL: "http://127.0.0.1:1", APIKey: "x"})
	if err != nil {
		t.Fatal(err)
	}
	_, err = bad.Search(ctx, "секретная фамилия", 5)
	if !errors.Is(err, ErrUnavailable) || strings.Contains(err.Error(), "секретная") {
		t.Fatalf("a network error must say unavailable and not echo the query: %v", err)
	}
}

func TestWrongKeyIsUnauthorized(t *testing.T) {
	c, _ := fakeVM(t, map[string]http.HandlerFunc{"/rest/api/user": serve(fixture(t, "users.json"))})
	c.key = "bad"
	if _, err := c.Users(context.Background()); !errors.Is(err, ErrUnauthorized) {
		t.Fatalf("%v", err)
	}
}

func TestCacheExpires(t *testing.T) {
	cache := NewCache()
	now := time.Now()
	cache.now = func() time.Time { return now }
	cache.set("k", 1, time.Minute)
	if _, ok := cache.get("k"); !ok {
		t.Fatal("fresh entry missing")
	}
	now = now.Add(2 * time.Minute)
	if _, ok := cache.get("k"); ok {
		t.Fatal("stale entry served")
	}
}

func TestCacheKeepsClinicsApart(t *testing.T) {
	shared := NewCache()
	a, _ := NewClient(Config{BaseURL: "http://x", APIKey: "k", Cache: shared, Scope: "A"})
	b, _ := NewClient(Config{BaseURL: "http://x", APIKey: "k", Cache: shared, Scope: "B"})
	_, _ = cached(a, "pet|1", time.Minute, func() (Pet, error) { return Pet{Name: "A-pet"}, nil })
	got, _ := cached(b, "pet|1", time.Minute, func() (Pet, error) { return Pet{Name: "B-pet"}, nil })
	if got.Name != "B-pet" {
		t.Fatalf("clinic B was served clinic A's data: %+v", got)
	}
}

func TestCleanText(t *testing.T) {
	in := "<p>Жалобы:&nbsp;рвота,&nbsp;вялость</p><p>Назначено:<br/>1) Церукал&nbsp;0,5 мл<br>2) Диета</p>\r\n\r\n\r\n<b>Итог</b> &amp; наблюдение"
	want := "Жалобы: рвота, вялость\nНазначено:\n1) Церукал 0,5 мл\n2) Диета\n\nИтог & наблюдение"
	if got := CleanText(in); got != want {
		t.Fatalf("got %q\nwant %q", got, want)
	}
	if CleanText("  <br> ") != "" {
		t.Fatal("only markup must clean to empty")
	}
	if got := Shorten("абвгде", 3); got != "абв…" {
		t.Fatalf("Shorten: %q", got)
	}
	if got := Shorten("аб", 3); got != "аб" {
		t.Fatalf("Shorten short: %q", got)
	}
}
