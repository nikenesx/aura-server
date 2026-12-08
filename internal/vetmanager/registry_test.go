package vetmanager

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"

	"github.com/nikenesx/aura-server/internal/secretbox"
	"github.com/nikenesx/aura-server/internal/store"
)

func newResolver(t *testing.T, body string, calls *int32) *Resolver {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		atomic.AddInt32(calls, 1)
		_, _ = w.Write([]byte(body))
	}))
	t.Cleanup(srv.Close)
	r := NewResolver()
	r.BillingURL = srv.URL + "/host/"
	return r
}

func TestResolveCachesAndBuildsBase(t *testing.T) {
	var calls int32
	r := newResolver(t, `{"protocol":"https","host":"vetmanager2.ru","url":"medvezo52.vetmanager2.ru","success":true}`, &calls)
	for range 3 {
		base, err := r.Resolve(context.Background(), "medvezo52")
		if err != nil || base != "https://medvezo52.vetmanager2.ru" {
			t.Fatalf("%q %v", base, err)
		}
	}
	if calls != 1 {
		t.Fatalf("the lookup must be cached for a day, got %d calls", calls)
	}
}

func TestResolveRefusesForeignHosts(t *testing.T) {
	for name, body := range map[string]string{
		"other domain":   `{"protocol":"https","url":"medvezo52.evil.example","success":true}`,
		"other clinic":   `{"protocol":"https","url":"someone-else.vetmanager.ru","success":true}`,
		"plain http":     `{"protocol":"http","url":"medvezo52.vetmanager.ru","success":true}`,
		"internal host":  `{"protocol":"https","url":"medvezo52.vetmanager.ru.internal","success":true}`,
		"not successful": `{"success":false}`,
	} {
		var calls int32
		if _, err := newResolver(t, body, &calls).Resolve(context.Background(), "medvezo52"); err == nil {
			t.Errorf("%s: must be refused", name)
		}
	}
}

type fakeIntegrations struct {
	in    store.Integration
	err   error
	calls int
	// user is a doctor's own connection; users without one get ErrNotFound.
	user store.Integration
}

func (f *fakeIntegrations) UserIntegration(ctx context.Context, userID string) (store.Integration, error) {
	if f.user.UserID == "" || f.user.UserID != userID {
		return store.Integration{}, store.ErrNotFound
	}
	return f.user, nil
}

func (f *fakeIntegrations) Integration(ctx context.Context, clinicID string) (store.Integration, error) {
	f.calls++
	return f.in, f.err
}

func TestRegistry(t *testing.T) {
	box, _ := secretbox.New(make([]byte, 32))
	sealed, _ := box.Seal([]byte("good-key"))

	db := &fakeIntegrations{err: store.ErrNotFound}
	reg := NewRegistry(db, box)
	if _, err := reg.For(context.Background(), "c1", ""); !errors.Is(err, ErrNotConnected) {
		t.Fatalf("no integration: %v", err)
	}
	if _, err := reg.For(context.Background(), "c1", ""); !errors.Is(err, ErrNotConnected) || db.calls != 1 {
		t.Fatalf("the answer is remembered for a minute (db calls %d): %v", db.calls, err)
	}

	db = &fakeIntegrations{in: store.Integration{ClinicID: "c2", Kind: store.KindVetManager, Domain: "clinic", APIKeyEnc: sealed, Enabled: false}}
	if _, err := NewRegistry(db, box).For(context.Background(), "c2", ""); !errors.Is(err, ErrNotConnected) {
		t.Fatalf("disabled: %v", err)
	}

	db = &fakeIntegrations{in: store.Integration{ClinicID: "c3", Kind: store.KindVetManager, Domain: "clinic", APIKeyEnc: sealed, Enabled: true}}
	if _, err := NewRegistry(db, nil).For(context.Background(), "c3", ""); !errors.Is(err, ErrNotConnected) {
		t.Fatalf("no INTEGRATIONS_KEY: %v", err)
	}

	other, _ := secretbox.New(append([]byte{1}, make([]byte, 31)...))
	_, err := NewRegistry(db, other).For(context.Background(), "c3", "")
	if err == nil || errors.Is(err, ErrNotConnected) {
		t.Fatalf("a key that cannot be decrypted is an error, not 'not connected': %v", err)
	}
}

func TestRegistryPrefersTheDoctorsOwnAccount(t *testing.T) {
	box, _ := secretbox.New(make([]byte, 32))
	sealed, _ := box.Seal([]byte("good-key"))
	clinic := store.Integration{ClinicID: "c1", Kind: store.KindVetManager, Domain: "clinicwide", APIKeyEnc: sealed, Enabled: true}
	own := store.Integration{UserID: "u1", Kind: store.KindVetManager, Domain: "mine", APIKeyEnc: sealed, Enabled: true}
	db := &fakeIntegrations{in: clinic, user: own}
	reg := NewRegistry(db, box)
	reg.SetResolver(fixedResolver{})

	mine, err := reg.For(context.Background(), "c1", "u1")
	if err != nil || mine.Domain() != "mine" {
		t.Fatalf("own account: %v %v", mine, err)
	}
	// Another doctor of the same clinic gets the clinic's.
	other, err := reg.For(context.Background(), "c1", "u2")
	if err != nil || other.Domain() != "clinicwide" {
		t.Fatalf("clinic account: %v %v", other, err)
	}
	// A doctor whose own connection is switched off falls back to the clinic's.
	db.user.Enabled = false
	off, err := NewRegistry(db, box).withResolver(fixedResolver{}).For(context.Background(), "c1", "u1")
	if err != nil || off.Domain() != "clinicwide" {
		t.Fatalf("switched off: %v %v", off, err)
	}
}

type fixedResolver struct{}

func (fixedResolver) Resolve(ctx context.Context, domain string) (string, error) {
	return "https://" + domain + ".vetmanager2.ru", nil
}
