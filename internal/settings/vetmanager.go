package settings

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"regexp"
	"strings"

	"github.com/nikenesx/aura-server/internal/auth"
	"github.com/nikenesx/aura-server/internal/httpx"
	"github.com/nikenesx/aura-server/internal/secretbox"
	"github.com/nikenesx/aura-server/internal/store"
	"github.com/nikenesx/aura-server/internal/vetmanager"
)

// VetManager is what the doctor's own VetManager connection needs. Left unset,
// the connection cannot be changed from here.
type VetManager struct {
	// Box seals the key; nil when the server has no INTEGRATIONS_KEY.
	Box      *secretbox.Box
	Resolver vetmanager.HostResolver
	// AllowedSuffixes are the hosts an address may end in.
	AllowedSuffixes []string
	// Forget drops what the server kept of the clinic's old connection.
	Forget func(clinicID string)
}

// WithVetManager turns on changing the VetManager connection.
func (h *Handler) WithVetManager(vm VetManager) *Handler {
	h.vm = &vm
	return h
}

type vmView struct {
	Connected bool   `json:"connected"`
	Domain    string `json:"domain,omitempty"`
}

var domainRe = regexp.MustCompile(`^[a-z0-9-]{1,63}$`)

// vmDomain finds the clinic's name in what a doctor typed: a link
// (https://clinic.vetmanager2.ru/...), an address (clinic.vetmanager.ru) or
// the name alone.
func vmDomain(input string, suffixes []string) (string, bool) {
	s := strings.ToLower(strings.TrimSpace(input))
	if i := strings.Index(s, "://"); i >= 0 {
		s = s[i+3:]
	}
	if i := strings.IndexAny(s, "/?#"); i >= 0 {
		s = s[:i]
	}
	if i := strings.LastIndexByte(s, '@'); i >= 0 {
		s = s[i+1:]
	}
	if i := strings.IndexByte(s, ':'); i >= 0 {
		s = s[:i]
	}
	name := s
	if i := strings.IndexByte(s, '.'); i >= 0 {
		name = s[:i]
		ok := false
		for _, suffix := range suffixes {
			ok = ok || strings.HasSuffix(s, suffix)
		}
		if !ok {
			return "", false
		}
	}
	return name, domainRe.MatchString(name)
}

// SetVetManager checks the address and the key against VetManager and, when
// they work, connects the doctor's clinic to it.
func (h *Handler) SetVetManager(w http.ResponseWriter, r *http.Request) {
	user, _ := auth.UserFrom(r.Context())
	if h.vm == nil || h.vm.Box == nil {
		httpx.WriteErrorCode(w, http.StatusServiceUnavailable, "the VetManager integration is off on this server", "vetmanager_off")
		return
	}
	var body struct {
		URL   string `json:"url"`
		Token string `json:"token"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 4<<10)).Decode(&body); err != nil {
		httpx.WriteError(w, http.StatusBadRequest, "body must be {url, token}")
		return
	}
	domain, ok := vmDomain(body.URL, h.vm.AllowedSuffixes)
	token := strings.TrimSpace(body.Token)
	if !ok {
		httpx.WriteErrorCode(w, http.StatusBadRequest, "the address is not a VetManager address", "vetmanager_bad_url")
		return
	}
	current, err := h.db.Integration(r.Context(), user.ClinicID)
	switch {
	case errors.Is(err, store.ErrNotFound):
	case err != nil:
		slog.Error("read integration", "error", err)
		httpx.WriteError(w, http.StatusInternalServerError, "internal error")
		return
	}
	if token == "" {
		httpx.WriteErrorCode(w, http.StatusBadRequest, "the key is empty", "vetmanager_bad_token")
		return
	}

	base, err := h.vm.Resolver.Resolve(r.Context(), domain)
	if err != nil {
		if errors.Is(err, vetmanager.ErrUnavailable) || r.Context().Err() != nil {
			httpx.WriteErrorCode(w, http.StatusBadGateway, "VetManager does not answer", "vetmanager_unavailable")
			return
		}
		httpx.WriteErrorCode(w, http.StatusBadRequest, "no such clinic in VetManager", "vetmanager_not_found")
		return
	}
	tz := current.TimeZone
	client, err := vetmanager.NewClient(vetmanager.Config{BaseURL: base, APIKey: token, TimeZone: tz})
	if err != nil {
		slog.Error("vetmanager client", "error", err)
		httpx.WriteError(w, http.StatusInternalServerError, "internal error")
		return
	}
	if _, err := client.Users(r.Context()); err != nil {
		switch {
		case errors.Is(err, vetmanager.ErrUnauthorized):
			httpx.WriteErrorCode(w, http.StatusBadRequest, "VetManager refused this key", "vetmanager_bad_token")
		default:
			slog.Warn("check vetmanager key", "error", err)
			httpx.WriteErrorCode(w, http.StatusBadGateway, "VetManager does not answer", "vetmanager_unavailable")
		}
		return
	}

	sealed, err := h.vm.Box.Seal([]byte(token))
	if err != nil {
		slog.Error("seal key", "error", err)
		httpx.WriteError(w, http.StatusInternalServerError, "internal error")
		return
	}
	err = h.db.UpsertIntegration(r.Context(), store.Integration{
		ClinicID: user.ClinicID, Kind: store.KindVetManager, Domain: domain, TimeZone: tz, APIKeyEnc: sealed,
	})
	if err != nil {
		slog.Error("save integration", "error", err)
		httpx.WriteError(w, http.StatusInternalServerError, "internal error")
		return
	}
	if h.vm.Forget != nil {
		h.vm.Forget(user.ClinicID)
	}
	// The key itself never goes to the audit log.
	h.audit(r, user, "vetmanager_connect", "clinic", user.ClinicID, map[string]any{"domain": domain, "by": "doctor"})
	h.reply(w, r, user)
}

// DeleteVetManager disconnects the doctor's clinic from VetManager.
func (h *Handler) DeleteVetManager(w http.ResponseWriter, r *http.Request) {
	user, _ := auth.UserFrom(r.Context())
	if err := h.db.DisableIntegration(r.Context(), user.ClinicID); err != nil && !errors.Is(err, store.ErrNotFound) {
		slog.Error("disable integration", "error", err)
		httpx.WriteError(w, http.StatusInternalServerError, "internal error")
		return
	}
	if h.vm != nil && h.vm.Forget != nil {
		h.vm.Forget(user.ClinicID)
	}
	h.audit(r, user, "vetmanager_disconnect", "clinic", user.ClinicID, map[string]any{"by": "doctor"})
	h.reply(w, r, user)
}

func (h *Handler) vmView(ctx context.Context, clinicID string) *vmView {
	in, err := h.db.Integration(ctx, clinicID)
	if err != nil || !in.Enabled || in.Kind != store.KindVetManager || len(in.APIKeyEnc) == 0 {
		return &vmView{}
	}
	return &vmView{Connected: true, Domain: in.Domain}
}
