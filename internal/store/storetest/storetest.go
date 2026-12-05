// Package storetest gives tests a real PostgreSQL.
//
// A package's TestMain calls Run, which starts one postgres:18-bookworm
// container (or uses TEST_DATABASE_URL, a superuser DSN of a server you already
// run), creates the roles from deploy/postgres/roles.sql and applies the
// migrations to a template database. Every test then gets its own database
// cloned from that template, and connects as aura_app, the same restricted role
// the API uses in production.
package storetest

import (
	"context"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/testcontainers/testcontainers-go"
	tcpostgres "github.com/testcontainers/testcontainers-go/modules/postgres"
	"github.com/testcontainers/testcontainers-go/wait"

	"github.com/nikenesx/aura-server/internal/store"
)

// Image is the PostgreSQL major version the schema is built and tested for.
const Image = "postgres:18-bookworm"

const rolePassword = "test"

var shared struct {
	container testcontainers.Container
	host      string // host:port
	adminUser string
	adminPass string
	template  string
	counter   atomic.Int64
}

// Run starts the database, runs the package's tests and cleans up. Use it as
//
//	func TestMain(m *testing.M) { os.Exit(storetest.Run(m)) }
func Run(m *testing.M) int {
	ctx := context.Background()
	if err := start(ctx); err != nil {
		fmt.Fprintln(os.Stderr, "storetest:", err)
		return 1
	}
	code := m.Run()
	if shared.container != nil {
		_ = testcontainers.TerminateContainer(shared.container)
	}
	return code
}

func start(ctx context.Context) error {
	if raw := os.Getenv("TEST_DATABASE_URL"); raw != "" {
		cfg, err := pgx.ParseConfig(raw)
		if err != nil {
			return fmt.Errorf("TEST_DATABASE_URL: %w", err)
		}
		shared.host = fmt.Sprintf("%s:%d", cfg.Host, cfg.Port)
		shared.adminUser, shared.adminPass = cfg.User, cfg.Password
	} else {
		c, err := tcpostgres.Run(ctx, Image,
			tcpostgres.WithUsername("postgres"),
			tcpostgres.WithPassword("postgres"),
			tcpostgres.WithDatabase("postgres"),
			// Several test databases are alive at once and fsync only slows the tests.
			testcontainers.WithCmdArgs("-c", "fsync=off", "-c", "max_connections=200"),
			testcontainers.WithWaitStrategy(
				wait.ForLog("database system is ready to accept connections").WithOccurrence(2).WithStartupTimeout(90*time.Second)),
		)
		if err != nil {
			return fmt.Errorf("start %s (is Docker running? or set TEST_DATABASE_URL): %w", Image, err)
		}
		shared.container = c
		host, err := c.Host(ctx)
		if err != nil {
			return err
		}
		port, err := c.MappedPort(ctx, "5432/tcp")
		if err != nil {
			return err
		}
		shared.host = fmt.Sprintf("%s:%s", host, port.Port())
		shared.adminUser, shared.adminPass = "postgres", "postgres"
	}
	return buildTemplate(ctx)
}

func dsn(user, pass, db string) string {
	u := url.URL{Scheme: "postgres", User: url.UserPassword(user, pass), Host: shared.host, Path: "/" + db}
	u.RawQuery = "sslmode=disable"
	return u.String()
}

func adminDSN(db string) string { return dsn(shared.adminUser, shared.adminPass, db) }

// RolesSQL is deploy/postgres/roles.sql, the file production applies too.
func RolesSQL() (string, error) {
	_, file, _, _ := runtime.Caller(0)
	raw, err := os.ReadFile(filepath.Join(filepath.Dir(file), "..", "..", "..", "deploy", "postgres", "roles.sql"))
	return string(raw), err
}

