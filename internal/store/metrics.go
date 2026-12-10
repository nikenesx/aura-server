package store

import (
	"context"
	"time"
)

// MetricsTZ is the time zone the dashboard counts days in: the clinics are in Moscow.
const MetricsTZ = "Europe/Moscow"

// OnlineWithin is how recently a session must have been used for its doctor
// to count as online. The app pings every 45 seconds and a session is written
// at most once a minute, so a doctor with the app open is never older than
// about two minutes.
const OnlineWithin = 3 * time.Minute

// MetricsSummary counts appointments across all clinics.
type MetricsSummary struct {
	Today, Week, Total int
	DoneToday          int
	FailedToday        int
	// CardFailedToday are today's appointments with a transcript but no card.
	CardFailedToday int
	// Processing: in the queue or being worked on now; Uploading: still being sent.
	Queued, Processing, Uploading int
	// OldestQueuedAt is when the longest waiting appointment was created; nil when none.
	OldestQueuedAt *time.Time
	// Averages over the last 7 days, in seconds; 0 when there is nothing to average.
	AvgRecordingSec  float64
	AvgProcessingSec float64
	// AvgUploadDelaySec is how long after the recording the upload started.
	AvgUploadDelaySec float64
	LastAppointmentAt *time.Time
	OnlineUsers       int
}

// MetricsDay is one day of the activity chart.
type MetricsDay struct {
	Day    string // YYYY-MM-DD in MetricsTZ
	Done   int
	Failed int
	Total  int
}

type MetricsClinic struct {
	ID                string
	Name              string
	Archived          bool
	Users             int
	Week              int
	Total             int
	LastAppointmentAt *time.Time
	VetManager        bool
}

type MetricsUser struct {
	ID                string
	ClinicName        string
	Name              string
	Username          string
	Role              string
	Active            bool
	LastLoginAt       *time.Time
	LastSeenAt        *time.Time
	AppVersion        string
	Platform          string
	Online            bool
	Week              int
	LastAppointmentAt *time.Time
}

// MetricsAppointment is a row of the activity feed: metadata only, never the
// transcript or the card.
type MetricsAppointment struct {
	ID            string
	CreatedAt     time.Time
	RecordedAt    *time.Time
	FinishedAt    *time.Time
	ProcessingSec *float64
	ClinicName    string
	UserName      string
	Status        Status
	Progress      int
	DurationSec   float64
	AudioBytes    int64
	Error         string
	CardError     string
}

// Metrics is everything the admin dashboard shows from the database.
type Metrics struct {
	Summary      MetricsSummary
	Days         []MetricsDay
	Clinics      []MetricsClinic
	Users        []MetricsUser
	Appointments []MetricsAppointment
}

