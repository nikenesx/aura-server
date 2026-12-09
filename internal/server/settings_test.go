package server

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"
)

// fakeLayout answers the way a model would: the template's first line, then the card.
type fakeLayout struct {
	calls atomic.Int32
	err   error
}

func (f *fakeLayout) Layout(_ context.Context, template, cardText, _ string) (string, error) {
	f.calls.Add(1)
	if f.err != nil {
		return "", f.err
	}
	first, _, _ := strings.Cut(template, "\n")
	return first + "\n" + cardText, nil
}

func TestSettingsProfileAndTemplate(t *testing.T) {
	a := newAPI(t, 1<<20)
	token, _ := a.login("admin", testPassword)

	code, got := a.jsonDo(http.MethodGet, "/v1/settings", token, nil)
	if code != http.StatusOK || got["card_template"] != "" || got["last_name"] != "Dr." || got["first_name"] != "Admin" {
		t.Fatalf("initial settings: %d %v", code, got)
	}

	// The name: both parts are required, and display_name follows.
	if code, _ := a.jsonDo(http.MethodPut, "/v1/settings/profile", token, map[string]string{"last_name": "Петрова", "first_name": " "}); code != http.StatusBadRequest {
		t.Fatalf("empty first name: %d", code)
	}
	if code, _ := a.jsonDo(http.MethodPut, "/v1/settings/profile", token, map[string]string{"last_name": strings.Repeat("я", 61), "first_name": "Анна"}); code != http.StatusBadRequest {
		t.Fatalf("long name: %d", code)
	}
	code, got = a.jsonDo(http.MethodPut, "/v1/settings/profile", token, map[string]string{"last_name": "  Петрова ", "first_name": "Анна  Игоревна"})
	if code != http.StatusOK || got["last_name"] != "Петрова" || got["first_name"] != "Анна Игоревна" {
		t.Fatalf("set name: %d %v", code, got)
	}
	_, me := a.jsonDo(http.MethodGet, "/v1/auth/me", token, nil)
	if me["display_name"] != "Петрова Анна Игоревна" || me["last_name"] != "Петрова" {
		t.Fatalf("me after rename: %v", me)
	}

	// The template is the clinic's: another doctor of the clinic sees it, and it survives a new login.
	code, got = a.jsonDo(http.MethodPut, "/v1/settings/card-template", token, map[string]string{"template": "Жалобы:\r\nАнамнез:\n\n"})
	if code != http.StatusOK || got["card_template"] != "Жалобы:\nАнамнез:" || got["card_template_updated_by"] != "Петрова Анна Игоревна" {
		t.Fatalf("set template: %d %v", code, got)
	}
	a.addDoctor("bob", "bob password 1")
	other, _ := a.login("bob", "bob password 1")
	_, got = a.jsonDo(http.MethodGet, "/v1/settings", other, nil)
	if got["card_template"] != "Жалобы:\nАнамнез:" {
		t.Fatalf("another doctor sees: %v", got)
	}
	token2, _ := a.login("admin", testPassword)
	_, got = a.jsonDo(http.MethodGet, "/v1/settings", token2, nil)
	if got["card_template"] != "Жалобы:\nАнамнез:" {
		t.Fatalf("after a new login: %v", got)
	}

	// Too long, and then removed.
	if code, _ := a.jsonDo(http.MethodPut, "/v1/settings/card-template", token, map[string]string{"template": strings.Repeat("я", 20001)}); code != http.StatusRequestEntityTooLarge {
		t.Fatalf("long template: %d", code)
	}
	if code, got = a.jsonDo(http.MethodPut, "/v1/settings/card-template", token, map[string]string{"template": "  "}); code != http.StatusOK || got["card_template"] != "" {
		t.Fatalf("remove: %d %v", code, got)
	}

	// Audit holds the facts, never the template's words.
	actions := strings.Join(a.auditActions(), ",")
	if !strings.Contains(actions, "profile_update") || !strings.Contains(actions, "card_template_update") {
		t.Fatalf("audit: %s", actions)
	}
	if code, _ := a.jsonDo(http.MethodGet, "/v1/settings", "", nil); code != http.StatusUnauthorized {
		t.Fatalf("no token: %d", code)
	}
}

func TestTemplateText(t *testing.T) {
	a := newAPI(t, 1<<20)
	layout := &fakeLayout{}
	a.handler.Layout = layout
	token, _ := a.login("admin", testPassword)

	_, data := a.upload(token, "a.wav", "audio")
	var created struct {
		ID string `json:"id"`
	}
	_ = json.Unmarshal(data, &created)
	a.waitDone(token, created.ID)
	path := "/v1/appointments/" + created.ID + "/template-text"

	// No template: the card as it is, and the model is not asked.
	code, got := a.jsonDo(http.MethodPost, path, token, nil)
	if code != http.StatusOK || got["status"] != "no_template" || !strings.Contains(got["text"].(string), "Муся") || layout.calls.Load() != 0 {
		t.Fatalf("no template: %d %v", code, got)
	}

	a.jsonDo(http.MethodPut, "/v1/settings/card-template", token, map[string]string{"template": "ШАПКА\nЖалобы:"})
	code, got = a.jsonDo(http.MethodPost, path, token, nil)
	if code != http.StatusOK || got["status"] != "ready" || !strings.HasPrefix(got["text"].(string), "ШАПКА\n") || layout.calls.Load() != 1 {
		t.Fatalf("by template: %d %v", code, got)
	}
	// Asked again: kept, the model is not asked twice.
	a.jsonDo(http.MethodPost, path, token, nil)
	if layout.calls.Load() != 1 {
		t.Fatalf("not cached: %d calls", layout.calls.Load())
	}
	// A changed template makes it stale.
	a.jsonDo(http.MethodPut, "/v1/settings/card-template", token, map[string]string{"template": "ДРУГАЯ\nЖалобы:"})
	_, got = a.jsonDo(http.MethodPost, path, token, nil)
	if !strings.HasPrefix(got["text"].(string), "ДРУГАЯ\n") || layout.calls.Load() != 2 {
		t.Fatalf("stale: %v, %d calls", got, layout.calls.Load())
	}

	// The model failing never blocks the copy: the card's own text comes back.
	layout.err = errors.New("llm down")
	a.jsonDo(http.MethodPut, "/v1/settings/card-template", token, map[string]string{"template": "ТРЕТЬЯ"})
	code, got = a.jsonDo(http.MethodPost, path, token, nil)
	if code != http.StatusOK || got["status"] != "failed" || !strings.Contains(got["text"].(string), "Муся") {
		t.Fatalf("failed: %d %v", code, got)
	}

	// Another doctor's appointment is not found.
	a.addDoctor("bob", "bob password 1")
	other, _ := a.login("bob", "bob password 1")
	if code, _ := a.jsonDo(http.MethodPost, path, other, nil); code != http.StatusNotFound {
		t.Fatalf("someone else's appointment: %d", code)
	}
}

