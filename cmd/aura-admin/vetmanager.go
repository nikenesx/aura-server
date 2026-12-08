package main

import (
	"bufio"
	"encoding/base64"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"regexp"
	"strings"

	"golang.org/x/term"

	"github.com/nikenesx/aura-server/internal/secretbox"
	"github.com/nikenesx/aura-server/internal/store"
	"github.com/nikenesx/aura-server/internal/vetmanager"
)

// hostResolver finds a clinic's VetManager address; tests replace it.
var hostResolver vetmanager.HostResolver = vetmanager.NewResolver()

var domainPattern = regexp.MustCompile(`^[a-z0-9-]{1,63}$`)

// secrets returns the box that seals clinics' API keys. INTEGRATIONS_KEY must be
// the same value the API runs with, or the API cannot open what is stored here.
func (c *cli) secrets() (*secretbox.Box, error) {
	raw := strings.TrimSpace(os.Getenv("INTEGRATIONS_KEY"))
	if raw == "" {
		return nil, errors.New("INTEGRATIONS_KEY must be set, to the same value as the API's (set -a; . /opt/aura-server/.env)")
	}
	key, err := base64.StdEncoding.DecodeString(raw)
	if err != nil {
		return nil, errors.New("INTEGRATIONS_KEY is not base64")
	}
	return secretbox.New(key)
}

// vetmanagerConnect checks an API key against VetManager and stores it, encrypted:
// for a whole clinic (--clinic), or for one doctor's own account (--user).
func (c *cli) vetmanagerConnect(args []string) error {
	fs := flag.NewFlagSet("vetmanager connect", flag.ContinueOnError)
	clinic := fs.String("clinic", "", "clinic id")
	user := fs.String("user", "", "an Aura login: this doctor works in their own VetManager account")
	domain := fs.String("domain", "", "the clinic's VetManager name: medvezo52 for medvezo52.vetmanager2.ru")
	tz := fs.String("tz", "Europe/Moscow", "the clinic's time zone")
	if err := fs.Parse(args); err != nil {
		return err
	}
	*domain = strings.ToLower(strings.TrimSpace(*domain))
	if (*clinic == "") == (*user == "") || *domain == "" {
		return errors.New("--domain and exactly one of --clinic, --user are required")
	}
	if !domainPattern.MatchString(*domain) {
		return errors.New("--domain is only the clinic's name (letters, digits, hyphens), without .vetmanager.ru")
	}
	box, err := c.secrets()
	if err != nil {
		return err
	}
	var found *store.Clinic
	var doctor store.User
	if *user != "" {
		doctor, err = c.db.UserByUsername(c.ctx, strings.ToLower(strings.TrimSpace(*user)))
		if err != nil {
			return fmt.Errorf("no account %q", *user)
		}
	} else {
		clinics, err := c.db.ListClinics(c.ctx)
		if err != nil {
			return err
		}
		for i := range clinics {
			if clinics[i].ID == *clinic {
				found = &clinics[i]
			}
		}
		if found == nil || found.ArchivedAt != nil {
			return fmt.Errorf("clinic %s does not exist (or is archived)", *clinic)
		}
	}

	key, err := c.readSecret("VetManager REST API key: ")
	if err != nil {
		return err
	}
	if key == "" {
		return errors.New("the API key is empty")
	}
	base, err := hostResolver.Resolve(c.ctx, *domain)
	if err != nil {
		return fmt.Errorf("cannot find %q in VetManager: %w", *domain, err)
	}
	client, err := vetmanager.NewClient(vetmanager.Config{BaseURL: base, APIKey: key, TimeZone: *tz})
	if err != nil {
		return err
	}
	users, err := client.Users(c.ctx)
	switch {
	case errors.Is(err, vetmanager.ErrUnauthorized):
		return errors.New("VetManager refused this API key; nothing was saved")
	case err != nil:
		return fmt.Errorf("could not check the key: %w", err)
	}

	sealed, err := box.Seal([]byte(key))
	if err != nil {
		return err
	}
	if *user != "" {
		err = c.db.UpsertUserIntegration(c.ctx, store.Integration{
			UserID: doctor.ID, Kind: store.KindVetManager, Domain: *domain, TimeZone: *tz, APIKeyEnc: sealed,
		})
		if err != nil {
			return err
		}
		c.audit("vetmanager_connect", doctor.ClinicID, "user", doctor.ID, map[string]any{"domain": *domain, "time_zone": *tz})
		fmt.Fprintf(c.out, "connected %s to VetManager %q: the key works, %d employee(s) found.\n", doctor.Username, *domain, len(users))
		fmt.Fprintln(c.out, "This doctor now works in their own VetManager account; other doctors keep the clinic's.")
		fmt.Fprintln(c.out, "A running API picks the change up within a minute.")
		return nil
	}
	err = c.db.UpsertIntegration(c.ctx, store.Integration{
		ClinicID: found.ID, Kind: store.KindVetManager, Domain: *domain, TimeZone: *tz, APIKeyEnc: sealed,
	})
	if err != nil {
		return err
	}
	// The key itself never goes to the audit log.
	c.audit("vetmanager_connect", found.ID, "clinic", found.ID, map[string]any{"domain": *domain, "time_zone": *tz})
	fmt.Fprintf(c.out, "connected %s to VetManager %q: the key works, %d employee(s) found.\n", found.Name, *domain, len(users))
	fmt.Fprintln(c.out, "Doctors can now find the clinic's patients there, and their medical cards join the history a card is made with.")
	fmt.Fprintln(c.out, "A running API picks the change up within a minute.")
	return nil
}

