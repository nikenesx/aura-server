package jobs

import (
	"context"
	"encoding/json"
	"errors"
	"sync/atomic"
	"testing"
	"time"

	"github.com/nikenesx/aura-server/internal/card"
	"github.com/nikenesx/aura-server/internal/review"
	"github.com/nikenesx/aura-server/internal/store"
)

// fakePatients gives every appointment with a patient the same history.
type fakePatients struct {
	history *card.History
	err     error
	asked   atomic.Int32
	adopted atomic.Value // string: the card the patient was made from
	adoptID atomic.Value // string: the appointment
}

func (f *fakePatients) HistoryForCard(context.Context, store.Appointment) (*card.History, error) {
	f.asked.Add(1)
	return f.history, f.err
}

func (f *fakePatients) Adopt(_ context.Context, a store.Appointment, cardJSON json.RawMessage) (store.Patient, error) {
	f.adopted.Store(string(cardJSON))
	f.adoptID.Store(a.ID)
	return store.Patient{}, nil
}

// oneVisit is a visit three weeks ago: its weight still counts as known.
func oneVisit() *card.History {
	return &card.History{Items: []card.HistoryItem{{
		Source: card.HistoryAura, At: time.Now().UTC().AddDate(0, 0, -21).Truncate(24 * time.Hour), Diagnosis: "гастрит", Weight: "4,2 кг",
	}}}
}

// addForPatient queues a recording that belongs to a new patient.
func (e env) addForPatient(t *testing.T, historyOff bool) (store.Appointment, store.Patient) {
	t.Helper()
	ctx := context.Background()
	p, err := e.db.CreatePatient(ctx, store.Patient{ClinicID: e.clinicID, Name: "Муся"})
	if err != nil {
		t.Fatal(err)
	}
	id := store.NewID()
	err = e.db.CreateAppointment(ctx, store.Appointment{
		ID: id, ClinicID: e.clinicID, UserID: e.user.ID, CreatedAt: time.Now(), Filename: id + ".wav", AudioKey: id + ".wav",
		AudioBytes: 9, PatientID: &p.ID, HistoryOff: historyOff, Patient: json.RawMessage(`{"name":"Муся"}`),
	})
	if err != nil {
		t.Fatal(err)
	}
	a, err := e.db.Appointment(ctx, id, "")
	if err != nil {
		t.Fatal(err)
	}
	return a, p
}

func runCard(t *testing.T, e env, cards *fakeCards, pat Patients, id string) store.Appointment {
	t.Helper()
	w := newTestWorker(e, &fakeRunner{})
	w.EnableCards(cards)
	w.EnablePatients(pat)
	startWorker(t, w)
	return waitFor(t, e.db, id, func(a store.Appointment) bool { return a.Status == store.StatusDone })
}

func TestCardGetsTheHistoryOfItsPatient(t *testing.T) {
	e := newEnv(t)
	a, _ := e.addForPatient(t, false)
	cards, pat := &fakeCards{}, &fakePatients{history: oneVisit()}
	runCard(t, e, cards, pat, a.ID)

	p, _ := cards.patient.Load().(*card.Patient)
	if p == nil || p.History == nil || len(p.History.Items) != 1 || p.History.Items[0].Diagnosis != "гастрит" || p.Name != "Муся" {
		t.Fatalf("the generator got %+v", p)
	}
	if pat.adopted.Load() != nil {
		t.Error("an appointment that has a patient adopts nobody")
	}
}

func TestCardGoesAheadWhenTheHistoryCannotBeGathered(t *testing.T) {
	e := newEnv(t)
	a, _ := e.addForPatient(t, false)
	cards := &fakeCards{}
	runCard(t, e, cards, &fakePatients{err: errors.New("boom")}, a.ID)
	if p, _ := cards.patient.Load().(*card.Patient); p == nil || p.History != nil || p.Name != "Муся" {
		t.Fatalf("the card is made without the history: %+v", p)
	}
}

func TestSwitchedOffHistoryIsNotUsed(t *testing.T) {
	e := newEnv(t)
	a, _ := e.addForPatient(t, true)
	// A snapshot left from before the doctor switched it off must not leak in either.
	if err := e.db.SaveHistory(context.Background(), a.ID, json.RawMessage(`{"items":[{"source":"aura","at":"2026-11-20T00:00:00Z","diagnosis":"старое"}]}`)); err != nil {
		t.Fatal(err)
	}
	cards := &fakeCards{}
	// The real Patients returns nothing when the history is off; the worker must not rely on stored history either.
	runCard(t, e, cards, &fakePatients{}, a.ID)
	if p, _ := cards.patient.Load().(*card.Patient); p == nil || p.History != nil {
		t.Fatalf("history was used although it is off: %+v", p)
	}
}

