package jobs

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/nikenesx/aura-server/internal/audio"
	"github.com/nikenesx/aura-server/internal/card"
	"github.com/nikenesx/aura-server/internal/llm"
	"github.com/nikenesx/aura-server/internal/store"
	"github.com/nikenesx/aura-server/internal/store/storetest"
)

func TestMain(m *testing.M) { os.Exit(storetest.Run(m)) }

type fakeRunner struct {
	busy  int32
	err   error
	calls atomic.Int32
	body  atomic.Value
}

func (f *fakeRunner) Transcribe(_ context.Context, _, audioURL string) (Result, error) {
	n := f.calls.Add(1)
	f.body.Store(audioURL)
	if n <= f.busy {
		return Result{}, ErrBusy
	}
	if f.err != nil {
		return Result{}, f.err
	}
	return Result{
		Text:     "a b",
		Phrases:  []Phrase{{Text: "a", Speaker: "speaker_0"}, {Text: "b", Speaker: "speaker_1"}},
		Duration: 61.5,
		Waveform: []float32{0.1, 0.9},
	}, nil
}

type fakeCards struct {
	err      error
	rolesErr error
	lines    atomic.Value
	roles    atomic.Value
	// progress, if set, is reported while the card is made.
	progress []float64
	patient  atomic.Value
}

func (f *fakeCards) Roles(_ context.Context, lines []card.Line) (map[string]string, error) {
	if f.rolesErr != nil {
		return nil, f.rolesErr
	}
	return map[string]string{"speaker_0": card.RoleDoctor, "speaker_1": card.RoleOwner}, nil
}

func (f *fakeCards) Make(_ context.Context, lines []card.Line, roles map[string]string, patient *card.Patient, onProgress func(float64)) (*card.Card, error) {
	f.lines.Store(lines)
	f.roles.Store(roles)
	f.patient.Store(patient)
	for _, p := range f.progress {
		onProgress(p)
	}
	if f.err != nil {
		return nil, f.err
	}
	return &card.Card{Template: "vet_appointment_v1", Text: "ok"}, nil
}

type env struct {
	db       *store.DB
	rec      *audio.Memory
	user     store.User
	clinicID string
}

func newEnv(t *testing.T) env {
	t.Helper()
	e := storetest.New(t)
	return env{db: e.DB, rec: audio.NewMemory(), user: e.AddUser(t, "vet1"), clinicID: e.Clinic.ID}
}

// addRecording queues a recording and returns the appointment's id.
func (e env) addRecording(t *testing.T) string {
	t.Helper()
	id := store.NewID()
	err := e.db.CreateAppointment(context.Background(), store.Appointment{
		ID: id, ClinicID: e.clinicID, UserID: e.user.ID, CreatedAt: time.Now(), Filename: id + ".wav", AudioKey: id + ".wav", AudioBytes: 9,
	})
	if err != nil {
		t.Fatal(err)
	}
	return id
}

func newTestWorker(e env, runner Runner) *Worker {
	w := NewWorker(e.db, e.rec, runner)
	w.busyMinDelay, w.busyMaxDelay = time.Millisecond, 2*time.Millisecond
	w.idlePoll, w.errorPause, w.progressEvery = 10*time.Millisecond, 10*time.Millisecond, 5*time.Millisecond
	w.lockRetry, w.lockCheck = 20*time.Millisecond, 20*time.Millisecond
	return w
}

// waitFor polls the appointment until check passes.
func waitFor(t *testing.T, db *store.DB, id string, check func(store.Appointment) bool) store.Appointment {
	t.Helper()
	deadline := time.Now().Add(3 * time.Second)
	for {
		a, err := db.Appointment(context.Background(), id, "")
		if err == nil && check(a) {
			return a
		}
		if time.Now().After(deadline) {
			t.Fatalf("appointment %s stuck: %+v (err %v)", id, a, err)
		}
		time.Sleep(5 * time.Millisecond)
	}
}

