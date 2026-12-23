// Package jobs runs appointments through the pipeline: transcript, speaker
// roles, then the card.
//
// The database is the queue. Each stage takes the oldest appointment in its
// statuses, so nothing is lost on restart and there is no queue to fill up;
// the wake channels only cut the wait when new work arrives.
//
// Only one process may work the queue. While two API processes overlap during
// a deploy, the worker holds a PostgreSQL advisory lock; the process without it
// waits and tries again.
package jobs

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"sync"
	"time"

	"github.com/nikenesx/aura-server/internal/audio"
	"github.com/nikenesx/aura-server/internal/card"
	"github.com/nikenesx/aura-server/internal/llm"
	"github.com/nikenesx/aura-server/internal/review"
	"github.com/nikenesx/aura-server/internal/store"
)

// ErrBusy means the runner cannot take the job right now: it is busy with
// another one or unreachable. The job is retried instead of failed.
var ErrBusy = errors.New("runner is busy")

// ErrUnreachable marks an ErrBusy where the runner is not there at all (down,
// restarting or loading its model), as opposed to merely occupied. The GPU
// server is rented by the hour and may be gone for days, so the worker keeps
// the recording queued instead of failing it after busyGiveUp.
var ErrUnreachable = errors.New("runner is unreachable")

// CardsDisabled is the card error when no LLM is configured.
const CardsDisabled = "appointment cards are disabled: LLM_URL is not set"

// Progress milestones out of 100, weighted by how long each stage takes:
// transcription ~45%, roles a few seconds, the card the rest.
const (
	ProgressTranscribing = 2
	ProgressTranscribed  = 45
	ProgressWritingCard  = 50
	progressCardDone     = 99
)

type Appointments interface {
	NextInTurn(ctx context.Context, busy, served []string, statuses ...store.Status) (store.Appointment, error)
	ResetInterrupted(ctx context.Context) (int64, error)
	AcquireWorkerLock(ctx context.Context) (*store.WorkerLock, bool, error)
	SetStatus(ctx context.Context, id string, status store.Status, progress int) error
	SetProgress(ctx context.Context, id string, progress int) error
	SaveTranscript(ctx context.Context, id string, transcript, waveform json.RawMessage, durationSec float64) error
	SaveRoles(ctx context.Context, id string, roles json.RawMessage) error
	FinishCard(ctx context.Context, id string, card json.RawMessage) error
	FailCard(ctx context.Context, id, message string) error
	Fail(ctx context.Context, id, message string) error
}

// Recordings hands out temporary links the ASR service downloads from; it
// never holds S3 credentials itself.
type Recordings interface {
	PresignGet(ctx context.Context, key string, ttl time.Duration, filename, contentType string) (string, error)
}

type Runner interface {
	Transcribe(ctx context.Context, filename, audioURL string) (Result, error)
}

// ProgressReporter is a Runner that can say how far the recording in flight
// has got, 0..1.
type ProgressReporter interface {
	Progress(ctx context.Context) (fraction float64, active bool, err error)
}

// CardMaker labels the speakers and builds the card from a finished transcript.
type CardMaker interface {
	Roles(ctx context.Context, lines []card.Line) (map[string]string, error)
	Make(ctx context.Context, lines []card.Line, roles map[string]string, patient *card.Patient, onProgress func(float64)) (*card.Card, error)
}

// Reviews is the storage the review stage works with.
type Reviews interface {
	NextReview(ctx context.Context) (store.Review, error)
	Appointment(ctx context.Context, id, userID string) (store.Appointment, error)
	ReviewProgress(ctx context.Context, id string, progress int) error
	RequeueReview(ctx context.Context, id string) error
	ResetInterruptedReviews(ctx context.Context) (int64, error)
	FinishReview(ctx context.Context, id, cardHash, mode string, result json.RawMessage, message string) error
	FailReview(ctx context.Context, id, message string) error
}

// ReviewMaker looks over a finished card for what the doctor may have missed.
type ReviewMaker interface {
	Make(ctx context.Context, in review.Input, rules []review.Item, onProgress func(float64)) (review.Output, error)
}

