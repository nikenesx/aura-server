package store

import (
	"context"
	"encoding/json"
	"errors"
	"time"

	"github.com/jackc/pgx/v5"
)

// ReviewStatus is where a card review is. Unlike an appointment's, it has no
// uploading or transcribing: the review starts from a finished card.
type ReviewStatus string

const (
	ReviewQueued  ReviewStatus = "queued"
	ReviewRunning ReviewStatus = "running"
	ReviewDone    ReviewStatus = "done"
	ReviewFailed  ReviewStatus = "failed"
)

// Review modes: what the review was made from.
const (
	ReviewModeFull      = "full"
	ReviewModeCardOnly  = "card_only"
	ReviewModeRulesOnly = "rules_only"
)

type Review struct {
	ID            string
	AppointmentID string
	ClinicID      string
	RequestedBy   string
	Status        ReviewStatus
	Progress      int
	CardHash      string
	PromptVersion string
	Model         string
	Mode          string
	// Result is {"items": [...]}; nil until the review is done.
	Result     json.RawMessage
	Error      string
	CreatedAt  time.Time
	StartedAt  *time.Time
	FinishedAt *time.Time
}

const reviewColumns = `id, appointment_id, clinic_id, requested_by, status, progress, card_hash, prompt_version, model, mode,
	result, error, created_at, started_at, finished_at`

func scanReview(row pgx.Row) (Review, error) {
	var r Review
	var status string
	err := row.Scan(&r.ID, &r.AppointmentID, &r.ClinicID, &r.RequestedBy, &status, &r.Progress, &r.CardHash,
		&r.PromptVersion, &r.Model, &r.Mode, &r.Result, &r.Error, &r.CreatedAt, &r.StartedAt, &r.FinishedAt)
	if err != nil {
		return Review{}, mapErr(err)
	}
	r.Status = ReviewStatus(status)
	return r, nil
}

// NewReview is what a request for a review records.
type NewReview struct {
	AppointmentID string
	ClinicID      string
	UserID        string
	CardHash      string
	PromptVersion string
	Model         string
}

// CreateReview queues a review. An appointment has at most one active review:
// when there already is one it is returned and created is false, so pressing the
// button twice does not run the model twice.
func (s *DB) CreateReview(ctx context.Context, n NewReview) (review Review, created bool, err error) {
	if !validID(n.AppointmentID) || !validID(n.ClinicID) || !validID(n.UserID) {
		return Review{}, false, ErrNotFound
	}
	// The active review may finish between the insert refusing and the lookup;
	// one more round then inserts.
	for range 2 {
		review, err = scanReview(s.pool.QueryRow(ctx,
			`INSERT INTO card_reviews (appointment_id, clinic_id, requested_by, status, card_hash, prompt_version, model)
			 VALUES ($1, $2, $3, $4, $5, $6, $7)
			 ON CONFLICT (appointment_id) WHERE status IN ('queued', 'running') DO NOTHING
			 RETURNING `+reviewColumns,
			n.AppointmentID, n.ClinicID, n.UserID, string(ReviewQueued), n.CardHash, n.PromptVersion, n.Model))
		if err == nil {
			return review, true, nil
		}
		if !errors.Is(err, ErrNotFound) {
			return Review{}, false, err
		}
		// Somebody else's request is already queued or running.
		review, err = scanReview(s.pool.QueryRow(ctx,
			`SELECT `+reviewColumns+` FROM card_reviews WHERE appointment_id = $1 AND status IN ('queued', 'running')`,
			n.AppointmentID))
		if !errors.Is(err, ErrNotFound) {
			return review, false, err
		}
	}
	return Review{}, false, err
}

// LatestReview is the appointment's newest review. ErrNotFound when it has none.
func (s *DB) LatestReview(ctx context.Context, appointmentID string) (Review, error) {
	if !validID(appointmentID) {
		return Review{}, ErrNotFound
	}
	return scanReview(s.pool.QueryRow(ctx,
		`SELECT `+reviewColumns+` FROM card_reviews WHERE appointment_id = $1 ORDER BY created_at DESC, id DESC LIMIT 1`,
		appointmentID))
}

// NextReview takes the oldest queued review and marks it running. ErrNotFound
// means there is nothing to do.
func (s *DB) NextReview(ctx context.Context) (Review, error) {
	return scanReview(s.pool.QueryRow(ctx,
		`UPDATE card_reviews SET status = $1, started_at = COALESCE(started_at, now())
		 WHERE id = (SELECT id FROM card_reviews WHERE status = $2 ORDER BY created_at, id LIMIT 1 FOR UPDATE SKIP LOCKED)
		 RETURNING `+reviewColumns,
		string(ReviewRunning), string(ReviewQueued)))
}

// ReviewProgress only moves the bar forward.
func (s *DB) ReviewProgress(ctx context.Context, id string, progress int) error {
	return s.exec(ctx, `UPDATE card_reviews SET progress = GREATEST(progress, $2::smallint) WHERE id = $1`, id, progress)
}

// RequeueReview puts a running review back in the queue, for when the LLM is
// unavailable.
func (s *DB) RequeueReview(ctx context.Context, id string) error {
	return s.exec(ctx, `UPDATE card_reviews SET status = $2, progress = 0 WHERE id = $1`, id, string(ReviewQueued))
}

// ResetInterruptedReviews queues the reviews a restart cut off.
func (s *DB) ResetInterruptedReviews(ctx context.Context) (int64, error) {
	tag, err := s.pool.Exec(ctx,
		`UPDATE card_reviews SET status = $1, progress = 0 WHERE status = $2`,
		string(ReviewQueued), string(ReviewRunning))
	return tag.RowsAffected(), err
}

// FinishReview stores the result. cardHash is the card the review really
// looked at: the doctor may have edited it between the request and the run.
// message is a note for the doctor (say, that the LLM was unavailable).
func (s *DB) FinishReview(ctx context.Context, id, cardHash, mode string, result json.RawMessage, message string) error {
	return s.exec(ctx,
		`UPDATE card_reviews SET status = $2, progress = 100, card_hash = $3, mode = $4, result = $5, error = $6, finished_at = now()
		 WHERE id = $1`,
		id, string(ReviewDone), cardHash, mode, nullJSON(result), message)
}

func (s *DB) FailReview(ctx context.Context, id, message string) error {
	return s.exec(ctx,
		`UPDATE card_reviews SET status = $2, error = $3, finished_at = now() WHERE id = $1`,
		id, string(ReviewFailed), message)
}