func TestPipelineMakesTranscriptThenCard(t *testing.T) {
	e := newEnv(t)
	id := e.addRecording(t)
	runner, cards := &fakeRunner{}, &fakeCards{}
	w := newTestWorker(e, runner)
	w.EnableCards(cards)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	if err := w.Start(ctx); err != nil {
		t.Fatal(err)
	}

	a := waitFor(t, e.db, id, func(a store.Appointment) bool { return a.Status == store.StatusDone })
	if runner.body.Load() != "https://s3.test/"+id+".wav?signature=x" {
		t.Fatalf("runner got %q", runner.body.Load())
	}
	var tr Result
	if err := json.Unmarshal(a.Transcript, &tr); err != nil || len(tr.Phrases) != 2 || tr.Waveform != nil {
		t.Fatalf("transcript should hold phrases only: %v %s", err, a.Transcript)
	}
	if a.DurationSec != 61.5 || !sameJSON(a.Waveform, `[0.1,0.9]`) || a.Progress != 100 || a.Card == nil || a.CardError != "" {
		t.Fatalf("done: %+v", a)
	}
	if lines := cards.lines.Load().([]card.Line); len(lines) != 2 || lines[1].Speaker != "speaker_1" {
		t.Fatalf("card lines: %+v", lines)
	}
	if !sameJSON(a.Roles, `{"speaker_0":"doctor","speaker_1":"owner"}`) {
		t.Fatalf("roles not stored: %s", a.Roles)
	}
	if roles := cards.roles.Load().(map[string]string); roles["speaker_0"] != card.RoleDoctor {
		t.Fatalf("the card must get the roles: %v", roles)
	}
}

func TestNewWorkWakesTheWorker(t *testing.T) {
	e := newEnv(t)
	w := newTestWorker(e, &fakeRunner{})
	w.idlePoll = time.Hour // only Notify can start it
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	_ = w.Start(ctx)
	time.Sleep(20 * time.Millisecond)

	id := e.addRecording(t)
	w.Notify()
	waitFor(t, e.db, id, func(a store.Appointment) bool { return a.Status == store.StatusDone })
}

func TestCardsDisabledKeepsTranscript(t *testing.T) {
	e := newEnv(t)
	id := e.addRecording(t)
	w := newTestWorker(e, &fakeRunner{})
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	_ = w.Start(ctx)

	a := waitFor(t, e.db, id, func(a store.Appointment) bool { return a.Status == store.StatusDone })
	if a.Transcript == nil || a.Card != nil || a.CardError != CardsDisabled {
		t.Fatalf("%+v", a)
	}
}

func TestCardFailureKeepsTranscript(t *testing.T) {
	e := newEnv(t)
	id := e.addRecording(t)
	w := newTestWorker(e, &fakeRunner{})
	w.EnableCards(&fakeCards{err: errors.New("llm down")})
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	_ = w.Start(ctx)

	a := waitFor(t, e.db, id, func(a store.Appointment) bool { return a.Status == store.StatusDone })
	if a.Transcript == nil || a.CardError != "llm down" {
		t.Fatalf("%+v", a)
	}
}

func TestASRFailureFailsAppointment(t *testing.T) {
	e := newEnv(t)
	id := e.addRecording(t)
	w := newTestWorker(e, &fakeRunner{err: errors.New("bad audio")})
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	_ = w.Start(ctx)

	a := waitFor(t, e.db, id, func(a store.Appointment) bool { return a.Status == store.StatusFailed })
	if a.Error != "bad audio" {
		t.Fatalf("%+v", a)
	}
}

func TestBusyRunnerIsRetriedWithFreshBody(t *testing.T) {
	e := newEnv(t)
	id := e.addRecording(t)
	runner := &fakeRunner{busy: 3}
	w := newTestWorker(e, runner)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	_ = w.Start(ctx)

	waitFor(t, e.db, id, func(a store.Appointment) bool { return a.Status == store.StatusDone })
	// Every attempt must send the whole file, not what a failed one left unread.
	if runner.calls.Load() != 4 || runner.body.Load() != "https://s3.test/"+id+".wav?signature=x" {
		t.Fatalf("calls=%d body=%q", runner.calls.Load(), runner.body.Load())
	}
}

