package main

import (
	"bytes"
	"context"
	"os"
	"strings"
	"testing"

	"github.com/nikenesx/aura-server/internal/store/storetest"
)

func TestMain(m *testing.M) { os.Exit(storetest.Run(m)) }

// admin runs one aura-admin command against the test database.
func admin(t *testing.T, e *storetest.Env, stdin string, args ...string) (string, error) {
	t.Helper()
	t.Setenv("DATABASE_URL", e.AppDSN)
	var out bytes.Buffer
	err := run(context.Background(), args, strings.NewReader(stdin), &out)
	return out.String(), err
}

func TestAdminWorkflow(t *testing.T) {
	e := storetest.New(t)
	ctx := context.Background()

	out, err := admin(t, e, "", "clinic", "create", "--name", "Second clinic")
	if err != nil || !strings.Contains(out, "created clinic Second clinic") {
		t.Fatalf("clinic create: %q %v", out, err)
	}
	if out, _ = admin(t, e, "", "clinic", "list"); !strings.Contains(out, "Second clinic") || !strings.Contains(out, "Test clinic") {
		t.Fatalf("clinic list: %q", out)
	}

	// The password comes from stdin and must satisfy the rules.
	if _, err := admin(t, e, "short\n", "user", "create", "--clinic", e.Clinic.ID, "--username", "ivanova"); err == nil {
		t.Fatal("a short password must be refused")
	}
	if _, err := admin(t, e, "", "user", "create", "--clinic", e.Clinic.ID, "--username", "ivanova"); err == nil {
		t.Fatal("no password on stdin must be refused")
	}
	out, err = admin(t, e, "a long enough password\n", "user", "create", "--clinic", e.Clinic.ID,
		"--username", "Ivanova", "--name", "Ivanova A.", "--role", "doctor")
	if err != nil || !strings.Contains(out, "created doctor ivanova") {
		t.Fatalf("user create: %q %v", out, err)
	}
	if _, err := admin(t, e, "a long enough password\n", "user", "create", "--clinic", e.Clinic.ID, "--username", "ivanova"); err == nil {
		t.Fatal("a taken username must be refused")
	}
	if _, err := admin(t, e, "a long enough password\n", "user", "create", "--clinic", e.Clinic.ID, "--username", "bad name"); err == nil {
		t.Fatal("a bad username must be refused")
	}
	if _, err := admin(t, e, "a long enough password\n", "user", "create", "--clinic", e.Clinic.ID, "--username", "boss", "--role", "god"); err == nil {
		t.Fatal("an unknown role must be refused")
	}
	if out, _ = admin(t, e, "", "user", "list", "--clinic", e.Clinic.ID); !strings.Contains(out, "ivanova") || !strings.Contains(out, "Test clinic") {
		t.Fatalf("user list: %q", out)
	}

	if out, err = admin(t, e, "another long password\n", "user", "passwd", "ivanova"); err != nil || !strings.Contains(out, "changed") {
		t.Fatalf("passwd: %q %v", out, err)
	}
	if out, err = admin(t, e, "", "user", "disable", "ivanova"); err != nil || !strings.Contains(out, "disabled") {
		t.Fatalf("disable: %q %v", out, err)
	}
	if u, _ := e.DB.UserByUsername(ctx, "ivanova"); u.IsActive {
		t.Fatal("the user must be disabled")
	}
	if _, err = admin(t, e, "", "user", "enable", "ivanova"); err != nil {
		t.Fatal(err)
	}
	if out, err = admin(t, e, "", "sessions", "revoke", "ivanova"); err != nil || !strings.Contains(out, "ended 0 session") {
		t.Fatalf("revoke: %q %v", out, err)
	}
	if _, err = admin(t, e, "", "user", "disable", "nobody"); err == nil {
		t.Fatal("an unknown user must be an error")
	}

	// Every change is in the audit log, attributed to the CLI.
	rows, err := e.Admin(t).Query(ctx, `SELECT action FROM aura.audit_log WHERE details->>'actor' = 'cli' ORDER BY id`)
	if err != nil {
		t.Fatal(err)
	}
	var actions []string
	for rows.Next() {
		var a string
		_ = rows.Scan(&a)
		actions = append(actions, a)
	}
	rows.Close()
	want := "clinic_create,user_create,password_reset,user_disable,user_enable,sessions_revoke"
	if got := strings.Join(actions, ","); got != want {
		t.Fatalf("audit:\n got %s\nwant %s", got, want)
	}
}
