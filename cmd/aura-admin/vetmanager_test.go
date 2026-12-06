package main

import (
	"bytes"
	"context"
	"encoding/base64"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/nikenesx/aura-server/internal/secretbox"
	"github.com/nikenesx/aura-server/internal/store"
	"github.com/nikenesx/aura-server/internal/store/storetest"
)

type staticHost string

func (h staticHost) Resolve(context.Context, string) (string, error) { return string(h), nil }

func fakeVetManager(t *testing.T) {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("X-REST-API-KEY") != "good-key" {
			http.Error(w, "no", http.StatusUnauthorized)
			return
		}
		_, _ = w.Write([]byte(`{"success":true,"data":{"totalCount":2,"user":[
			{"id":7,"last_name":"Петров","first_name":"Пётр","login":"petrov","is_active":1},
			{"id":8,"last_name":"Сидорова","first_name":"Мария","login":"sidorova","is_active":1}]}}`))
	}))
	t.Cleanup(srv.Close)
	old := hostResolver
	hostResolver = staticHost(srv.URL)
	t.Cleanup(func() { hostResolver = old })
}

func TestVetManagerCommands(t *testing.T) {
	e := storetest.New(t)
	ctx := context.Background()
	fakeVetManager(t)
	petrov, sidorova := e.AddUser(t, "petrov"), e.AddUser(t, "sidorova")

	connect := []string{"vetmanager", "connect", "--clinic", e.Clinic.ID, "--domain", "demo-clinic"}

	t.Setenv("INTEGRATIONS_KEY", "")
	if _, err := admin(t, e, "good-key\n", connect...); err == nil || !strings.Contains(err.Error(), "INTEGRATIONS_KEY") {
		t.Fatalf("without the encryption key: %v", err)
	}
	t.Setenv("INTEGRATIONS_KEY", base64.StdEncoding.EncodeToString(bytes.Repeat([]byte{3}, 32)))

	if _, err := admin(t, e, "good-key\n", "vetmanager", "connect", "--clinic", e.Clinic.ID, "--domain", "evil.example.com"); err == nil {
		t.Fatal("a domain with dots must be refused")
	}
	if _, err := admin(t, e, "good-key\n", "vetmanager", "connect", "--clinic", store.NewID(), "--domain", "demo-clinic"); err == nil {
		t.Fatal("an unknown clinic must be refused")
	}
	if _, err := admin(t, e, "wrong-key\n", connect...); err == nil || !strings.Contains(err.Error(), "refused") {
		t.Fatalf("a wrong key: %v", err)
	}
	if _, err := e.DB.Integration(ctx, e.Clinic.ID); err == nil {
		t.Fatal("a refused key must not be saved")
	}
	if _, err := admin(t, e, "\n", connect...); err == nil {
		t.Fatal("an empty key must be refused")
	}

	out, err := admin(t, e, "good-key\n", connect...)
	if err != nil || !strings.Contains(out, "2 employee(s)") {
		t.Fatalf("connect: %q %v", out, err)
	}
	in, err := e.DB.Integration(ctx, e.Clinic.ID)
	if err != nil || !in.Enabled || in.Domain != "demo-clinic" {
		t.Fatalf("stored: %+v %v", in, err)
	}
	if bytes.Contains(in.APIKeyEnc, []byte("good-key")) {
		t.Fatal("the key is stored in plain text")
	}
	box, _ := secretbox.New(bytes.Repeat([]byte{3}, 32))
	if plain, err := box.Open(in.APIKeyEnc); err != nil || string(plain) != "good-key" {
		t.Fatalf("the stored key does not open: %q %v", plain, err)
	}

	out, err = admin(t, e, "", "vetmanager", "users", "--clinic", e.Clinic.ID)
	if err != nil || !strings.Contains(out, "Петров Пётр") || !strings.Contains(out, "? petrov") || !strings.Contains(out, "? sidorova") {
		t.Fatalf("users: %q %v", out, err)
	}

	if out, err = admin(t, e, "", "vetmanager", "map", "petrov", "7"); err != nil || !strings.Contains(out, "Петров Пётр") {
		t.Fatalf("map: %q %v", out, err)
	}
	if u, _ := e.DB.UserByID(ctx, petrov.ID); u.VMUserID == nil || *u.VMUserID != 7 {
		t.Fatalf("not linked: %+v", u.VMUserID)
	}
	if _, err = admin(t, e, "", "vetmanager", "map", "sidorova", "7"); err == nil || !strings.Contains(err.Error(), "already linked") {
		t.Fatalf("the same employee twice: %v", err)
	}
	if _, err = admin(t, e, "", "vetmanager", "map", "sidorova", "99"); err == nil {
		t.Fatal("an employee VetManager does not have must be refused")
	}
	if _, err = admin(t, e, "", "vetmanager", "map", "sidorova", "x"); err == nil {
		t.Fatal("a non-numeric id must be refused")
	}
	if out, err = admin(t, e, "", "vetmanager", "users", "--clinic", e.Clinic.ID); err != nil || !strings.Contains(out, "petrov") || strings.Contains(out, "? petrov") {
		t.Fatalf("a linked account is shown without a question mark: %q %v", out, err)
	}
	if _, err = admin(t, e, "", "vetmanager", "unmap", "petrov"); err != nil {
		t.Fatal(err)
	}
	if u, _ := e.DB.UserByID(ctx, petrov.ID); u.VMUserID != nil {
		t.Fatal("still linked after unmap")
	}
	_ = sidorova

	if out, err = admin(t, e, "", "vetmanager", "disconnect", "--clinic", e.Clinic.ID); err != nil || !strings.Contains(out, "erased") {
		t.Fatalf("disconnect: %q %v", out, err)
	}
	if in, _ = e.DB.Integration(ctx, e.Clinic.ID); in.Enabled || len(in.APIKeyEnc) != 0 {
		t.Fatalf("after disconnect: %+v", in)
	}
	if _, err = admin(t, e, "", "vetmanager", "users", "--clinic", e.Clinic.ID); err == nil {
		t.Fatal("a disconnected clinic has no employees to list")
	}
	if _, err = admin(t, e, "", "vetmanager", "disconnect", "--clinic", store.NewID()); err == nil {
		t.Fatal("disconnecting a clinic that was never connected must say so")
	}

	// The audit log has the changes, and never the key.
	var actions, details string
	err = e.Admin(t).QueryRow(ctx,
		`SELECT string_agg(action, ' ' ORDER BY id), string_agg(coalesce(details::text, ''), ' ') FROM aura.audit_log WHERE action LIKE 'vetmanager%'`).
		Scan(&actions, &details)
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"vetmanager_connect", "vetmanager_map", "vetmanager_unmap", "vetmanager_disconnect"} {
		if !strings.Contains(actions, want) {
			t.Errorf("audit lacks %s: %q", want, actions)
		}
	}
	if strings.Contains(details, "good-key") || strings.Contains(details, "wrong-key") {
		t.Fatalf("a key reached the audit log: %s", details)
	}
}