// Patients is what the card stage needs to know about the patient of an appointment.
type Patients interface {
	// HistoryForCard gathers the patient's earlier appointments and keeps them
	// with the appointment; nil when there is none to use.
	HistoryForCard(ctx context.Context, a store.Appointment) (*card.History, error)
	// Adopt makes the patient a finished card describes the appointment's own.
	Adopt(ctx context.Context, a store.Appointment, cardJSON json.RawMessage) (store.Patient, error)
}

// Templates lets the card stage lay a finished card out by the clinic's
// template right away, so copying it later is instant.
type Templates interface {
	ClinicSettings(ctx context.Context, clinicID string) (store.ClinicSettings, error)
	SaveTemplateText(ctx context.Context, appointmentID string, l store.LaidOut) error
	SaveRecommendationsText(ctx context.Context, appointmentID string, l store.LaidOut) error
	CardTemplateFor(ctx context.Context, clinicID string, id *string) (store.CardTemplate, error)
}

// Layouter lays a card out by a template, block by block.
type Layouter interface {
	Layout(ctx context.Context, r card.LayoutRequest) (*card.Doc, error)
}

// layoutTimeout bounds laying a card out after it is made: the card itself is
// already saved, this is a head start for the doctor.
const layoutTimeout = 2 * time.Minute

type Worker struct {
	db       Appointments
	audio    Recordings
	runner   Runner
	cards    CardMaker
	patients Patients

	templates Templates
	layouter  Layouter

	// drugs are clinics' drug lists by clinic id: names garbled in a recording
	// are put right before the card is made.
	drugs map[string]*card.Drugs

	reviews  Reviews
	reviewer ReviewMaker
	// reviewWaitMax is how long a review waits for an unavailable LLM before it
	// settles for the built-in checks: the doctor is waiting for it.
	reviewWaitMax time.Duration

	// audioURLTTL is how long the link given to ASR stays valid.
	audioURLTTL time.Duration

	// cardsAtOnce is how many cards are made side by side.
	cardsAtOnce int

	wakeTranscribe chan struct{}
	wakeCards      chan struct{}
	wakeReviews    chan struct{}
	wg             sync.WaitGroup

	// lockRetry is how often a worker without the lock tries again; lockCheck
	// is how often the holder confirms it still has it.
	lockRetry time.Duration
	lockCheck time.Duration

	busyMinDelay time.Duration
	busyMaxDelay time.Duration
	busyGiveUp   time.Duration
	// downGiveUp bounds the wait for an unreachable runner; 0 waits forever.
	downGiveUp    time.Duration
	idlePoll      time.Duration
	errorPause    time.Duration
	progressEvery time.Duration
}

func NewWorker(db Appointments, recordings Recordings, runner Runner) *Worker {
	return &Worker{
		db:             db,
		audio:          recordings,
		runner:         runner,
		audioURLTTL:    2 * time.Hour,
		cardsAtOnce:    1,
		wakeTranscribe: make(chan struct{}, 1),
		wakeCards:      make(chan struct{}, 1),
		wakeReviews:    make(chan struct{}, 1),
		reviewWaitMax:  10 * time.Minute,
		lockRetry:      10 * time.Second,
		lockCheck:      10 * time.Second,
		busyMinDelay:   2 * time.Second,
		busyMaxDelay:   30 * time.Second,
		busyGiveUp:     30 * time.Minute,
		// A safety net in case a wake-up is missed; new work normally starts at once.
		idlePoll:      30 * time.Second,
		errorPause:    5 * time.Second,
		progressEvery: time.Second,
	}
}

// SetDownGiveUp sets how long a recording waits for an unreachable ASR before
// it fails. Zero (the default) waits forever.
func (w *Worker) SetDownGiveUp(d time.Duration) {
	w.downGiveUp = d
}

// SetAudioURLTTL sets how long the recording link given to ASR is valid. It
// must outlast a busy ASR's wait plus the download.
func (w *Worker) SetAudioURLTTL(d time.Duration) {
	w.audioURLTTL = d
}

// EnableCards labels speakers and makes a card after every transcript. Call
// it before Start; without it the card error says cards are disabled.
func (w *Worker) EnableCards(maker CardMaker) {
	w.cards = maker
}

