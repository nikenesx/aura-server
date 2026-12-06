// Command aura-admin manages clinics and accounts in the API's database. It is
// run by hand on the server:
//
//	aura-admin clinic create --name "Vet clinic"
//	aura-admin clinic list
//	aura-admin user create --clinic <id> --username ivanova --name "Ivanova A." --role doctor
//	aura-admin user list [--clinic <id>]
//	aura-admin user passwd <username>
//	aura-admin user disable|enable <username>
//	aura-admin sessions revoke <username>
//	aura-admin vetmanager connect --clinic <id> --domain <name> [--tz Europe/Moscow]
//	aura-admin vetmanager disconnect --clinic <id>
//	aura-admin vetmanager users --clinic <id>
//	aura-admin vetmanager map <username> <vm user id>
//	aura-admin vetmanager unmap <username>
//
// It connects with DATABASE_URL, like the API. Passwords are read from the
// terminal without echo, or from standard input when it is piped; never from a
// flag, which would end up in the shell history and in `ps`. Every change is
// written to the audit log with details.actor = "cli".
package main

import (
	"bufio"
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"strings"
	"text/tabwriter"
	"time"

	"golang.org/x/term"

	"github.com/nikenesx/aura-server/internal/auth"
	"github.com/nikenesx/aura-server/internal/store"
)

const usage = `usage:
  aura-admin clinic create --name NAME
  aura-admin clinic list
  aura-admin user create --clinic ID --username NAME --role owner|admin|doctor [--name DISPLAY_NAME] [--email EMAIL]
  aura-admin user list [--clinic ID]
  aura-admin user passwd USERNAME
  aura-admin user disable USERNAME
  aura-admin user enable USERNAME
  aura-admin sessions revoke USERNAME
  aura-admin vetmanager connect --clinic ID --domain NAME [--tz ZONE]   (the REST API key is read from the terminal or stdin)
  aura-admin vetmanager disconnect --clinic ID
  aura-admin vetmanager users --clinic ID
  aura-admin vetmanager map USERNAME VM_USER_ID
  aura-admin vetmanager unmap USERNAME

DATABASE_URL must be set. Passwords are read from the terminal or from stdin.
The vetmanager commands also need INTEGRATIONS_KEY, the same as the API's.`

func main() {
	if err := run(context.Background(), os.Args[1:], os.Stdin, os.Stdout); err != nil {
		fmt.Fprintln(os.Stderr, "aura-admin:", err)
		os.Exit(1)
	}
}

type cli struct {
	ctx  context.Context
	db   *store.DB
	auth *auth.Service
	in   io.Reader
	out  io.Writer
}

func run(ctx context.Context, args []string, in io.Reader, out io.Writer) error {
	if len(args) < 2 {
		return errors.New(usage)
	}
	dsn := os.Getenv("DATABASE_URL")
	if dsn == "" {
		return errors.New("DATABASE_URL must be set (for example: set -a; . /opt/aura-server/.env)")
	}
	db, err := store.Open(ctx, dsn, store.PoolOptions{MaxConns: 2, MinConns: 1, ConnectTimeout: 10 * time.Second})
	if err != nil {
		return err
	}
	defer db.Close()
	if err := db.CheckSchema(ctx); err != nil {
		return err
	}
	svc, err := auth.NewService(db, time.Hour)
	if err != nil {
		return err
	}
	c := &cli{ctx: ctx, db: db, auth: svc, in: in, out: out}

	group, cmd, rest := args[0], args[1], args[2:]
	switch group + " " + cmd {
	case "clinic create":
		return c.clinicCreate(rest)
	case "clinic list":
		return c.clinicList()
	case "user create":
		return c.userCreate(rest)
	case "user list":
		return c.userList(rest)
	case "user passwd":
		return c.userPasswd(rest)
	case "user disable":
		return c.userSetActive(rest, false)
	case "user enable":
		return c.userSetActive(rest, true)
	case "sessions revoke":
		return c.sessionsRevoke(rest)
	case "vetmanager connect":
		return c.vetmanagerConnect(rest)
	case "vetmanager disconnect":
		return c.vetmanagerDisconnect(rest)
	case "vetmanager users":
		return c.vetmanagerUsers(rest)
	case "vetmanager map":
		return c.vetmanagerMap(rest)
	case "vetmanager unmap":
		return c.vetmanagerUnmap(rest)
	default:
		return fmt.Errorf("unknown command %q\n%s", group+" "+cmd, usage)
	}
}