// Metrics reads the dashboard in one repeatable-read snapshot, so the numbers
// on the page agree with each other.
func (s *DB) Metrics(ctx context.Context, days, feed int) (Metrics, error) {
	var m Metrics
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return m, err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	if _, err := tx.Exec(ctx, `SET TRANSACTION ISOLATION LEVEL REPEATABLE READ READ ONLY`); err != nil {
		return m, err
	}

	sm := &m.Summary
	err = tx.QueryRow(ctx, `
		WITH bounds AS (SELECT date_trunc('day', now() AT TIME ZONE $1) AT TIME ZONE $1 AS today)
		SELECT
		  count(*) FILTER (WHERE a.created_at >= b.today AND a.status <> 'uploading'),
		  count(*) FILTER (WHERE a.created_at >= now() - interval '7 days' AND a.status <> 'uploading'),
		  count(*) FILTER (WHERE a.status <> 'uploading'),
		  count(*) FILTER (WHERE a.created_at >= b.today AND a.status = 'done' AND a.card_error = ''),
		  count(*) FILTER (WHERE a.created_at >= b.today AND a.status = 'failed'),
		  count(*) FILTER (WHERE a.created_at >= b.today AND a.status = 'done' AND a.card_error <> ''),
		  count(*) FILTER (WHERE a.status = 'queued'),
		  count(*) FILTER (WHERE a.status IN ('transcribing', 'roles', 'writing_card')),
		  count(*) FILTER (WHERE a.status = 'uploading'),
		  min(a.created_at) FILTER (WHERE a.status = 'queued'),
		  COALESCE(avg(a.duration_sec) FILTER (WHERE a.created_at >= now() - interval '7 days' AND a.duration_sec > 0), 0),
		  COALESCE(avg(extract(epoch FROM a.finished_at - a.processing_started_at))
		    FILTER (WHERE a.created_at >= now() - interval '7 days' AND a.finished_at IS NOT NULL
		              AND a.processing_started_at IS NOT NULL), 0),
		  COALESCE(avg(extract(epoch FROM a.created_at - a.recorded_at))
		    FILTER (WHERE a.created_at >= now() - interval '7 days' AND a.recorded_at IS NOT NULL), 0),
		  max(a.created_at) FILTER (WHERE a.status <> 'uploading')
		FROM bounds b LEFT JOIN appointments a ON true
		GROUP BY b.today`, MetricsTZ).Scan(
		&sm.Today, &sm.Week, &sm.Total, &sm.DoneToday, &sm.FailedToday, &sm.CardFailedToday,
		&sm.Queued, &sm.Processing, &sm.Uploading, &sm.OldestQueuedAt,
		&sm.AvgRecordingSec, &sm.AvgProcessingSec, &sm.AvgUploadDelaySec, &sm.LastAppointmentAt)
	if err != nil {
		return m, err
	}
	err = tx.QueryRow(ctx,
		`SELECT count(DISTINCT user_id) FROM sessions WHERE last_seen_at > now() - $1 * interval '1 second'`,
		OnlineWithin.Seconds()).Scan(&sm.OnlineUsers)
	if err != nil {
		return m, err
	}

	rows, err := tx.Query(ctx, `
		SELECT to_char(d, 'YYYY-MM-DD'),
		       count(a.id) FILTER (WHERE a.status = 'done' AND a.card_error = ''),
		       count(a.id) FILTER (WHERE a.status = 'failed' OR a.card_error <> ''),
		       count(a.id)
		FROM generate_series(date_trunc('day', now() AT TIME ZONE $1) - ($2 - 1) * interval '1 day',
		                     date_trunc('day', now() AT TIME ZONE $1), interval '1 day') d
		LEFT JOIN appointments a ON a.status <> 'uploading'
		  AND a.created_at >= d AT TIME ZONE $1 AND a.created_at < (d + interval '1 day') AT TIME ZONE $1
		GROUP BY d ORDER BY d`, MetricsTZ, days)
	if err != nil {
		return m, err
	}
	for rows.Next() {
		var d MetricsDay
		if err := rows.Scan(&d.Day, &d.Done, &d.Failed, &d.Total); err != nil {
			rows.Close()
			return m, err
		}
		m.Days = append(m.Days, d)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return m, err
	}

	rows, err = tx.Query(ctx, `
		SELECT c.id, c.name, c.archived_at IS NOT NULL,
		       (SELECT count(*) FROM users u WHERE u.clinic_id = c.id AND u.is_active),
		       count(a.id) FILTER (WHERE a.created_at >= now() - interval '7 days'),
		       count(a.id), max(a.created_at),
		       EXISTS (SELECT 1 FROM clinic_integrations i WHERE i.clinic_id = c.id AND i.enabled)
		         OR EXISTS (SELECT 1 FROM user_integrations ui JOIN users u ON u.id = ui.user_id
		                    WHERE u.clinic_id = c.id AND ui.enabled)
		FROM clinics c LEFT JOIN appointments a ON a.clinic_id = c.id AND a.status <> 'uploading'
		GROUP BY c.id ORDER BY c.archived_at IS NOT NULL, max(a.created_at) DESC NULLS LAST, c.name`)
	if err != nil {
		return m, err
	}
	for rows.Next() {
		var c MetricsClinic
		if err := rows.Scan(&c.ID, &c.Name, &c.Archived, &c.Users, &c.Week, &c.Total, &c.LastAppointmentAt, &c.VetManager); err != nil {
			rows.Close()
			return m, err
		}
		m.Clinics = append(m.Clinics, c)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return m, err
	}

	rows, err = tx.Query(ctx, `
		SELECT u.id, c.name, `+userDisplayName+`, u.username::text, u.role, u.is_active, u.last_login_at,
		       s.last_seen_at, COALESCE(s.app_version, ''), COALESCE(s.platform, ''),
		       COALESCE(s.last_seen_at > now() - $1 * interval '1 second', false),
		       (SELECT count(*) FROM appointments a WHERE a.user_id = u.id AND a.status <> 'uploading'
		          AND a.created_at >= now() - interval '7 days'),
		       (SELECT max(a.created_at) FROM appointments a WHERE a.user_id = u.id AND a.status <> 'uploading')
		FROM users u JOIN clinics c ON c.id = u.clinic_id
		LEFT JOIN LATERAL (SELECT last_seen_at, app_version, platform FROM sessions
		                   WHERE user_id = u.id ORDER BY last_seen_at DESC LIMIT 1) s ON true
		ORDER BY s.last_seen_at DESC NULLS LAST, c.name, u.username`, OnlineWithin.Seconds())
	if err != nil {
		return m, err
	}
	for rows.Next() {
		var u MetricsUser
		if err := rows.Scan(&u.ID, &u.ClinicName, &u.Name, &u.Username, &u.Role, &u.Active, &u.LastLoginAt,
			&u.LastSeenAt, &u.AppVersion, &u.Platform, &u.Online, &u.Week, &u.LastAppointmentAt); err != nil {
			rows.Close()
			return m, err
		}
		m.Users = append(m.Users, u)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return m, err
	}

	rows, err = tx.Query(ctx, `
		SELECT a.id, a.created_at, a.recorded_at, a.finished_at,
		       extract(epoch FROM a.finished_at - a.processing_started_at)::float8,
		       c.name, `+userDisplayName+`, a.status, a.progress, COALESCE(a.duration_sec, 0), a.audio_bytes,
		       a.error, a.card_error
		FROM appointments a JOIN clinics c ON c.id = a.clinic_id JOIN users u ON u.id = a.user_id
		ORDER BY a.created_at DESC LIMIT $1`, feed)
	if err != nil {
		return m, err
	}
	for rows.Next() {
		var a MetricsAppointment
		var status string
		if err := rows.Scan(&a.ID, &a.CreatedAt, &a.RecordedAt, &a.FinishedAt, &a.ProcessingSec, &a.ClinicName,
			&a.UserName, &status, &a.Progress, &a.DurationSec, &a.AudioBytes, &a.Error, &a.CardError); err != nil {
			rows.Close()
			return m, err
		}
		a.Status = Status(status)
		m.Appointments = append(m.Appointments, a)
	}
	rows.Close()
	return m, rows.Err()
}