// SetCardsAtOnce sets how many cards are made side by side. Call it before
// Start. Two make better use of the GPU than one: while a card waits for one
// long answer the other fills the model's batch. A third gained nothing in the
// load test of 2026-12-23: the cards then wait for the transcription.
func (w *Worker) SetCardsAtOnce(n int) {
	w.cardsAtOnce = max(1, n)
}

// EnablePatients lets the card stage use the patient's history and register
// new patients. Call it before Start; without it cards go without either.
func (w *Worker) EnablePatients(p Patients) {
	w.patients = p
}

// EnableTemplates makes the card stage lay each new card out by the clinic's
// template, when it has one. Call it before Start.
func (w *Worker) EnableTemplates(t Templates, l Layouter) {
	w.templates, w.layouter = t, l
}

// EnableDrugs puts garbled drug names right by each clinic's list (clinic id
// to list). Call it before Start.
func (w *Worker) EnableDrugs(lists map[string]*card.Drugs) {
	w.drugs = lists
}

// runRecorder keeps each piece of work for the load dashboard.
type runRecorder interface {
	RecordRun(ctx context.Context, r store.Run) error
}

// recordRun keeps a piece of work done; a failure to keep it only costs the
// dashboard a row. It outlives a shutdown that cut the work short.
func (w *Worker) recordRun(r store.Run) {
	rr, ok := w.db.(runRecorder)
	if !ok {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := rr.RecordRun(ctx, r); err != nil {
		slog.Warn("work run not recorded", "id", r.AppointmentID, "stage", r.Stage, "error", err)
	}
}

func (w *Worker) CardsEnabled() bool {
	return w.cards != nil
}

// EnableReviews makes reviews of finished cards on request. Call it before
// Start. Reviews run in a stage of their own, beside the cards: the doctor who
// pressed the button is waiting, and must not queue behind other doctors' cards.
func (w *Worker) EnableReviews(db Reviews, maker ReviewMaker) {
	w.reviews, w.reviewer = db, maker
}

func (w *Worker) ReviewsEnabled() bool {
	return w.reviewer != nil
}

// SetReviewWaitMax sets how long a review waits for an unavailable LLM before
// it falls back to the built-in checks.
func (w *Worker) SetReviewWaitMax(d time.Duration) {
	w.reviewWaitMax = d
}

// Start takes the worker lock (waiting for it if another process has it),
// resumes what a restart interrupted and runs both stages until ctx ends. It
// returns at once; Wait blocks until the worker has stopped.
func (w *Worker) Start(ctx context.Context) error {
	w.wg.Add(1)
	go func() {
		defer w.wg.Done()
		w.supervise(ctx)
	}()
	return nil
}

// Wait blocks until the worker has stopped after ctx ended. Close the database after it.
func (w *Worker) Wait() { w.wg.Wait() }

func (w *Worker) supervise(ctx context.Context) {
	waiting := false
	for ctx.Err() == nil {
		lock, ok, err := w.db.AcquireWorkerLock(ctx)
		switch {
		case err != nil:
			if ctx.Err() == nil {
				slog.Error("worker lock", "error", err)
			}
		case !ok:
			if !waiting {
				slog.Info("another process is the worker; waiting for its lock")
				waiting = true
			}
		default:
			waiting = false
			w.serve(ctx, lock)
			continue
		}
		select {
		case <-ctx.Done():
		case <-time.After(w.lockRetry):
		}
	}
}

// serve runs the stages while this process holds the lock, and stops them if the lock is lost.
func (w *Worker) serve(ctx context.Context, lock *store.WorkerLock) {
	defer lock.Release()
	slog.Info("worker lock acquired")
	n, err := w.db.ResetInterrupted(ctx)
	if err != nil {
		slog.Error("resume interrupted transcriptions", "error", err)
		return
	}
	if n > 0 {
		slog.Info("resuming interrupted transcriptions", "count", n)
	}

	if w.reviewer != nil {
		n, err := w.reviews.ResetInterruptedReviews(ctx)
		if err != nil {
			slog.Error("resume interrupted reviews", "error", err)
			return
		}
		if n > 0 {
			slog.Info("resuming interrupted reviews", "count", n)
		}
	}

	runCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	var stages sync.WaitGroup
	stages.Add(1)
	go func() {
		defer stages.Done()
		w.run(runCtx, w.wakeTranscribe, w.transcribe, &queue{db: w.db, statuses: []store.Status{store.StatusQueued}})
	}()
	if w.cards != nil {
		q := &queue{db: w.db, statuses: []store.Status{store.StatusRoles, store.StatusWritingCard}}
		for range w.cardsAtOnce {
			stages.Add(1)
			go func() {
				defer stages.Done()
				w.run(runCtx, w.wakeCards, w.makeCard, q)
			}()
		}
	}

	if w.reviewer != nil {
		stages.Add(1)
		go func() {
			defer stages.Done()
			w.runReviews(runCtx)
		}()
	}

	ticker := time.NewTicker(w.lockCheck)
	defer ticker.Stop()
loop:
	for {
		select {
		case <-runCtx.Done():
			break loop
		case <-ticker.C:
			if !lock.Alive(runCtx) && runCtx.Err() == nil {
				slog.Error("worker lock lost; stopping until it is taken again")
				break loop
			}
		}
	}
	cancel()
	stages.Wait()
}

// Notify says a new recording is waiting. It never blocks.
func (w *Worker) Notify() { wake(w.wakeTranscribe) }

// NotifyCards says a card is waiting to be made. It never blocks.
func (w *Worker) NotifyCards() { wake(w.wakeCards) }

// NotifyReviews says a review is waiting. It never blocks.
func (w *Worker) NotifyReviews() { wake(w.wakeReviews) }

func wake(ch chan struct{}) {
	select {
	case ch <- struct{}{}:
	default:
	}
}

func (w *Worker) run(ctx context.Context, wakeCh chan struct{}, handle func(context.Context, store.Appointment) error, q *queue) {
	for ctx.Err() == nil {
		a, err := q.take(ctx)
		if err == nil {
			// One wake-up may stand for several recordings: let another loop of
			// this stage, if there is one asleep, look for the next.
			wake(wakeCh)
			err = handle(ctx, a)
			q.done(a.ID)
		}
		switch {
		case err == nil:
			continue
		case errors.Is(err, store.ErrNotFound):
			select {
			case <-ctx.Done():
			case <-wakeCh:
			case <-time.After(w.idlePoll):
			}
		default:
			// The database itself is failing; do not spin on the same row.
			if ctx.Err() == nil {
				slog.Error("worker", "statuses", q.statuses, "error", err)
			}
			select {
			case <-ctx.Done():
			case <-time.After(w.errorPause):
			}
		}
	}
}

func (w *Worker) transcribe(ctx context.Context, a store.Appointment) error {
	begun := time.Now()
	if err := w.db.SetStatus(ctx, a.ID, store.StatusTranscribing, ProgressTranscribing); err != nil {
		return err
	}
	slog.Info("transcribe started", "id", a.ID, "filename", a.Filename, "bytes", a.AudioBytes)

	result, err := w.runASR(ctx, a)
	if err != nil {
		if ctx.Err() != nil {
			// Shutting down: the status stays "transcribing" and Start resets it.
			return ctx.Err()
		}
		slog.Error("transcribe failed", "id", a.ID, "error", err)
		w.recordRun(store.Run{AppointmentID: a.ID, ClinicID: a.ClinicID, Stage: store.StageTranscribe,
			ReadyAt: a.UpdatedAt, StartedAt: begun, FinishedAt: time.Now()})
		return w.db.Fail(ctx, a.ID, err.Error())
	}

	if result.Phrases == nil {
		result.Phrases = []Phrase{}
	}
	transcript, err := json.Marshal(Result{Text: result.Text, Phrases: result.Phrases})
	if err != nil {
		return err
	}
	var waveform json.RawMessage
	if len(result.Waveform) > 0 {
		if waveform, err = json.Marshal(result.Waveform); err != nil {
			return err
		}
	}
	if err := w.db.SaveTranscript(ctx, a.ID, transcript, waveform, result.Duration); err != nil {
		return err
	}
	slog.Info("transcribe done", "id", a.ID, "phrases", len(result.Phrases))
	w.recordRun(store.Run{AppointmentID: a.ID, ClinicID: a.ClinicID, Stage: store.StageTranscribe, OK: true,
		AudioSec: result.Duration, Phrases: len(result.Phrases), ReadyAt: a.UpdatedAt, StartedAt: begun, FinishedAt: time.Now()})

	if w.cards == nil {
		return w.db.FailCard(ctx, a.ID, CardsDisabled)
	}
	if err := w.db.SetStatus(ctx, a.ID, store.StatusRoles, ProgressTranscribed); err != nil {
		return err
	}
	w.NotifyCards()
	return nil
}

// runASR points the runner at the recording, retrying while it is busy with
// backoff up to busyMaxDelay, and gives up after busyGiveUp. Each attempt gets
// a fresh link, since a long wait can outlive the previous one.
func (w *Worker) runASR(ctx context.Context, a store.Appointment) (Result, error) {
	pollCtx, stopPoll := context.WithCancel(ctx)
	var wg sync.WaitGroup
	if p, ok := w.runner.(ProgressReporter); ok {
		wg.Add(1)
		go func() {
			defer wg.Done()
			w.pollASR(pollCtx, a.ID, p)
		}()
	}
	defer func() {
		stopPoll()
		wg.Wait()
	}()

	started := time.Now()
	delay := w.busyMinDelay
	for {
		link, err := w.audio.PresignGet(ctx, a.AudioKey, w.audioURLTTL, a.Filename, audio.ContentType(a.AudioKey))
		if err != nil {
			return Result{}, err
		}
		result, err := w.runner.Transcribe(ctx, a.Filename, link)
		if !errors.Is(err, ErrBusy) {
			return result, err
		}
		// An occupied runner gets busyGiveUp; an unreachable one (GPU server
		// off) gets downGiveUp, which is unlimited by default.
		limit := w.busyGiveUp
		if errors.Is(err, ErrUnreachable) {
			limit = w.downGiveUp
		}
		if limit > 0 && time.Since(started)+delay > limit {
			return result, err
		}
		slog.Warn("transcribe runner busy, retrying", "id", a.ID, "delay", delay, "error", err)
		select {
		case <-ctx.Done():
			return Result{}, ctx.Err()
		case <-time.After(delay):
		}
		delay = min(delay*2, w.busyMaxDelay)
	}
}

// pollASR copies the ASR service's progress into the appointment until ctx
// ends. Failures are ignored: the bar just waits for the next stage.
func (w *Worker) pollASR(ctx context.Context, id string, p ProgressReporter) {
	ticker := time.NewTicker(w.progressEvery)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
		fraction, active, err := p.Progress(ctx)
		if err != nil || !active {
			continue
		}
		_ = w.db.SetProgress(ctx, id, scale(fraction, ProgressTranscribing, ProgressTranscribed))
	}
}

