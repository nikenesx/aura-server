package jobs

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sync/atomic"
	"testing"
	"time"

	"github.com/nikenesx/aura-server/internal/card"
	"github.com/nikenesx/aura-server/internal/llm"
	"github.com/nikenesx/aura-server/internal/review"
	"github.com/nikenesx/aura-server/internal/store"
)

// fakeReviewer answers a review with the rules' findings and one of its own.
type fakeReviewer struct {
	// unavailable is how many calls fail with llm.ErrUnavailable first; err,
	// when set, fails every call after that.
	unavailable int32
	err         error
	calls       atomic.Int32
	input       atomic.Value
}

func (f *fakeReviewer) Make(_ context.Context, in review.Input, rules []review.Item, onProgress func(float64)) (review.Output, error) {
	n := f.calls.Add(1)
	f.input.Store(in)
	if n <= f.unavailable {
		return review.Output{}, fmt.Errorf("connect: %w", llm.ErrUnavailable)
	}
	if f.err != nil {
		return review.Output{}, f.err
	}
	if onProgress != nil {
		onProgress(0.5)
	}
	items := append([]review.Item{}, rules...)
	items = append(items, review.Item{Category: review.CategoryDiagnosis, Severity: review.SeverityInfo, Origin: review.OriginLLM,
		Title: "Панкреатит", Detail: "Рвота.", Sources: []int{1}})
	for i := range items {
		items[i].ID = fmt.Sprintf("r%d", i+1)
		if items[i].Sources == nil {
			items[i].Sources = []int{}
		}
	}
	return review.Output{Items: items, Mode: review.ModeFull}, nil
}

const (
	// A card with only a complaint: the rules have plenty to say about it.
	sparseCard = `{"template":"vet_appointment_v1","roles":{},"sections":[{"fields":[{"key":"complaints","value":"рвота","sources":[1]}]}]}`
	// A card with nothing the rules can find fault with.
	fullCard = `{"template":"vet_appointment_v1","roles":{},"sections":[{"fields":[
		{"key":"weight","value":"4 кг","sources":[0]},{"key":"age","value":"5 лет","sources":[0]},
		{"key":"temperature","value":"38","sources":[0]},{"key":"complaints","value":"рвота","sources":[1]}]},
		{"fields":[{"key":"diagnosis","value":"гастрит","sources":[1]}]}]}`
)

// addFinished stores an appointment with a transcript and a finished card.
func (e env) addFinished(t *testing.T, cardJSON string) store.Appointment {
	t.Helper()
	id := e.addRecording(t)
	ctx := context.Background()
	transcript := `{"text":"a b","phrases":[{"text":"Здравствуйте","speaker":"speaker_0"},{"text":"Рвота второй день","speaker":"speaker_1"}]}`
	if err := e.db.SaveTranscript(ctx, id, json.RawMessage(transcript), nil, 5); err != nil {
		t.Fatal(err)
	}
	if err := e.db.SaveRoles(ctx, id, json.RawMessage(`{"speaker_0":"doctor","speaker_1":"owner"}`)); err != nil {
		t.Fatal(err)
	}
	if err := e.db.FinishCard(ctx, id, json.RawMessage(cardJSON)); err != nil {
		t.Fatal(err)
	}
	a, err := e.db.Appointment(ctx, id, "")
	if err != nil {
		t.Fatal(err)
	}
	return a
}

func (e env) requestReview(t *testing.T, a store.Appointment) store.Review {
	t.Helper()
	rv, created, err := e.db.CreateReview(context.Background(), store.NewReview{
		AppointmentID: a.ID, ClinicID: e.clinicID, UserID: e.user.ID,
		CardHash: review.CardHash(a.Card), PromptVersion: review.PromptVersion, Model: "t-lite",
	})
	if err != nil || !created {
		t.Fatalf("create review: created %v, err %v", created, err)
	}
	return rv
}

func newReviewWorker(e env, r ReviewMaker) *Worker {
	w := newTestWorker(e, &fakeRunner{})
	w.EnableReviews(e.db, r)
	return w
}

func startWorker(t *testing.T, w *Worker) {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(func() { cancel(); w.Wait() })
	if err := w.Start(ctx); err != nil {
		t.Fatal(err)
	}
}

func waitReview(t *testing.T, db *store.DB, appointmentID string, check func(store.Review) bool) store.Review {
	t.Helper()
	deadline := time.Now().Add(3 * time.Second)
	for {
		rv, err := db.LatestReview(context.Background(), appointmentID)
		if err == nil && check(rv) {
			return rv
		}
		if time.Now().After(deadline) {
			t.Fatalf("review stuck: %+v (err %v)", rv, err)
		}
		time.Sleep(5 * time.Millisecond)
	}
}

func finished(rv store.Review) bool {
	return rv.Status == store.ReviewDone || rv.Status == store.ReviewFailed
}

func resultItems(t *testing.T, rv store.Review) []review.Item {
	t.Helper()
	var res review.Result
	if err := json.Unmarshal(rv.Result, &res); err != nil {
		t.Fatalf("result %s: %v", rv.Result, err)
	}
	return res.Items
}