func buildTemplate(ctx context.Context) error {
	admin, err := pgx.Connect(ctx, adminDSN("postgres"))
	if err != nil {
		return fmt.Errorf("connect as superuser: %w", err)
	}
	defer admin.Close(ctx)

	name := fmt.Sprintf("aura_tmpl_%d", os.Getpid())
	_, _ = admin.Exec(ctx, fmt.Sprintf(`DROP DATABASE IF EXISTS %s WITH (FORCE)`, name))
	if _, err := admin.Exec(ctx, fmt.Sprintf(`CREATE DATABASE %s`, name)); err != nil {
		return err
	}
	roles, err := RolesSQL()
	if err != nil {
		return err
	}
	tmpl, err := pgx.Connect(ctx, adminDSN(name))
	if err != nil {
		return err
	}
	_, err = tmpl.Exec(ctx, roles)
	if err == nil {
		for _, r := range []string{"aura_app", "aura_migrator", "aura_readonly"} {
			if _, err = tmpl.Exec(ctx, fmt.Sprintf(`ALTER ROLE %s PASSWORD '%s'`, r, rolePassword)); err != nil {
				break
			}
		}
	}
	_ = tmpl.Close(ctx)
	if err != nil {
		return fmt.Errorf("apply roles.sql: %w", err)
	}
	if err := store.Migrate(ctx, dsn("aura_migrator", rolePassword, name)); err != nil {
		return err
	}
	shared.template = name
	return nil
}

// Env is one test's private database.
type Env struct {
	// DB is connected as aura_app, with the privileges the API has.
	DB *store.DB
	// Name is the database's name.
	Name string
	// AppDSN, MigrateDSN and ReadonlyDSN connect to it as the three login roles.
	AppDSN, MigrateDSN, ReadonlyDSN string
	// Clinic is a clinic created for the test.
	Clinic store.Clinic
}

// New clones the template into a fresh database that lives until the test ends.
func New(t testing.TB) *Env {
	t.Helper()
	ctx := context.Background()
	admin, err := pgx.Connect(ctx, adminDSN("postgres"))
	if err != nil {
		t.Fatalf("connect as superuser: %v", err)
	}
	defer admin.Close(ctx)

	name := fmt.Sprintf("t_%d_%d", os.Getpid(), shared.counter.Add(1))
	if _, err := admin.Exec(ctx, fmt.Sprintf(`CREATE DATABASE %s TEMPLATE %s OWNER aura_owner`, name, shared.template)); err != nil {
		t.Fatalf("create test database: %v", err)
	}
	e := &Env{
		Name:        name,
		AppDSN:      dsn("aura_app", rolePassword, name),
		MigrateDSN:  dsn("aura_migrator", rolePassword, name),
		ReadonlyDSN: dsn("aura_readonly", rolePassword, name),
	}
	db, err := store.Open(ctx, e.AppDSN, store.PoolOptions{MaxConns: 8, MinConns: 1, ConnectTimeout: 10 * time.Second})
	if err != nil {
		t.Fatalf("open test database: %v", err)
	}
	e.DB = db
	t.Cleanup(func() {
		_ = db.Close()
		conn, err := pgx.Connect(context.Background(), adminDSN("postgres"))
		if err != nil {
			return
		}
		defer conn.Close(context.Background())
		_, _ = conn.Exec(context.Background(), fmt.Sprintf(`DROP DATABASE IF EXISTS %s WITH (FORCE)`, name))
	})

	clinic, err := db.CreateClinic(ctx, "Test clinic")
	if err != nil {
		t.Fatalf("create clinic: %v", err)
	}
	e.Clinic = clinic
	return e
}

// Admin connects to the test database as the superuser, for checks the
// application role is not allowed to make.
func (e *Env) Admin(t testing.TB) *pgx.Conn {
	t.Helper()
	conn, err := pgx.Connect(context.Background(), adminDSN(e.Name))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = conn.Close(context.Background()) })
	return conn
}

// AddUser creates an active doctor in the test clinic. The password hash is a
// placeholder: tests that log in create users through auth.Service instead.
func (e *Env) AddUser(t testing.TB, username string) store.User {
	t.Helper()
	u, err := e.DB.CreateUser(context.Background(), store.User{
		ClinicID: e.Clinic.ID, Username: username, PasswordHash: "x", DisplayName: username, Role: store.RoleDoctor,
	})
	if err != nil {
		t.Fatalf("create user %s: %v", username, err)
	}
	return u
}