func TestRecommendationsText(t *testing.T) {
	a := newAPI(t, 1<<20)
	layout := &fakeLayout{}
	a.handler.Layout = layout
	token, _ := a.login("admin", testPassword)

	// The template is the clinic's setting, apart from the card template.
	code, got := a.jsonDo(http.MethodPut, "/v1/settings/recommendations-template", token, map[string]string{"template": "Памятка:\r\nКормить:\n"})
	if code != http.StatusOK || got["recommendations_template"] != "Памятка:\nКормить:" || got["card_template"] != "" {
		t.Fatalf("set recommendations template: %d %v", code, got)
	}
	if code, _ := a.jsonDo(http.MethodPut, "/v1/settings/recommendations-template", token, map[string]string{"template": strings.Repeat("я", 20001)}); code != http.StatusRequestEntityTooLarge {
		t.Fatalf("long template: %d", code)
	}
	a.jsonDo(http.MethodPut, "/v1/settings/card-template", token, map[string]string{"template": "Карта:"})
	if _, got = a.jsonDo(http.MethodGet, "/v1/settings", token, nil); got["recommendations_template"] != "Памятка:\nКормить:" || got["card_template"] != "Карта:" {
		t.Fatalf("each template keeps its own: %v", got)
	}
	if !strings.Contains(strings.Join(a.auditActions(), ","), "recommendations_template_update") {
		t.Fatalf("audit: %v", a.auditActions())
	}

	_, data := a.upload(token, "a.wav", "audio")
	var created struct {
		ID string `json:"id"`
	}
	_ = json.Unmarshal(data, &created)
	a.waitDone(token, created.ID)
	base := "/v1/appointments/" + created.ID
	path := base + "/recommendations-text"

	code, got = a.jsonDo(http.MethodPost, path, token, nil)
	if code != http.StatusOK || got["status"] != "ready" || !strings.HasPrefix(got["text"].(string), "Памятка:\n") || !strings.Contains(got["text"].(string), "Муся") {
		t.Fatalf("by template: %d %v", code, got)
	}
	calls := layout.calls.Load()
	a.jsonDo(http.MethodPost, path, token, nil)
	if layout.calls.Load() != calls {
		t.Fatalf("not kept: %d -> %d calls", calls, layout.calls.Load())
	}

	// The recommendations are laid out from the fields, not from a hand-written final card.
	edit := `{"sections":[],"text":"ВРАЧ ПЕРЕПИСАЛ КАРТУ","text_edited":true,"recommendations_text":"Свои рекомендации\n","recommendations_edited":true}`
	resp, saved := a.do(http.MethodPut, base+"/card", token, strings.NewReader(edit), nil)
	if resp.StatusCode != http.StatusOK || !strings.Contains(string(saved), `"recommendations_text":"Свои рекомендации"`) || !strings.Contains(string(saved), `"recommendations_edited":true`) {
		t.Fatalf("save edited recommendations: %d %s", resp.StatusCode, saved)
	}
	_, detail := a.do(http.MethodGet, base, token, nil, nil)
	if !strings.Contains(string(detail), `"recommendations_text":"Свои рекомендации"`) {
		t.Fatalf("the edit must stick: %s", detail)
	}
	_, got = a.jsonDo(http.MethodPost, path, token, nil)
	if strings.Contains(got["text"].(string), "ВРАЧ ПЕРЕПИСАЛ") || !strings.Contains(got["text"].(string), "Муся") {
		t.Fatalf("laid out from the fields: %v", got)
	}

	// Without a template: our own card, and the model is not asked.
	a.jsonDo(http.MethodPut, "/v1/settings/recommendations-template", token, map[string]string{"template": ""})
	calls = layout.calls.Load()
	code, got = a.jsonDo(http.MethodPost, path, token, nil)
	if code != http.StatusOK || got["status"] != "no_template" || !strings.Contains(got["text"].(string), "Муся") || layout.calls.Load() != calls {
		t.Fatalf("no template: %d %v", code, got)
	}
	// An edit sent without the recommendations drops them back to the fields.
	resp, saved = a.do(http.MethodPut, base+"/card", token, strings.NewReader(`{"sections":[]}`), nil)
	if resp.StatusCode != http.StatusOK || strings.Contains(string(saved), "recommendations_text") {
		t.Fatalf("reset: %d %s", resp.StatusCode, saved)
	}
}