func (w *Worker) makeCard(ctx context.Context, a store.Appointment) error {
	begun := time.Now()
	var transcript Result
	if err := json.Unmarshal(a.Transcript, &transcript); err != nil {
		return w.db.FailCard(ctx, a.ID, "transcript is unreadable: "+err.Error())
	}
	lines := make([]card.Line, len(transcript.Phrases))
	for i, p := range transcript.Phrases {
		lines[i] = card.Line{Speaker: p.Speaker, Text: p.Text}
	}
	// The saved transcript stays as it was heard; the card is made from the
	// lines with the clinic's drug names put right.
	lines, drugFixes := w.drugs[a.ClinicID].Correct(lines)
	if len(drugFixes) > 0 {
		slog.Info("drug names put right", "id", a.ID, "count", len(drugFixes))
	}

	var roles map[string]string
	if len(a.Roles) > 0 {
		_ = json.Unmarshal(a.Roles, &roles)
	}
	if a.Status == store.StatusRoles {
		var err error
		roles, err = w.labelSpeakers(ctx, a.ID, lines)
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if err != nil {
			// LLM is down: keep the status and try this appointment again later.
			return err
		}
		if err := w.db.SetStatus(ctx, a.ID, store.StatusWritingCard, ProgressWritingCard); err != nil {
			return err
		}
	}

	patient := patientSnapshot(a)
	if w.patients != nil && a.PatientID != nil {
		// Gathered now, not when the recording started: an appointment made in
		// between, or a patient the doctor changed, is part of it.
		switch h, err := w.patients.HistoryForCard(ctx, a); {
		case ctx.Err() != nil:
			return ctx.Err()
		case err != nil:
			slog.Warn("card goes without fresh history", "id", a.ID, "error", err)
		case !h.Empty():
			if patient == nil {
				patient = &card.Patient{At: a.CreatedAt}
			}
			patient.History = h
		default:
			if patient != nil {
				patient.History = nil
			}
		}
	}

	started := time.Now()
	c, err := w.cards.Make(ctx, lines, roles, patient, w.cardProgress(ctx, a.ID))
	if err != nil {
		if ctx.Err() != nil {
			// Shutting down: the status stays and the card is redone.
			return ctx.Err()
		}
		if errors.Is(err, llm.ErrUnavailable) {
			// The GPU server is off. The status stays, so the card is made
			// once the LLM is back; failing it now would lose the work.
			slog.Warn("llm unavailable; card stays queued", "id", a.ID, "error", err)
			return err
		}
		slog.Error("card failed", "id", a.ID, "error", err)
		w.recordRun(store.Run{AppointmentID: a.ID, ClinicID: a.ClinicID, Stage: store.StageCard,
			AudioSec: a.DurationSec, Phrases: len(lines), ReadyAt: a.UpdatedAt, StartedAt: begun, FinishedAt: time.Now()})
		return w.db.FailCard(ctx, a.ID, err.Error())
	}
	card.AddDrugFixes(c, drugFixes)
	raw, err := json.Marshal(c)
	if err != nil {
		return err
	}
	if err := w.db.FinishCard(ctx, a.ID, raw); err != nil {
		return err
	}
	if w.patients != nil && a.PatientID == nil {
		// "A new patient": the card now says who it is, so the next visit can find them.
		switch _, err := w.patients.Adopt(ctx, a, raw); {
		case err == nil, errors.Is(err, store.ErrNotFound):
		default:
			slog.Warn("could not register the patient from the card", "id", a.ID, "error", err)
		}
	}
	slog.Info("card done", "id", a.ID, "phrases", len(lines), "seconds", time.Since(started).Seconds())
	laying := time.Now()
	w.layOut(ctx, a, c, lines, roles)
	w.recordRun(store.Run{AppointmentID: a.ID, ClinicID: a.ClinicID, Stage: store.StageCard, OK: true,
		AudioSec: a.DurationSec, Phrases: len(lines), LayoutSec: time.Since(laying).Seconds(),
		ReadyAt: a.UpdatedAt, StartedAt: begun, FinishedAt: time.Now()})
	return nil
}

