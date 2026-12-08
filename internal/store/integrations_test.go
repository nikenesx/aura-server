package store_test

import (
	"errors"
	"testing"

	"github.com/nikenesx/aura-server/internal/store"
	"github.com/nikenesx/aura-server/internal/store/storetest"
)

func TestIntegrationLifecycle(t *testing.T) {
	e := storetest.New(t)
	if _, err := e.DB.Integration(ctx, e.Clinic.ID); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("no integration yet: %v", err)
	}
	in := store.Integration{ClinicID: e.Clinic.ID, Kind: store.KindVetManager, Domain: "demo-clinic", APIKeyEnc: []byte("sealed-1")}
	if err := e.DB.UpsertIntegration(ctx, in); err != nil {
		t.Fatal(err)
	}
	got, err := e.DB.Integration(ctx, e.Clinic.ID)
	if err != nil || !got.Enabled || got.Domain != "demo-clinic" || got.TimeZone != "Europe/Moscow" || string(got.APIKeyEnc) != "sealed-1" {
		t.Fatalf("got %+v, %v", got, err)
	}

	in.Domain, in.APIKeyEnc = "other", []byte("sealed-2")
	if err := e.DB.UpsertIntegration(ctx, in); err != nil {
		t.Fatal(err)
	}
	got, _ = e.DB.Integration(ctx, e.Clinic.ID)
	if got.Domain != "other" || string(got.APIKeyEnc) != "sealed-2" {
		t.Fatalf("upsert did not replace: %+v", got)
	}

	if err := e.DB.DisableIntegration(ctx, e.Clinic.ID); err != nil {
		t.Fatal(err)
	}
	got, _ = e.DB.Integration(ctx, e.Clinic.ID)
	if got.Enabled || len(got.APIKeyEnc) != 0 {
		t.Fatalf("disable must switch off and forget the key: %+v", got)
	}
	// Connecting again switches it back on.
	if err := e.DB.UpsertIntegration(ctx, in); err != nil {
		t.Fatal(err)
	}
	if got, _ = e.DB.Integration(ctx, e.Clinic.ID); !got.Enabled {
		t.Fatal("upsert must switch the integration on")
	}
}

func TestIntegrationRejectsBadDomain(t *testing.T) {
	e := storetest.New(t)
	err := e.DB.UpsertIntegration(ctx, store.Integration{
		ClinicID: e.Clinic.ID, Kind: store.KindVetManager, Domain: "evil.example.com/x", APIKeyEnc: []byte("k"),
	})
	if err == nil {
		t.Fatal("a domain with dots or slashes must be refused")
	}
}
