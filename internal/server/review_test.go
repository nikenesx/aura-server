package server

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/nikenesx/aura-server/internal/review"
)

// fakeReviews answers every review with the rules' findings and one diagnosis.
type fakeReviews struct{}

func (fakeReviews) Make(_ context.Context, _ review.Input, rules []review.Item, _ func(float64)) (review.Output, error) {
	items := slices.Clone(rules)
	items = append(items, review.Item{Category: review.CategoryDiagnosis, Severity: review.SeverityInfo, Origin: review.OriginLLM,
		Title: "Панкреатит", Detail: "Рвота.", Sources: []int{1}, NextSteps: []string{"липаза"}})
	for i := range items {
		items[i].ID = fmt.Sprintf("r%d", i+1)
		if items[i].Sources == nil {
			items[i].Sources = []int{}
		}
	}
	return review.Output{Items: items, Mode: review.ModeFull}, nil
}

// finishedAppointment uploads a recording and waits for its card.
func (a *api) finishedAppointment(token string) string {
	a.t.Helper()
	resp, data := a.upload(token, "visit.m4a", "RIFF-audio-bytes")
	if resp.StatusCode != http.StatusAccepted {
		a.t.Fatalf("upload: %d %s", resp.StatusCode, data)
	}
	var created struct {
		ID string `json:"id"`
	}
	_ = json.Unmarshal(data, &created)
	a.waitDone(token, created.ID)
	return created.ID
}

func (a *api) waitReview(token, id string) map[string]any {
	a.t.Helper()
	deadline := time.Now().Add(3 * time.Second)
	for {
		status, got := a.jsonDo(http.MethodGet, "/v1/appointments/"+id+"/review", token, nil)
		if status == http.StatusOK && (got["status"] == "done" || got["status"] == "failed") {
			return got
		}
		if time.Now().After(deadline) {
			a.t.Fatalf("review not finished: %d %v", status, got)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func TestReviewFlow(t *testing.T) {
	a := newAPI(t, 1<<20)
	token, _ := a.login("admin", testPassword)
	id := a.finishedAppointment(token)
	base := "/v1/appointments/" + id

	// Nothing is asked for yet.
	if status, body := a.jsonDo(http.MethodGet, base+"/review", token, nil); status != http.StatusNotFound || body["code"] != "no_review" {
		t.Fatalf("review before asking: %d %v", status, body)
	}
	if _, detail := a.jsonDo(http.MethodGet, base, token, nil); detail["review"] != nil {
		t.Fatalf("detail shows a review that was never asked for: %v", detail["review"])
	}

	status, queued := a.jsonDo(http.MethodPost, base+"/review", token, nil)
	if status != http.StatusAccepted || queued["id"] == "" || queued["disclaimer"] == "" {
		t.Fatalf("request: %d %v", status, queued)
	}
	got := a.waitReview(token, id)
	if got["status"] != "done" || got["mode"] != "full" || got["stale"] != false || got["prompt_version"] != review.PromptVersion {
		t.Fatalf("review: %v", got)
	}
	items := got["items"].([]any)
	if len(items) < 2 {
		t.Fatalf("items: %v", items)
	}
	last := items[len(items)-1].(map[string]any)
	if last["title"] != "Панкреатит" || last["id"] == "" {
		t.Fatalf("last item: %v", last)
	}

	// The appointment carries a marker for the review.
	_, detail := a.jsonDo(http.MethodGet, base, token, nil)
	badge, _ := detail["review"].(map[string]any)
	if badge["id"] != got["id"] || badge["status"] != "done" || badge["stale"] != false || badge["counts"] == nil {
		t.Fatalf("badge: %v", detail["review"])
	}

	// Editing the card makes the review stale.
	edit := `{"sections":[{"fields":[{"key":"weight","value":"4 кг","sources":[1]}]}]}`
	if resp, data := a.do(http.MethodPut, base+"/card", token, strings.NewReader(edit), nil); resp.StatusCode != http.StatusOK {
		t.Fatalf("edit: %d %s", resp.StatusCode, data)
	}
	if got = a.waitReview(token, id); got["stale"] != true {
		t.Errorf("review after an edit: stale = %v", got["stale"])
	}
	_, detail = a.jsonDo(http.MethodGet, base, token, nil)
	if detail["review"].(map[string]any)["stale"] != true {
		t.Errorf("badge after an edit: %v", detail["review"])
	}

	// Asking again makes a new review, now of the edited card.
	if status, _ := a.jsonDo(http.MethodPost, base+"/review", token, nil); status != http.StatusAccepted {
		t.Fatalf("second request: %d", status)
	}
	if got = a.waitReview(token, id); got["stale"] != false {
		t.Errorf("a fresh review of the edited card is stale: %v", got)
	}

	want := []string{"card_review_request"}
	actions := a.auditActions()
	for _, w := range want {
		if !slices.Contains(actions, w) {
			t.Errorf("audit log %v lacks %s", actions, w)
		}
	}
}

func TestReviewNeedsAFinishedCard(t *testing.T) {
	a := newAPI(t, 1<<20)
	token, _ := a.login("admin", testPassword)
	// A recording still being uploaded has no card.
	started := a.startUpload(token)
	if status, body := a.jsonDo(http.MethodPost, "/v1/appointments/"+started.id+"/review", token, nil); status != http.StatusConflict || body["code"] != "card_not_ready" {
		t.Errorf("review of an appointment with no card: %d %v", status, body)
	}
}

func TestReviewsBelongToTheirDoctor(t *testing.T) {
	a := newAPI(t, 1<<20)
	admin, _ := a.login("admin", testPassword)
	id := a.finishedAppointment(admin)
	a.jsonDo(http.MethodPost, "/v1/appointments/"+id+"/review", admin, nil)
	a.waitReview(admin, id)

	a.addDoctor("vet2", "pw")
	other, _ := a.login("vet2", "pw")
	base := "/v1/appointments/" + id
	for _, tc := range []struct{ method, path string }{
		{http.MethodPost, base + "/review"},
		{http.MethodGet, base + "/review"},
	} {
		if resp, _ := a.do(tc.method, tc.path, other, nil, nil); resp.StatusCode != http.StatusNotFound {
			t.Errorf("%s %s by another doctor: %d", tc.method, tc.path, resp.StatusCode)
		}
	}
	if resp, _ := a.do(http.MethodGet, base+"/review", "", nil, nil); resp.StatusCode != http.StatusUnauthorized {
		t.Errorf("review without a token: %d", resp.StatusCode)
	}
}

func TestReviewsCanBeLimitedToAPilot(t *testing.T) {
	a := newAPI(t, 1<<20)
	token, _ := a.login("admin", testPassword)
	id := a.finishedAppointment(token)
	a.handler.ReviewClinics = map[string]bool{"00000000-0000-0000-0000-000000000000": true}
	if status, body := a.jsonDo(http.MethodPost, "/v1/appointments/"+id+"/review", token, nil); status != http.StatusServiceUnavailable || body["code"] != "reviews_disabled" {
		t.Errorf("a clinic outside the pilot got a review: %d %v", status, body)
	}
	a.handler.ReviewClinics = map[string]bool{a.clinicID: true}
	if status, _ := a.jsonDo(http.MethodPost, "/v1/appointments/"+id+"/review", token, nil); status != http.StatusAccepted {
		t.Errorf("a clinic in the pilot was refused: %d", status)
	}
}