// layOut prepares the card by the clinic's template and the recommendations by
// the clinic's recommendations template, the two at once. A failure only costs
// the head start: the desktop asks again when the doctor opens the appointment.
func (w *Worker) layOut(ctx context.Context, a store.Appointment, c *card.Card, lines []card.Line, roles map[string]string) {
	if w.templates == nil || w.layouter == nil || c == nil {
		return
	}
	cs, err := w.templates.ClinicSettings(ctx, a.ClinicID)
	if err != nil {
		slog.Warn("read clinic template", "id", a.ID, "error", err)
		return
	}
	cardTemplate := ""
	switch t, err := w.templates.CardTemplateFor(ctx, a.ClinicID, a.CardTemplateID); {
	case err == nil:
		cardTemplate = t.Body
	case !errors.Is(err, store.ErrNotFound):
		slog.Warn("read card template", "id", a.ID, "error", err)
	}
	ctx, cancel := context.WithTimeout(ctx, layoutTimeout)
	defer cancel()
	var wg sync.WaitGroup
	one := func(kind, template string, save func(ctx context.Context, appointmentID string, l store.LaidOut) error) {
		defer wg.Done()
		if template == "" {
			return
		}
		started := time.Now()
		req := card.LayoutRequest{Kind: kind, Template: template, Card: c, Lines: lines, Roles: roles}
		d, err := w.layouter.Layout(ctx, req)
		if err != nil {
			slog.Warn("lay out by template", "kind", kind, "id", a.ID, "error", err)
			return
		}
		raw, err := json.Marshal(d)
		if err == nil {
			err = save(ctx, a.ID, store.LaidOut{Hash: req.Hash(), Text: d.Text(), Doc: raw})
		}
		if err != nil {
			slog.Warn("keep laid-out text", "kind", kind, "id", a.ID, "error", err)
			return
		}
		slog.Info("template done", "kind", kind, "id", a.ID, "seconds", time.Since(started).Seconds())
	}
	wg.Add(2)
	go one(card.KindCard, cardTemplate, w.templates.SaveTemplateText)
	go one(card.KindRecommendations, cs.RecommendationsTemplate, w.templates.SaveRecommendationsText)
	wg.Wait()
}