func TestPatientWhoseHistoryIsEmptyDropsTheStoredOne(t *testing.T) {
	e := newEnv(t)
	a, _ := e.addForPatient(t, false)
	if err := e.db.SaveHistory(context.Background(), a.ID, json.RawMessage(`{"items":[{"source":"aura","at":"2026-11-20T00:00:00Z","diagnosis":"старое"}]}`)); err != nil {
		t.Fatal(err)
	}
	cards := &fakeCards{}
	runCard(t, e, cards, &fakePatients{}, a.ID)
	if p, _ := cards.patient.Load().(*card.Patient); p == nil || p.History != nil {
		t.Fatalf("the fresh, empty history wins over the stored one: %+v", p)
	}
}

func TestACardWithNoPatientAdoptsOne(t *testing.T) {
	e := newEnv(t)
	id := e.addRecording(t)
	pat := &fakePatients{}
	runCard(t, e, &fakeCards{}, pat, id)
	if pat.adoptID.Load() != id || pat.adopted.Load() == nil {
		t.Fatalf("the card's patient was not registered: %v", pat.adoptID.Load())
	}
	if pat.asked.Load() != 0 {
		t.Error("there is no patient to gather a history for")
	}
}

func TestReviewSeesTheHistoryTheCardWasMadeWith(t *testing.T) {
	e := newEnv(t)
	a, _ := e.addForPatient(t, false)
	ctx := context.Background()
	if err := e.db.SaveTranscript(ctx, a.ID, json.RawMessage(`{"text":"a","phrases":[{"text":"Здравствуйте","speaker":"speaker_0"}]}`), nil, 5); err != nil {
		t.Fatal(err)
	}
	history, _ := json.Marshal(oneVisit())
	if err := e.db.SaveHistory(ctx, a.ID, history); err != nil {
		t.Fatal(err)
	}
	if err := e.db.FinishCard(ctx, a.ID, json.RawMessage(sparseCard)); err != nil {
		t.Fatal(err)
	}
	a, _ = e.db.Appointment(ctx, a.ID, "")
	e.requestReview(t, a)
	rev := &fakeReviewer{}
	startWorker(t, newReviewWorker(e, rev))
	rv := waitReview(t, e.db, a.ID, finished)

	in := rev.input.Load().(review.Input)
	if in.Patient == nil || in.Patient.History == nil || in.Patient.History.Items[0].Weight != "4,2 кг" {
		t.Fatalf("the reviewer was given %+v", in.Patient)
	}
	// The weight is known from last month's visit, so the rules do not ask for it.
	for _, it := range resultItems(t, rv) {
		if it.CardField == "weight" {
			t.Errorf("the weight is on record: %+v", it)
		}
	}
}

func TestReviewWithHistorySwitchedOffGetsNone(t *testing.T) {
	e := newEnv(t)
	a, _ := e.addForPatient(t, true)
	ctx := context.Background()
	history, _ := json.Marshal(oneVisit())
	if err := e.db.SaveHistory(ctx, a.ID, history); err != nil {
		t.Fatal(err)
	}
	if err := e.db.SaveTranscript(ctx, a.ID, json.RawMessage(`{"text":"a","phrases":[{"text":"Здравствуйте","speaker":"speaker_0"}]}`), nil, 5); err != nil {
		t.Fatal(err)
	}
	if err := e.db.FinishCard(ctx, a.ID, json.RawMessage(sparseCard)); err != nil {
		t.Fatal(err)
	}
	a, _ = e.db.Appointment(ctx, a.ID, "")
	e.requestReview(t, a)
	rev := &fakeReviewer{}
	startWorker(t, newReviewWorker(e, rev))
	rv := waitReview(t, e.db, a.ID, finished)

	if in := rev.input.Load().(review.Input); in.Patient != nil && in.Patient.History != nil {
		t.Fatalf("the reviewer got history although it is off: %+v", in.Patient.History)
	}
	found := false
	for _, it := range resultItems(t, rv) {
		found = found || it.CardField == "weight"
	}
	if !found {
		t.Error("without the history the missing weight is reported")
	}
}