func TestRestartResumesInterruptedWork(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()
	cut := e.addRecording(t)
	_ = e.db.SetStatus(ctx, cut, store.StatusTranscribing, 20)

	cardID := e.addRecording(t)
	_ = e.db.SaveTranscript(ctx, cardID, json.RawMessage(`{"text":"x","phrases":[{"text":"x","speaker":"speaker_0"}]}`), nil, 1)
	_ = e.db.SetStatus(ctx, cardID, store.StatusWritingCard, 50)

	w := newTestWorker(e, &fakeRunner{})
	w.EnableCards(&fakeCards{})
	runCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	_ = w.Start(runCtx)

	for _, id := range []string{cut, cardID} {
		a := waitFor(t, e.db, id, func(a store.Appointment) bool { return a.Status == store.StatusDone })
		if a.Card == nil {
			t.Fatalf("%s: no card after resume", id)
		}
	}
}

func TestRolesFailureStillMakesCard(t *testing.T) {
	e := newEnv(t)
	id := e.addRecording(t)
	cards := &fakeCards{rolesErr: errors.New("llm hiccup")}
	w := newTestWorker(e, &fakeRunner{})
	w.EnableCards(cards)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	_ = w.Start(ctx)

	a := waitFor(t, e.db, id, func(a store.Appointment) bool { return a.Status == store.StatusDone })
	if a.Card == nil || a.Roles != nil {
		t.Fatalf("%+v", a)
	}
	if roles, _ := cards.roles.Load().(map[string]string); len(roles) != 0 {
		t.Fatalf("no roles should reach the card: %v", roles)
	}
}

// progressRunner reports ASR progress while a test holds the transcription open.
type progressRunner struct {
	fakeRunner
	release chan struct{}
}

func (p *progressRunner) Transcribe(ctx context.Context, name, audioURL string) (Result, error) {
	<-p.release
	return p.fakeRunner.Transcribe(ctx, name, audioURL)
}

func (p *progressRunner) Progress(context.Context) (float64, bool, error) {
	return 0.5, true, nil
}

func TestProgressFollowsStages(t *testing.T) {
	e := newEnv(t)
	id := e.addRecording(t)
	runner := &progressRunner{release: make(chan struct{})}
	cards := &fakeCards{progress: []float64{0.2, 0.6, 0.6, 0.95}}
	w := newTestWorker(e, runner)
	w.EnableCards(cards)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	_ = w.Start(ctx)

	// Half way through ASR is half way between its milestones.
	mid := (ProgressTranscribing + ProgressTranscribed) / 2
	waitFor(t, e.db, id, func(a store.Appointment) bool { return a.Progress >= mid-1 && a.Status == store.StatusTranscribing })
	close(runner.release)

	a := waitFor(t, e.db, id, func(a store.Appointment) bool { return a.Status == store.StatusDone })
	if a.Progress != 100 {
		t.Fatalf("done must be 100: %d", a.Progress)
	}
}

// sameJSON reports whether got is the JSON document want, ignoring the
// whitespace and key order jsonb normalizes.
func sameJSON(got json.RawMessage, want string) bool {
	var a, b any
	if json.Unmarshal(got, &a) != nil || json.Unmarshal([]byte(want), &b) != nil {
		return false
	}
	ga, _ := json.Marshal(a)
	gb, _ := json.Marshal(b)
	return string(ga) == string(gb)
}