// audit records a change made from the command line. A failure is reported but
// does not undo the change that has already been made.
func (c *cli) audit(action string, clinicID, entityType, entityID string, details map[string]any) {
	if details == nil {
		details = map[string]any{}
	}
	details["actor"] = "cli"
	err := c.db.Audit(c.ctx, store.Event{
		ClinicID: clinicID, Action: action, EntityType: entityType, EntityID: entityID, Details: details,
	})
	if err != nil {
		fmt.Fprintln(os.Stderr, "warning: the audit log entry was not written:", err)
	}
}

func (c *cli) clinicCreate(args []string) error {
	fs := flag.NewFlagSet("clinic create", flag.ContinueOnError)
	name := fs.String("name", "", "clinic name")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if n := len([]rune(strings.TrimSpace(*name))); n < 1 || n > 200 {
		return errors.New("--name must be 1 to 200 characters")
	}
	clinic, err := c.db.CreateClinic(c.ctx, strings.TrimSpace(*name))
	if err != nil {
		return err
	}
	c.audit("clinic_create", clinic.ID, "clinic", clinic.ID, map[string]any{"name": clinic.Name})
	fmt.Fprintf(c.out, "created clinic %s (%s)\n", clinic.Name, clinic.ID)
	return nil
}

func (c *cli) clinicList() error {
	list, err := c.db.ListClinics(c.ctx)
	if err != nil {
		return err
	}
	w := tabwriter.NewWriter(c.out, 0, 4, 2, ' ', 0)
	fmt.Fprintln(w, "ID\tNAME\tCREATED\tARCHIVED")
	for _, cl := range list {
		archived := "-"
		if cl.ArchivedAt != nil {
			archived = cl.ArchivedAt.Format(time.DateOnly)
		}
		fmt.Fprintf(w, "%s\t%s\t%s\t%s\n", cl.ID, cl.Name, cl.CreatedAt.Format(time.DateOnly), archived)
	}
	return w.Flush()
}

func (c *cli) userCreate(args []string) error {
	fs := flag.NewFlagSet("user create", flag.ContinueOnError)
	clinic := fs.String("clinic", "", "clinic id")
	username := fs.String("username", "", "login")
	name := fs.String("name", "", "display name (default: the login)")
	email := fs.String("email", "", "email (optional)")
	role := fs.String("role", store.RoleDoctor, "owner, admin or doctor")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if *clinic == "" || *username == "" {
		return errors.New("--clinic and --username are required")
	}
	password, err := c.readNewPassword()
	if err != nil {
		return err
	}
	u, err := c.auth.CreateUser(c.ctx, auth.NewUser{
		ClinicID: *clinic, Username: *username, DisplayName: *name, Email: *email, Role: *role, Password: password,
	})
	switch {
	case errors.Is(err, store.ErrConflict):
		return fmt.Errorf("the username or email is already taken")
	case errors.Is(err, store.ErrNotFound):
		return fmt.Errorf("clinic %s does not exist (or is archived)", *clinic)
	case err != nil:
		return err
	}
	c.audit("user_create", u.ClinicID, "user", u.ID, map[string]any{"username": u.Username, "role": u.Role})
	fmt.Fprintf(c.out, "created %s %s (%s)\n", u.Role, u.Username, u.ID)
	return nil
}

