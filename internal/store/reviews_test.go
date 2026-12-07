package store_test

import (
	"encoding/json"
	"errors"
	"testing"
	"time"

	"github.com/nikenesx/aura-server/internal/store"
	"github.com/nikenesx/aura-server/internal/store/storetest"
)

func newReview(t *testing.T, e *storetest.Env, u store.User, appointmentID string) store.Review {
	t.Helper()
	rv, created, err := e.DB.CreateReview(ctx, store.NewReview{
		AppointmentID: appointmentID, ClinicID: u.ClinicID, UserID: u.ID, CardHash: "h1", PromptVersion: "review_v1", Model: "t-lite",
	})
	if err != nil || !created {
		t.Fatalf("create review: created %v, err %v", created, err)
	}
	return rv
}

func TestReviewLifecycle(t *testing.T) {
	e := storetest.New(t)
	u := e.AddUser(t, "vet1")
	appt := addAppointment(t, e, u, "a.m4a", time.Now())

	if _, err := e.DB.LatestReview(ctx, appt); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("latest review of an appointment with none: %v", err)
	}
	if _, err := e.DB.NextReview(ctx); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("next review with an empty queue: %v", err)
	}

	rv := newReview(t, e, u, appt)
	if rv.Status != store.ReviewQueued || rv.CardHash != "h1" || rv.PromptVersion != "review_v1" || rv.Mode != store.ReviewModeFull || rv.Result != nil {
		t.Fatalf("new review: %+v", rv)
	}

	// Asking again while it is active hands back the same review.
	again, created, err := e.DB.CreateReview(ctx, store.NewReview{
		AppointmentID: appt, ClinicID: u.ClinicID, UserID: u.ID, CardHash: "h2", PromptVersion: "review_v1", Model: "t-lite",
	})
	if err != nil || created || again.ID != rv.ID || again.CardHash != "h1" {
		t.Fatalf("second request: %+v created %v err %v", again, created, err)
	}

	taken, err := e.DB.NextReview(ctx)
	if err != nil || taken.ID != rv.ID || taken.Status != store.ReviewRunning || taken.StartedAt == nil {
		t.Fatalf("next review: %+v err %v", taken, err)
	}
	if _, err := e.DB.NextReview(ctx); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("a running review was handed out twice: %v", err)
	}

	// Progress only moves forward.
	for _, p := range []int{40, 20} {
		if err := e.DB.ReviewProgress(ctx, rv.ID, p); err != nil {
			t.Fatal(err)
		}
	}
	if got, _ := e.DB.LatestReview(ctx, appt); got.Progress != 40 {
		t.Errorf("progress = %d, want 40", got.Progress)
	}

	// An unavailable LLM puts it back; a restart does the same for a running one.
	if err := e.DB.RequeueReview(ctx, rv.ID); err != nil {
		t.Fatal(err)
	}
	if got, _ := e.DB.LatestReview(ctx, appt); got.Status != store.ReviewQueued || got.Progress != 0 {
		t.Errorf("requeued: %+v", got)
	}
	if _, err := e.DB.NextReview(ctx); err != nil {
		t.Fatal(err)
	}
	if n, err := e.DB.ResetInterruptedReviews(ctx); err != nil || n != 1 {
		t.Fatalf("reset: %d %v", n, err)
	}

	if _, err := e.DB.NextReview(ctx); err != nil {
		t.Fatal(err)
	}
	result := json.RawMessage(`{"items":[{"id":"r1","category":"diagnosis","origin":"llm","title":"x"}]}`)
	if err := e.DB.FinishReview(ctx, rv.ID, "h2", store.ReviewModeRulesOnly, result, "ИИ недоступен"); err != nil {
		t.Fatal(err)
	}
	done, _ := e.DB.LatestReview(ctx, appt)
	if done.Status != store.ReviewDone || done.Progress != 100 || done.CardHash != "h2" || done.Mode != store.ReviewModeRulesOnly ||
		done.Error != "ИИ недоступен" || done.FinishedAt == nil {
		t.Fatalf("finished: %+v", done)
	}
	sameJSON(t, done.Result, string(result))

	// A finished review no longer blocks a new one, and the newest is the latest.
	next := newReview(t, e, u, appt)
	if latest, _ := e.DB.LatestReview(ctx, appt); latest.ID != next.ID {
		t.Errorf("latest review is %s, want the newest %s", latest.ID, next.ID)
	}
	if err := e.DB.FailReview(ctx, next.ID, "no"); err != nil {
		t.Fatal(err)
	}
	if got, _ := e.DB.LatestReview(ctx, appt); got.Status != store.ReviewFailed || got.Error != "no" {
		t.Errorf("failed: %+v", got)
	}
}