// Two API processes overlap during a deploy: only the one holding the lock may work the queue.
func TestOnlyTheLockHolderWorks(t *testing.T) {
	e := newEnv(t)
	first, second := &fakeRunner{}, &fakeRunner{}
	w1, w2 := newTestWorker(e, first), newTestWorker(e, second)
	ctx1, cancel1 := context.WithCancel(context.Background())
	defer cancel1()
	ctx2, cancel2 := context.WithCancel(context.Background())
	defer cancel2()

	_ = w1.Start(ctx1)
	// Wait until w1 really holds the lock before the second one tries.
	one := e.addRecording(t)
	w1.Notify()
	waitFor(t, e.db, one, func(a store.Appointment) bool { return a.Status == store.StatusDone })
	_ = w2.Start(ctx2)

	two := e.addRecording(t)
	w1.Notify()
	w2.Notify()
	waitFor(t, e.db, two, func(a store.Appointment) bool { return a.Status == store.StatusDone })
	if second.calls.Load() != 0 {
		t.Fatalf("the worker without the lock must not take jobs, it took %d", second.calls.Load())
	}

	// When the holder stops, the other takes over.
	cancel1()
	w1.Wait()
	three := e.addRecording(t)
	w2.Notify()
	waitFor(t, e.db, three, func(a store.Appointment) bool { return a.Status == store.StatusDone })
	if second.calls.Load() != 1 {
		t.Fatalf("the second worker must take over: %d calls", second.calls.Load())
	}
}

func TestScale(t *testing.T) {
	cases := []struct {
		f      float64
		lo, hi int
		want   int
	}{
		{0, 50, 99, 50}, {1, 50, 99, 99}, {0.5, 2, 45, 23}, {-1, 2, 45, 2}, {7, 2, 45, 45},
	}
	for _, c := range cases {
		if got := scale(c.f, c.lo, c.hi); got != c.want {
			t.Errorf("scale(%v, %d, %d) = %d, want %d", c.f, c.lo, c.hi, got, c.want)
		}
	}
}

func TestCardIsMadeWithTheChosenPatient(t *testing.T) {
	e := newEnv(t)
	id := store.NewID()
	patient, err := e.db.CreatePatient(context.Background(), store.Patient{ClinicID: e.clinicID, Name: "Муся"})
	if err != nil {
		t.Fatal(err)
	}
	err = e.db.CreateAppointment(context.Background(), store.Appointment{
		ID: id, ClinicID: e.clinicID, UserID: e.user.ID, CreatedAt: time.Date(2026, 12, 6, 10, 0, 0, 0, time.UTC),
		Filename: id + ".wav", AudioKey: id + ".wav", AudioBytes: 9, PatientID: &patient.ID,
		Patient: json.RawMessage(`{"patient_id":"` + patient.ID + `","name":"Муся","owner_name":"Иванова Анна","birthday":"2020-05-01"}`),
	})
	if err != nil {
		t.Fatal(err)
	}
	cards := &fakeCards{}
	w := newTestWorker(e, &fakeRunner{})
	w.EnableCards(cards)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	if err := w.Start(ctx); err != nil {
		t.Fatal(err)
	}
	waitFor(t, e.db, id, func(a store.Appointment) bool { return a.Status == store.StatusDone })

	p, _ := cards.patient.Load().(*card.Patient)
	if p == nil || p.Name != "Муся" || p.ID != patient.ID || p.Birthday != "2020-05-01" {
		t.Fatalf("the generator got %+v", p)
	}
	if !p.At.Equal(time.Date(2026, 12, 6, 10, 0, 0, 0, time.UTC)) {
		t.Fatalf("the age must be counted at the time of the visit, got %v", p.At)
	}
	cancel()
	w.Wait()
}

func TestCardWithoutPatientGetsNil(t *testing.T) {
	e := newEnv(t)
	id := e.addRecording(t)
	cards := &fakeCards{}
	w := newTestWorker(e, &fakeRunner{})
	w.EnableCards(cards)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	if err := w.Start(ctx); err != nil {
		t.Fatal(err)
	}
	waitFor(t, e.db, id, func(a store.Appointment) bool { return a.Status == store.StatusDone })
	if p, _ := cards.patient.Load().(*card.Patient); p != nil {
		t.Fatalf("expected no patient, got %+v", p)
	}
	cancel()
	w.Wait()
}

// downRunner is unreachable for the first `down` calls, like a GPU server
// that is switched off and later comes back.
type downRunner struct {
	fakeRunner
	down int32
}