// patientSnapshot reads the patient header saved with the appointment, with the
// history it was last made with unless the doctor switched it off. A snapshot
// that cannot be read is skipped: the card or the review is still worth making,
// the header just comes from the conversation.
func patientSnapshot(a store.Appointment) *card.Patient {
	var p *card.Patient
	if len(a.Patient) > 0 {
		p = &card.Patient{}
		if err := json.Unmarshal(a.Patient, p); err != nil {
			slog.Warn("unreadable patient snapshot; going without it", "id", a.ID, "error", err)
			p = nil
		}
	}
	if !a.HistoryOff && len(a.History) > 0 {
		var h card.History
		if err := json.Unmarshal(a.History, &h); err != nil {
			slog.Warn("unreadable patient history; going without it", "id", a.ID, "error", err)
		} else if !h.Empty() {
			if p == nil {
				p = &card.Patient{}
			}
			p.History = &h
		}
	}
	if p != nil {
		p.At = a.CreatedAt
	}
	return p
}

// labelSpeakers stores who is the doctor and who the owner. On failure the
// card goes ahead and decides the roles itself; an unavailable LLM is returned
// so the appointment waits instead.
func (w *Worker) labelSpeakers(ctx context.Context, id string, lines []card.Line) (map[string]string, error) {
	started := time.Now()
	roles, err := w.cards.Roles(ctx, lines)
	if err != nil {
		if errors.Is(err, llm.ErrUnavailable) {
			return nil, err
		}
		if ctx.Err() == nil {
			slog.Warn("roles failed; the card will decide them", "id", id, "error", err)
		}
		return nil, nil
	}
	raw, err := json.Marshal(roles)
	if err == nil {
		err = w.db.SaveRoles(ctx, id, raw)
	}
	if err != nil {
		slog.Warn("save roles", "id", id, "error", err)
	}
	slog.Info("roles done", "id", id, "roles", roles, "seconds", time.Since(started).Seconds())
	return roles, nil
}