func (c *cli) vetmanagerDisconnect(args []string) error {
	fs := flag.NewFlagSet("vetmanager disconnect", flag.ContinueOnError)
	clinic := fs.String("clinic", "", "clinic id")
	user := fs.String("user", "", "an Aura login whose own VetManager account to disconnect")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if (*clinic == "") == (*user == "") {
		return errors.New("exactly one of --clinic, --user is required")
	}
	if *user != "" {
		doctor, err := c.db.UserByUsername(c.ctx, strings.ToLower(strings.TrimSpace(*user)))
		if err != nil {
			return fmt.Errorf("no account %q", *user)
		}
		if err := c.db.DisableUserIntegration(c.ctx, doctor.ID); errors.Is(err, store.ErrNotFound) {
			return fmt.Errorf("%s has no VetManager account of their own", doctor.Username)
		} else if err != nil {
			return err
		}
		c.audit("vetmanager_disconnect", doctor.ClinicID, "user", doctor.ID, nil)
		fmt.Fprintln(c.out, "disconnected; the stored key was erased, the doctor falls back to the clinic's connection")
		return nil
	}
	err := c.db.DisableIntegration(c.ctx, *clinic)
	if errors.Is(err, store.ErrNotFound) {
		return fmt.Errorf("clinic %s has no VetManager connection", *clinic)
	}
	if err != nil {
		return err
	}
	c.audit("vetmanager_disconnect", *clinic, "clinic", *clinic, nil)
	fmt.Fprintln(c.out, "disconnected; the stored key was erased")
	return nil
}

// readSecret reads one value without echo on a terminal, or one line from a pipe.
func (c *cli) readSecret(prompt string) (string, error) {
	if f, ok := c.in.(*os.File); ok && term.IsTerminal(int(f.Fd())) {
		fmt.Fprint(c.out, prompt)
		b, err := term.ReadPassword(int(f.Fd()))
		fmt.Fprintln(c.out)
		return strings.TrimSpace(string(b)), err
	}
	line, err := bufio.NewReader(c.in).ReadString('\n')
	if err != nil && (!errors.Is(err, io.EOF) || line == "") {
		return "", errors.New("no value on standard input")
	}
	return strings.TrimSpace(line), nil
}