func (d *downRunner) Transcribe(ctx context.Context, name, audioURL string) (Result, error) {
	if d.calls.Load() < d.down {
		d.calls.Add(1)
		return Result{}, errors.Join(ErrBusy, ErrUnreachable)
	}
	return d.fakeRunner.Transcribe(ctx, name, audioURL)
}

func TestUnreachableRunnerOutlastsBusyGiveUp(t *testing.T) {
	e := newEnv(t)
	id := e.addRecording(t)
	runner := &downRunner{down: 50}
	w := newTestWorker(e, runner)
	// The busy limit is far shorter than the outage; it must not apply.
	w.busyGiveUp = 5 * time.Millisecond
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	_ = w.Start(ctx)

	waitFor(t, e.db, id, func(a store.Appointment) bool { return a.Status == store.StatusDone })
}

func TestUnreachableRunnerFailsAfterDownGiveUp(t *testing.T) {
	e := newEnv(t)
	id := e.addRecording(t)
	w := newTestWorker(e, &downRunner{down: 1 << 30})
	w.SetDownGiveUp(20 * time.Millisecond)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	_ = w.Start(ctx)

	waitFor(t, e.db, id, func(a store.Appointment) bool { return a.Status == store.StatusFailed })
}

func TestBusyRunnerStillFailsAfterBusyGiveUp(t *testing.T) {
	e := newEnv(t)
	id := e.addRecording(t)
	w := newTestWorker(e, &fakeRunner{busy: 1 << 30})
	w.busyGiveUp = 20 * time.Millisecond
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	_ = w.Start(ctx)

	waitFor(t, e.db, id, func(a store.Appointment) bool { return a.Status == store.StatusFailed })
}

// flakyCards is unavailable (LLM server off) for the first `down` calls of
// Roles and Make, then works.
type flakyCards struct {
	fakeCards
	down  int32
	calls atomic.Int32
}

func (f *flakyCards) Roles(ctx context.Context, lines []card.Line) (map[string]string, error) {
	if f.calls.Add(1) <= f.down {
		return nil, llm.ErrUnavailable
	}
	return f.fakeCards.Roles(ctx, lines)
}

func (f *flakyCards) Make(ctx context.Context, lines []card.Line, roles map[string]string, p *card.Patient, onProgress func(float64)) (*card.Card, error) {
	if f.calls.Add(1) <= f.down {
		return nil, llm.ErrUnavailable
	}
	return f.fakeCards.Make(ctx, lines, roles, p, onProgress)
}

func TestUnavailableLLMKeepsTheCardQueued(t *testing.T) {
	e := newEnv(t)
	id := e.addRecording(t)
	w := newTestWorker(e, &fakeRunner{})
	cards := &flakyCards{down: 5}
	w.EnableCards(cards)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	_ = w.Start(ctx)

	a := waitFor(t, e.db, id, func(a store.Appointment) bool { return a.Status == store.StatusDone })
	if a.CardError != "" || a.Card == nil {
		t.Fatalf("card must be made once the LLM is back: %+v", a)
	}
	if cards.calls.Load() <= 5 {
		t.Fatalf("expected retries, got %d calls", cards.calls.Load())
	}
}

type fakeLayouter struct {
	err   error
	calls atomic.Int32
}

func (f *fakeLayouter) Layout(_ context.Context, r card.LayoutRequest) (*card.Doc, error) {
	f.calls.Add(1)
	if f.err != nil {
		return nil, f.err
	}
	return &card.Doc{Blocks: []card.Block{{Head: r.Template + "|", Value: r.Card.Text, Sources: []int{0}}}}, nil
}