func (c *cli) userList(args []string) error {
	fs := flag.NewFlagSet("user list", flag.ContinueOnError)
	clinic := fs.String("clinic", "", "only this clinic")
	if err := fs.Parse(args); err != nil {
		return err
	}
	list, err := c.db.ListUsers(c.ctx, *clinic)
	if err != nil {
		return err
	}
	w := tabwriter.NewWriter(c.out, 0, 4, 2, ' ', 0)
	fmt.Fprintln(w, "USERNAME\tROLE\tACTIVE\tCLINIC\tLAST LOGIN\tID")
	for _, u := range list {
		last := "never"
		if u.LastLoginAt != nil {
			last = u.LastLoginAt.Format("2006-01-02 15:04")
		}
		fmt.Fprintf(w, "%s\t%s\t%t\t%s\t%s\t%s\n", u.Username, u.Role, u.IsActive, u.ClinicName, last, u.ID)
	}
	return w.Flush()
}

// oneUser parses a single USERNAME argument and looks the account up.
func (c *cli) oneUser(args []string) (store.User, error) {
	if len(args) != 1 {
		return store.User{}, errors.New("expected exactly one USERNAME")
	}
	u, err := c.db.UserByUsername(c.ctx, strings.ToLower(strings.TrimSpace(args[0])))
	if errors.Is(err, store.ErrNotFound) {
		return store.User{}, fmt.Errorf("no user %q", args[0])
	}
	return u, err
}

func (c *cli) userPasswd(args []string) error {
	u, err := c.oneUser(args)
	if err != nil {
		return err
	}
	password, err := c.readNewPassword()
	if err != nil {
		return err
	}
	if err := c.auth.SetPassword(c.ctx, u.ID, password); err != nil {
		return err
	}
	c.audit("password_reset", u.ClinicID, "user", u.ID, map[string]any{"username": u.Username})
	fmt.Fprintf(c.out, "password of %s changed; their sessions are ended\n", u.Username)
	return nil
}

func (c *cli) userSetActive(args []string, active bool) error {
	u, err := c.oneUser(args)
	if err != nil {
		return err
	}
	if err := c.db.SetActive(c.ctx, u.ID, active); err != nil {
		return err
	}
	action, word := "user_disable", "disabled"
	if active {
		action, word = "user_enable", "enabled"
	}
	c.audit(action, u.ClinicID, "user", u.ID, map[string]any{"username": u.Username})
	fmt.Fprintf(c.out, "%s %s\n", u.Username, word)
	return nil
}

func (c *cli) sessionsRevoke(args []string) error {
	u, err := c.oneUser(args)
	if err != nil {
		return err
	}
	n, err := c.db.DeleteUserSessions(c.ctx, u.ID)
	if err != nil {
		return err
	}
	c.audit("sessions_revoke", u.ClinicID, "user", u.ID, map[string]any{"username": u.Username, "sessions": n})
	fmt.Fprintf(c.out, "ended %d session(s) of %s\n", n, u.Username)
	return nil
}

// readNewPassword asks twice on a terminal (no echo), or takes one line from a pipe.
func (c *cli) readNewPassword() (string, error) {
	if f, ok := c.in.(*os.File); ok && term.IsTerminal(int(f.Fd())) {
		fd := int(f.Fd())
		fmt.Fprintf(c.out, "New password (%d to %d bytes): ", auth.MinPasswordLen, auth.MaxPasswordLen)
		first, err := term.ReadPassword(fd)
		fmt.Fprintln(c.out)
		if err != nil {
			return "", err
		}
		fmt.Fprint(c.out, "Repeat it: ")
		second, err := term.ReadPassword(fd)
		fmt.Fprintln(c.out)
		if err != nil {
			return "", err
		}
		if string(first) != string(second) {
			return "", errors.New("the passwords do not match")
		}
		return string(first), nil
	}
	line, err := bufio.NewReader(c.in).ReadString('\n')
	if err != nil && (!errors.Is(err, io.EOF) || line == "") {
		return "", errors.New("no password on standard input")
	}
	return strings.TrimRight(line, "\r\n"), nil
}