// userDisplayName is "Фамилия Имя" when set, the display name otherwise.
const userDisplayName = `COALESCE(NULLIF(trim(concat_ws(' ', NULLIF(u.last_name, ''), NULLIF(u.first_name, ''))), ''), u.display_name)`

// AlertAppointment is an appointment the alerts speak about.
type AlertAppointment struct {
	ID         string
	ClinicName string
	UserName   string
	Status     Status
	Error      string
	CardError  string
	CreatedAt  time.Time
	UpdatedAt  time.Time
}

// FailedSince lists appointments that failed, or got no card, after since.
func (s *DB) FailedSince(ctx context.Context, since time.Time) ([]AlertAppointment, error) {
	return s.alertAppointments(ctx,
		`a.finished_at > $1 AND (a.status = 'failed' OR a.card_error <> '')`, since)
}

// StuckSince lists appointments in the pipeline that were created before
// since and have not moved since then.
func (s *DB) StuckSince(ctx context.Context, since time.Time) ([]AlertAppointment, error) {
	return s.alertAppointments(ctx,
		`a.status IN ('queued', 'transcribing', 'roles', 'writing_card') AND a.updated_at < $1`, since)
}

func (s *DB) alertAppointments(ctx context.Context, where string, arg any) ([]AlertAppointment, error) {
	rows, err := s.pool.Query(ctx, `
		SELECT a.id, c.name, `+userDisplayName+`, a.status, a.error, a.card_error, a.created_at, a.updated_at
		FROM appointments a JOIN clinics c ON c.id = a.clinic_id JOIN users u ON u.id = a.user_id
		WHERE `+where+` ORDER BY a.created_at LIMIT 20`, arg)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []AlertAppointment
	for rows.Next() {
		var a AlertAppointment
		var status string
		if err := rows.Scan(&a.ID, &a.ClinicName, &a.UserName, &status, &a.Error, &a.CardError, &a.CreatedAt, &a.UpdatedAt); err != nil {
			return nil, err
		}
		a.Status = Status(status)
		out = append(out, a)
	}
	return out, rows.Err()
}

// DaySummary counts the appointments of the day that holds at, in MetricsTZ.
type DaySummary struct {
	Total, Done, Failed, CardFailed int
	AvgProcessingSec                float64
}

func (s *DB) DaySummary(ctx context.Context, at time.Time) (DaySummary, error) {
	var d DaySummary
	err := s.pool.QueryRow(ctx, `
		WITH b AS (SELECT date_trunc('day', $1::timestamptz AT TIME ZONE $2) AT TIME ZONE $2 AS start)
		SELECT count(*),
		       count(*) FILTER (WHERE a.status = 'done' AND a.card_error = ''),
		       count(*) FILTER (WHERE a.status = 'failed'),
		       count(*) FILTER (WHERE a.status = 'done' AND a.card_error <> ''),
		       COALESCE(avg(extract(epoch FROM a.finished_at - a.processing_started_at))
		         FILTER (WHERE a.finished_at IS NOT NULL AND a.processing_started_at IS NOT NULL), 0)
		FROM b JOIN appointments a ON a.created_at >= b.start AND a.created_at < b.start + interval '1 day'
		WHERE a.status <> 'uploading'`, at, MetricsTZ).Scan(&d.Total, &d.Done, &d.Failed, &d.CardFailed, &d.AvgProcessingSec)
	return d, err
}