func TestCardIsLaidOutByTheClinicTemplate(t *testing.T) {
	e := newEnv(t)
	if err := e.db.SetCardTemplate(context.Background(), e.clinicID, e.user.ID, "ШАБЛОН"); err != nil {
		t.Fatal(err)
	}
	id := e.addRecording(t)
	layout := &fakeLayouter{}
	w := newTestWorker(e, &fakeRunner{})
	w.EnableCards(&fakeCards{})
	w.EnableTemplates(e.db, layout)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	if err := w.Start(ctx); err != nil {
		t.Fatal(err)
	}
	done := waitFor(t, e.db, id, func(a store.Appointment) bool { return a.Status == store.StatusDone })

	deadline := time.Now().Add(3 * time.Second)
	for {
		kept, err := e.db.TemplateText(context.Background(), id)
		if err == nil {
			// The API asks with what is stored: the hash must be the same one.
			lines, roles := card.TranscriptPhrases(done.Transcript, done.Roles)
			var c card.Card
			_ = json.Unmarshal(done.Card, &c)
			r := card.LayoutRequest{Kind: card.KindCard, Template: "ШАБЛОН", Card: &c, Lines: lines, Roles: roles}
			if kept.Text != "ШАБЛОН|ok" || kept.Hash != r.Hash() || !strings.Contains(string(kept.Doc), `"sources"`) {
				t.Fatalf("kept: %+v", kept)
			}
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("no laid-out card was kept: %v", err)
		}
		time.Sleep(5 * time.Millisecond)
	}
}

func TestNoTemplateOrFailedLayoutLeavesTheCardAlone(t *testing.T) {
	e := newEnv(t)
	layout := &fakeLayouter{}
	w := newTestWorker(e, &fakeRunner{})
	w.EnableCards(&fakeCards{})
	w.EnableTemplates(e.db, layout)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	if err := w.Start(ctx); err != nil {
		t.Fatal(err)
	}
	id := e.addRecording(t)
	w.Notify()
	waitFor(t, e.db, id, func(a store.Appointment) bool { return a.Status == store.StatusDone })
	if layout.calls.Load() != 0 {
		t.Fatalf("a clinic without a template must not ask the model: %d calls", layout.calls.Load())
	}

	// The model failing keeps the card done.
	_ = e.db.SetCardTemplate(context.Background(), e.clinicID, e.user.ID, "ШАБЛОН")
	layout.err = errors.New("llm down")
	id2 := e.addRecording(t)
	w.Notify()
	a := waitFor(t, e.db, id2, func(a store.Appointment) bool { return a.Status == store.StatusDone })
	if a.Card == nil || a.CardError != "" {
		t.Fatalf("the card must survive: %+v", a)
	}
}

func TestCardIsMadeWithTheClinicsDrugNamesPutRight(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()
	id := e.addRecording(t)
	heard := `{"text":"x","phrases":[{"text":"капли Диксометазон","speaker":"speaker_0"}]}`
	_ = e.db.SaveTranscript(ctx, id, json.RawMessage(heard), nil, 1)
	_ = e.db.SetStatus(ctx, id, store.StatusWritingCard, 50)

	cards := &fakeCards{}
	w := newTestWorker(e, &fakeRunner{})
	w.EnableCards(cards)
	w.EnableDrugs(map[string]*card.Drugs{e.clinicID: card.ParseDrugs("Дексаметазон\n")})
	runCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	_ = w.Start(runCtx)

	a := waitFor(t, e.db, id, func(a store.Appointment) bool { return a.Status == store.StatusDone })
	if lines := cards.lines.Load().([]card.Line); lines[0].Text != "капли Дексаметазон" {
		t.Fatalf("the card was made from %+v", lines)
	}
	var tr Result
	if err := json.Unmarshal(a.Transcript, &tr); err != nil || tr.Phrases[0].Text != "капли Диксометазон" {
		t.Fatalf("the transcript must stay as heard: %s", a.Transcript)
	}
}

// gatedCards holds every card until release and says how many are being made.
type gatedCards struct {
	fakeCards
	started chan string
	release chan struct{}
	now     atomic.Int32
	most    atomic.Int32
}

func (g *gatedCards) Make(ctx context.Context, lines []card.Line, roles map[string]string, p *card.Patient, progress func(float64)) (*card.Card, error) {
	n := g.now.Add(1)
	defer g.now.Add(-1)
	for m := g.most.Load(); n > m && !g.most.CompareAndSwap(m, n); m = g.most.Load() {
	}
	g.started <- lines[0].Text
	select {
	case <-g.release:
	case <-ctx.Done():
		return nil, ctx.Err()
	}
	return g.fakeCards.Make(ctx, lines, roles, p, progress)
}