// cardProgress turns the card's 0..1 into the appointment's bar, writing to
// the database only when the bar moves a whole percent.
func (w *Worker) cardProgress(ctx context.Context, id string) func(float64) {
	last := ProgressWritingCard
	return func(f float64) {
		p := scale(f, ProgressWritingCard, progressCardDone)
		if p > last {
			last = p
			_ = w.db.SetProgress(ctx, id, p)
		}
	}
}

func scale(f float64, lo, hi int) int {
	f = min(max(f, 0), 1)
	return lo + int(f*float64(hi-lo))
}

// runReviews makes the reviews doctors ask for, oldest first, one at a time.
func (w *Worker) runReviews(ctx context.Context) {
	for ctx.Err() == nil {
		r, err := w.reviews.NextReview(ctx)
		if err == nil {
			err = w.makeReview(ctx, r)
		}
		switch {
		case err == nil:
			continue
		case errors.Is(err, store.ErrNotFound):
			select {
			case <-ctx.Done():
			case <-w.wakeReviews:
			case <-time.After(w.idlePoll):
			}
		default:
			// An unavailable LLM was logged where it happened; the review is
			// queued again, so wait a little rather than ask at once.
			if ctx.Err() == nil && !errors.Is(err, llm.ErrUnavailable) {
				slog.Error("worker", "stage", "reviews", "error", err)
			}
			select {
			case <-ctx.Done():
			case <-time.After(w.errorPause):
			}
		}
	}
}

