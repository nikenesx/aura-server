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
	"strconv"
	"strings"
	"text/tabwriter"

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

func (c *cli) registry() (*vetmanager.Registry, error) {
	box, err := c.secrets()
	if err != nil {
		return nil, err
	}
	reg := vetmanager.NewRegistry(c.db, box)
	reg.SetResolver(hostResolver)
	return reg, nil
}

// vetmanagerConnect checks a clinic's API key against VetManager and stores it, encrypted.
func (c *cli) vetmanagerConnect(args []string) error {
	fs := flag.NewFlagSet("vetmanager connect", flag.ContinueOnError)
	clinic := fs.String("clinic", "", "clinic id")
	domain := fs.String("domain", "", "the clinic's VetManager name: medvezo52 for medvezo52.vetmanager2.ru")
	tz := fs.String("tz", "Europe/Moscow", "the clinic's time zone")
	if err := fs.Parse(args); err != nil {
		return err
	}
	*domain = strings.ToLower(strings.TrimSpace(*domain))
	if *clinic == "" || *domain == "" {
		return errors.New("--clinic and --domain are required")
	}
	if !domainPattern.MatchString(*domain) {
		return errors.New("--domain is only the clinic's name (letters, digits, hyphens), without .vetmanager.ru")
	}
	box, err := c.secrets()
	if err != nil {
		return err
	}
	clinics, err := c.db.ListClinics(c.ctx)
	if err != nil {
		return err
	}
	var found *store.Clinic
	for i := range clinics {
		if clinics[i].ID == *clinic {
			found = &clinics[i]
		}
	}
	if found == nil || found.ArchivedAt != nil {
		return fmt.Errorf("clinic %s does not exist (or is archived)", *clinic)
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
	err = c.db.UpsertIntegration(c.ctx, store.Integration{
		ClinicID: found.ID, Kind: store.KindVetManager, Domain: *domain, TimeZone: *tz, APIKeyEnc: sealed,
	})
	if err != nil {
		return err
	}
	// The key itself never goes to the audit log.
	c.audit("vetmanager_connect", found.ID, "clinic", found.ID, map[string]any{"domain": *domain, "time_zone": *tz})
	fmt.Fprintf(c.out, "connected %s to VetManager %q: the key works, %d employee(s) found.\n", found.Name, *domain, len(users))
	fmt.Fprintf(c.out, "Next: aura-admin vetmanager users --clinic %s, then vetmanager map USERNAME VM_USER_ID for every doctor.\n", found.ID)
	fmt.Fprintln(c.out, "A running API picks the change up within a minute.")
	return nil
}

func (c *cli) vetmanagerDisconnect(args []string) error {
	fs := flag.NewFlagSet("vetmanager disconnect", flag.ContinueOnError)
	clinic := fs.String("clinic", "", "clinic id")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if *clinic == "" {
		return errors.New("--clinic is required")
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

// vetmanagerUsers lists the clinic's VetManager employees next to the Aura
// accounts linked to them, with a guess for the ones not linked yet.
func (c *cli) vetmanagerUsers(args []string) error {
	fs := flag.NewFlagSet("vetmanager users", flag.ContinueOnError)
	clinic := fs.String("clinic", "", "clinic id")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if *clinic == "" {
		return errors.New("--clinic is required")
	}
	reg, err := c.registry()
	if err != nil {
		return err
	}
	client, err := reg.For(c.ctx, *clinic)
	if err != nil {
		return fmt.Errorf("clinic %s: %w", *clinic, err)
	}
	vmUsers, err := client.Users(c.ctx)
	if err != nil {
		return err
	}
	accounts, err := c.db.ListUsers(c.ctx, *clinic)
	if err != nil {
		return err
	}
	linked := map[int64]string{}
	for _, u := range accounts {
		if u.VMUserID != nil {
			linked[*u.VMUserID] = u.Username
		}
	}

	w := tabwriter.NewWriter(c.out, 0, 4, 2, ' ', 0)
	fmt.Fprintln(w, "VM ID\tNAME\tLOGIN\tACTIVE\tAURA USER")
	for _, v := range vmUsers {
		who := linked[v.ID]
		if who == "" {
			if guess := guessAccount(accounts, v); guess != "" {
				who = "? " + guess
			} else {
				who = "-"
			}
		}
		fmt.Fprintf(w, "%d\t%s\t%s\t%t\t%s\n", v.ID, v.FullName(), v.Login, v.Active, who)
	}
	fmt.Fprintln(w, "\n(? marks a guess by name or login: confirm it with vetmanager map)")
	return w.Flush()
}

// guessAccount finds an unlinked Aura account that looks like the VetManager employee.
func guessAccount(accounts []store.User, v vetmanager.User) string {
	for _, u := range accounts {
		if u.VMUserID != nil {
			continue
		}
		if strings.EqualFold(u.DisplayName, v.FullName()) || (v.Login != "" && strings.EqualFold(u.Username, v.Login)) {
			return u.Username
		}
	}
	return ""
}

func (c *cli) vetmanagerMap(args []string) error {
	if len(args) != 2 {
		return errors.New("usage: vetmanager map USERNAME VM_USER_ID")
	}
	u, err := c.oneUser(args[:1])
	if err != nil {
		return err
	}
	id, err := strconv.ParseInt(args[1], 10, 64)
	if err != nil || id <= 0 {
		return errors.New("VM_USER_ID must be a positive number (see vetmanager users)")
	}
	reg, err := c.registry()
	if err != nil {
		return err
	}
	client, err := reg.For(c.ctx, u.ClinicID)
	if err != nil {
		return fmt.Errorf("the clinic of %s: %w", u.Username, err)
	}
	vmUsers, err := client.Users(c.ctx)
	if err != nil {
		return err
	}
	var vm *vetmanager.User
	for i := range vmUsers {
		if vmUsers[i].ID == id {
			vm = &vmUsers[i]
		}
	}
	if vm == nil {
		return fmt.Errorf("VetManager has no employee %d in this clinic", id)
	}
	switch err := c.db.SetVMUser(c.ctx, u.ID, &id); {
	case errors.Is(err, store.ErrConflict):
		return fmt.Errorf("another account of this clinic is already linked to VetManager employee %d", id)
	case err != nil:
		return err
	}
	c.audit("vetmanager_map", u.ClinicID, "user", u.ID, map[string]any{"username": u.Username, "vm_user_id": id})
	fmt.Fprintf(c.out, "%s is now %s in VetManager (%d)\n", u.Username, vm.FullName(), id)
	return nil
}

func (c *cli) vetmanagerUnmap(args []string) error {
	u, err := c.oneUser(args)
	if err != nil {
		return err
	}
	if err := c.db.SetVMUser(c.ctx, u.ID, nil); err != nil {
		return err
	}
	c.audit("vetmanager_unmap", u.ClinicID, "user", u.ID, map[string]any{"username": u.Username})
	fmt.Fprintf(c.out, "%s is no longer linked to VetManager\n", u.Username)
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