func TestTwoCardsAreMadeAtOnceAndNoneTwice(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()
	want := map[string]bool{}
	var ids []string
	for range 5 {
		id := e.addRecording(t)
		_ = e.db.SaveTranscript(ctx, id, json.RawMessage(`{"text":"x","phrases":[{"text":"`+id+`","speaker":"speaker_0"}]}`), nil, 1)
		_ = e.db.SetStatus(ctx, id, store.StatusRoles, 45)
		ids, want[id] = append(ids, id), true
	}
	cards := &gatedCards{started: make(chan string, 20), release: make(chan struct{})}
	w := newTestWorker(e, &fakeRunner{})
	// Only the wake-up may bring the second loop in, not the poll.
	w.idlePoll = time.Minute
	w.EnableCards(cards)
	w.SetCardsAtOnce(2)
	runCtx, cancel := context.WithCancel(ctx)
	defer w.Wait()
	defer cancel()
	_ = w.Start(runCtx)

	first, second := <-cards.started, <-cards.started
	if first == second {
		t.Fatalf("one appointment taken twice: %s", first)
	}
	close(cards.release)
	for _, id := range ids {
		waitFor(t, e.db, id, func(a store.Appointment) bool { return a.Status == store.StatusDone })
	}
	seen := map[string]int{first: 1, second: 1}
	for range 3 {
		seen[<-cards.started]++
	}
	if len(seen) != len(want) || len(cards.started) != 0 || cards.most.Load() != 2 {
		t.Fatalf("made %v, at once %d", seen, cards.most.Load())
	}
}

func TestDoctorsTakeTurns(t *testing.T) {
	e := newEnv(t)
	other := e
	created, err := e.db.CreateUser(context.Background(), store.User{ClinicID: e.clinicID, Username: "vet2", PasswordHash: e.user.PasswordHash, DisplayName: "vet2", Role: store.RoleDoctor})
	if err != nil {
		t.Fatal(err)
	}
	other.user = created
	a1, a2, a3 := e.addRecording(t), e.addRecording(t), e.addRecording(t)
	b1, b2 := other.addRecording(t), other.addRecording(t)

	q := &queue{db: e.db, statuses: []store.Status{store.StatusQueued}}
	for i, want := range []string{a1, b1, a2, b2, a3} {
		a, err := q.take(context.Background())
		if err != nil || a.ID != want {
			t.Fatalf("turn %d: got %s, want %s (%v)", i, a.ID, want, err)
		}
	}
	if _, err := q.take(context.Background()); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("all are taken: %v", err)
	}
	q.done(a2)
	if a, err := q.take(context.Background()); err != nil || a.ID != a2 {
		t.Fatalf("given back: %v %v", a.ID, err)
	}
}

func TestEveryPieceOfWorkIsRecordedForTheLoadPage(t *testing.T) {
	e := newEnv(t)
	id := e.addRecording(t)
	w := newTestWorker(e, &fakeRunner{})
	w.EnableCards(&fakeCards{})
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	_ = w.Start(ctx)
	waitFor(t, e.db, id, func(a store.Appointment) bool { return a.Status == store.StatusDone })

	// The card's run is kept after the card is saved: give it a moment.
	var l store.Load
	for deadline := time.Now().Add(3 * time.Second); ; time.Sleep(20 * time.Millisecond) {
		var err error
		if l, err = e.db.Load(context.Background(), 30, 1); err != nil {
			t.Fatal(err)
		}
		if len(l.Stages) == 2 || time.Now().After(deadline) {
			break
		}
	}
	runs := map[string]int{}
	for _, s := range l.Stages {
		runs[s.Stage] = s.Runs
		if s.Stage == store.StageTranscribe && s.AvgAudio != 61.5 {
			t.Errorf("transcribe audio %v", s.AvgAudio)
		}
	}
	if runs[store.StageTranscribe] != 1 || runs[store.StageCard] != 1 {
		t.Fatalf("runs %v", runs)
	}
}