func (w *Worker) makeReview(ctx context.Context, r store.Review) error {
	begun := time.Now()
	a, err := w.reviews.Appointment(ctx, r.AppointmentID, "")
	if errors.Is(err, store.ErrNotFound) {
		return w.reviews.FailReview(ctx, r.ID, "приём не найден")
	}
	if err != nil {
		w.requeueReview(ctx, r.ID)
		return err
	}
	if len(a.Card) == 0 {
		return w.reviews.FailReview(ctx, r.ID, "карта приёма ещё не готова")
	}
	c, err := card.Decode(a.Card)
	if err != nil {
		slog.Error("review: stored card is unreadable", "id", a.ID, "error", err)
		return w.reviews.FailReview(ctx, r.ID, "карта приёма не читается")
	}
	c = c.Effective()

	in := review.Input{Card: c, Patient: patientSnapshot(a)}
	var transcript Result
	if err := json.Unmarshal(a.Transcript, &transcript); err == nil {
		in.Lines = make([]card.Line, len(transcript.Phrases))
		for i, p := range transcript.Phrases {
			in.Lines[i] = card.Line{Speaker: p.Speaker, Text: p.Text}
		}
		// The same lines the card was made from.
		in.Lines, _ = w.drugs[a.ClinicID].Correct(in.Lines)
	}
	if len(a.Roles) > 0 {
		_ = json.Unmarshal(a.Roles, &in.Roles)
	}
	// What the review looks at, not what was asked for: the doctor may have
	// edited the card since the button was pressed.
	hash := review.CardHash(a.Card)
	var history *card.History
	if in.Patient != nil {
		history = in.Patient.History
	}
	rules := review.RulesWithHistory(c, history, a.CreatedAt)

	started := time.Now()
	out, err := w.reviewer.Make(ctx, in, rules, w.reviewProgress(ctx, r.ID))
	switch {
	case ctx.Err() != nil:
		// Shutting down: the review stays running and Start queues it again.
		return ctx.Err()
	case err == nil:
	case errors.Is(err, llm.ErrUnavailable) && time.Since(r.CreatedAt) < w.reviewWaitMax:
		// The GPU server may be coming back; try again until the doctor's
		// patience runs out.
		slog.Warn("llm unavailable; review stays queued", "id", r.ID, "error", err)
		w.requeueReview(ctx, r.ID)
		return err
	case errors.Is(err, llm.ErrUnavailable):
		slog.Warn("llm unavailable; review made from the rules alone", "id", r.ID, "error", err)
		out = review.RulesOnly(rules, "Сервер ИИ недоступен: показаны только автоматические проверки.")
	default:
		slog.Error("review failed; made from the rules alone", "id", r.ID, "error", err)
		out = review.RulesOnly(rules, "Не удалось получить подсказки ИИ: показаны только автоматические проверки.")
	}
	if out.Mode == review.ModeRulesOnly && len(out.Items) == 0 {
		return w.reviews.FailReview(ctx, r.ID, "Сервер ИИ недоступен, попробуйте позже.")
	}

	raw, err := out.Marshal()
	if err != nil {
		return err
	}
	if err := w.reviews.FinishReview(ctx, r.ID, hash, out.Mode, raw, out.Note); err != nil {
		return err
	}
	slog.Info("review done", "id", r.ID, "appointment", a.ID, "mode", out.Mode, "items", len(out.Items),
		"dropped", out.Dropped, "seconds", time.Since(started).Seconds())
	w.recordRun(store.Run{AppointmentID: a.ID, ClinicID: a.ClinicID, Stage: store.StageReview, OK: true,
		AudioSec: a.DurationSec, Phrases: len(in.Lines), ReadyAt: r.CreatedAt, StartedAt: begun, FinishedAt: time.Now()})
	return nil
}

// requeueReview puts a review back in the queue after a failure that is not its
// fault. Without it the review would stay "running" until the next restart.
func (w *Worker) requeueReview(ctx context.Context, id string) {
	if err := w.reviews.RequeueReview(context.WithoutCancel(ctx), id); err != nil {
		slog.Error("requeue review", "id", id, "error", err)
	}
}

// reviewProgress writes the review's progress when it moves a whole percent.
func (w *Worker) reviewProgress(ctx context.Context, id string) func(float64) {
	last := 0
	return func(f float64) {
		if p := int(min(max(f, 0), 1) * 95); p > last {
			last = p
			_ = w.reviews.ReviewProgress(ctx, id, p)
		}
	}
}