func TestReviewIsMadeFromTheCardAndTheTranscript(t *testing.T) {
	e := newEnv(t)
	a := e.addFinished(t, sparseCard)
	e.requestReview(t, a)
	rev := &fakeReviewer{}
	startWorker(t, newReviewWorker(e, rev))

	rv := waitReview(t, e.db, a.ID, finished)
	if rv.Status != store.ReviewDone || rv.Mode != review.ModeFull || rv.Error != "" || rv.Progress != 100 {
		t.Fatalf("review: %+v", rv)
	}
	if rv.CardHash != review.CardHash(a.Card) {
		t.Error("the review does not say which card it looked at")
	}
	items := resultItems(t, rv)
	if len(items) < 2 || items[len(items)-1].Title != "Панкреатит" {
		t.Errorf("items = %+v (the card's gaps and the model's finding were expected)", items)
	}
	in := rev.input.Load().(review.Input)
	if len(in.Lines) != 2 || in.Lines[1].Text != "Рвота второй день" || in.Roles["speaker_0"] != card.RoleDoctor || in.Card == nil {
		t.Errorf("the reviewer was given %+v", in)
	}
}

func TestReviewReadsTheCardAsItIsNowNotWhenAsked(t *testing.T) {
	e := newEnv(t)
	a := e.addFinished(t, sparseCard)
	e.requestReview(t, a)
	// The doctor fills the card in before the worker gets to the review.
	if err := e.db.SaveCardEdit(context.Background(), a.ID, e.user.ID, json.RawMessage(fullCard), "127.0.0.1"); err != nil {
		t.Fatal(err)
	}
	startWorker(t, newReviewWorker(e, &fakeReviewer{}))

	rv := waitReview(t, e.db, a.ID, finished)
	now, _ := e.db.Appointment(context.Background(), a.ID, "")
	if rv.CardHash != review.CardHash(now.Card) || rv.CardHash == review.CardHash(a.Card) {
		t.Errorf("the review is stamped with the card it was asked for, not the one it read")
	}
}

func TestUnavailableLLMKeepsTheReviewQueued(t *testing.T) {
	e := newEnv(t)
	a := e.addFinished(t, sparseCard)
	e.requestReview(t, a)
	rev := &fakeReviewer{unavailable: 3}
	startWorker(t, newReviewWorker(e, rev))

	rv := waitReview(t, e.db, a.ID, finished)
	if rv.Status != store.ReviewDone || rv.Mode != review.ModeFull || rev.calls.Load() != 4 {
		t.Errorf("review %+v after %d calls: it should wait for the LLM and then be made in full", rv, rev.calls.Load())
	}
}

func TestReviewFallsBackToTheRulesWhenTheLLMStaysDown(t *testing.T) {
	e := newEnv(t)
	a := e.addFinished(t, sparseCard)
	e.requestReview(t, a)
	w := newReviewWorker(e, &fakeReviewer{unavailable: 1 << 30})
	w.SetReviewWaitMax(time.Millisecond)
	startWorker(t, w)

	rv := waitReview(t, e.db, a.ID, finished)
	if rv.Status != store.ReviewDone || rv.Mode != review.ModeRulesOnly || rv.Error == "" {
		t.Fatalf("review: %+v", rv)
	}
	for _, it := range resultItems(t, rv) {
		if it.Origin != review.OriginRule {
			t.Errorf("a model finding in a review made without the model: %+v", it)
		}
	}
}

func TestAnyOtherModelErrorAlsoFallsBackToTheRules(t *testing.T) {
	e := newEnv(t)
	a := e.addFinished(t, sparseCard)
	e.requestReview(t, a)
	rev := &fakeReviewer{err: errors.New("reply is not JSON")}
	startWorker(t, newReviewWorker(e, rev))

	rv := waitReview(t, e.db, a.ID, finished)
	if rv.Status != store.ReviewDone || rv.Mode != review.ModeRulesOnly || rev.calls.Load() != 1 {
		t.Errorf("review %+v after %d calls: a broken reply is not worth a retry", rv, rev.calls.Load())
	}
}

func TestReviewFailsWhenThereIsNothingToShow(t *testing.T) {
	e := newEnv(t)
	a := e.addFinished(t, fullCard)
	e.requestReview(t, a)
	w := newReviewWorker(e, &fakeReviewer{unavailable: 1 << 30})
	w.SetReviewWaitMax(time.Millisecond)
	startWorker(t, w)

	rv := waitReview(t, e.db, a.ID, finished)
	if rv.Status != store.ReviewFailed || rv.Error == "" {
		t.Errorf("review: %+v", rv)
	}
}

func TestRestartResumesAnInterruptedReview(t *testing.T) {
	e := newEnv(t)
	a := e.addFinished(t, sparseCard)
	e.requestReview(t, a)
	// A previous process took the review and died with it.
	if _, err := e.db.NextReview(context.Background()); err != nil {
		t.Fatal(err)
	}
	startWorker(t, newReviewWorker(e, &fakeReviewer{}))

	if rv := waitReview(t, e.db, a.ID, finished); rv.Status != store.ReviewDone {
		t.Errorf("review: %+v", rv)
	}
}

func TestReviewsAreOffUnlessEnabled(t *testing.T) {
	e := newEnv(t)
	w := newTestWorker(e, &fakeRunner{})
	if w.ReviewsEnabled() {
		t.Error("a worker with no reviewer claims to review")
	}
	w.EnableReviews(e.db, &fakeReviewer{})
	if !w.ReviewsEnabled() {
		t.Error("a worker with a reviewer does not")
	}
}

func TestOneActiveReviewPerAppointment(t *testing.T) {
	e := newEnv(t)
	a := e.addFinished(t, sparseCard)
	first := e.requestReview(t, a)
	again, created, err := e.db.CreateReview(context.Background(), store.NewReview{
		AppointmentID: a.ID, ClinicID: e.clinicID, UserID: e.user.ID, CardHash: "x", PromptVersion: "v", Model: "m",
	})
	if err != nil || created || again.ID != first.ID {
		t.Errorf("second request: %+v created %v err %v", again, created, err)
	}
}
