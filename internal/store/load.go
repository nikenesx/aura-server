package store

import (
	"context"
	"fmt"
	"time"
)

// Stages of work the GPU server does, as work_runs records them.
const (
	StageTranscribe = "transcribe"
	StageCard       = "card"
	StageReview     = "review"
)

// Run is one piece of work done: see migration 00012.
type Run struct {
	AppointmentID string
	ClinicID      string
	Stage         string
	OK            bool
	AudioSec      float64
	Phrases       int
	LayoutSec     float64
	ReadyAt       time.Time
	StartedAt     time.Time
	FinishedAt    time.Time
}

// RecordRun keeps a piece of work for the load dashboard.
func (s *DB) RecordRun(ctx context.Context, r Run) error {
	if r.ReadyAt.IsZero() || r.ReadyAt.After(r.StartedAt) {
		r.ReadyAt = r.StartedAt
	}
	_, err := s.pool.Exec(ctx,
		`INSERT INTO work_runs (appointment_id, clinic_id, stage, ok, audio_sec, phrases, layout_sec, ready_at, started_at, finished_at)
		 VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10)`,
		r.AppointmentID, r.ClinicID, r.Stage, r.OK, r.AudioSec, r.Phrases, r.LayoutSec, r.ReadyAt, r.StartedAt, r.FinishedAt)
	return mapErr(err)
}

// StageLoad sums up one stage over the window.
type StageLoad struct {
	Stage      string
	Runs       int
	Failed     int
	AvgSec     float64 // started to finished
	P90Sec     float64
	MaxSec     float64
	AvgWaitSec float64 // ready to started
	P90WaitSec float64
	MaxWaitSec float64
	AvgAudio   float64
	// SecPerAudioMin is the stage's time per minute of recording: what a
	// clinic's recorded minutes cost the server.
	SecPerAudioMin float64
}

// HourLoad is one clock hour (Moscow) of the recent days.
type HourLoad struct {
	Hour         time.Time
	Appointments int
	AudioMin     float64
	TranscribeS  float64
	CardS        float64
	ReviewS      float64
	MaxWaitSec   float64
}

// HourOfDay is the load by hour of the day over the whole window: when the
// clinics work, the server must keep up.
type HourOfDay struct {
	Hour        int
	Days        int // days that had any work in this hour
	AvgCardS    float64
	MaxCardS    float64
	MaxAppts    int
	AvgAudioMin float64
}

// ClinicLoad is what one clinic brings.
type ClinicLoad struct {
	Name         string
	Appointments int
	AudioMin     float64
	CardS        float64
	PeakHourAppt int
	ActiveDays   int
}

type Load struct {
	Days      int
	Stages    []StageLoad
	Hours     []HourLoad
	HourOfDay []HourOfDay
	Clinics   []ClinicLoad
	FirstRun  *time.Time
}

const loadZone = "Europe/Moscow"

// Load reads the work of the last days, hourly for the last hourDays.
func (s *DB) Load(ctx context.Context, days, hourDays int) (Load, error) {
	out := Load{Days: days}
	since := fmt.Sprintf("now() - interval '%d days'", days)

	if err := s.pool.QueryRow(ctx, `SELECT min(started_at) FROM work_runs`).Scan(&out.FirstRun); err != nil {
		return out, mapErr(err)
	}

	rows, err := s.pool.Query(ctx, `
		SELECT stage, count(*) FILTER (WHERE ok), count(*) FILTER (WHERE NOT ok),
		  COALESCE(avg(extract(epoch FROM finished_at - started_at)) FILTER (WHERE ok), 0),
		  COALESCE(percentile_cont(0.9) WITHIN GROUP (ORDER BY extract(epoch FROM finished_at - started_at)) FILTER (WHERE ok), 0),
		  COALESCE(max(extract(epoch FROM finished_at - started_at)) FILTER (WHERE ok), 0),
		  COALESCE(avg(extract(epoch FROM started_at - ready_at)), 0),
		  COALESCE(percentile_cont(0.9) WITHIN GROUP (ORDER BY extract(epoch FROM started_at - ready_at)), 0),
		  COALESCE(max(extract(epoch FROM started_at - ready_at)), 0),
		  COALESCE(avg(audio_sec) FILTER (WHERE ok), 0),
		  COALESCE(sum(extract(epoch FROM finished_at - started_at)) FILTER (WHERE ok)
		    / NULLIF(sum(audio_sec) FILTER (WHERE ok) / 60, 0), 0)
		FROM work_runs WHERE started_at >= `+since+`
		GROUP BY stage ORDER BY array_position(ARRAY['transcribe','card','review'], stage)`)
	if err != nil {
		return out, mapErr(err)
	}
	for rows.Next() {
		var l StageLoad
		if err := rows.Scan(&l.Stage, &l.Runs, &l.Failed, &l.AvgSec, &l.P90Sec, &l.MaxSec,
			&l.AvgWaitSec, &l.P90WaitSec, &l.MaxWaitSec, &l.AvgAudio, &l.SecPerAudioMin); err != nil {
			rows.Close()
			return out, mapErr(err)
		}
		out.Stages = append(out.Stages, l)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return out, mapErr(err)
	}

	// Hours with no work are filled in, so the chart shows the quiet ones too.
	rows, err = s.pool.Query(ctx, `
		WITH h AS (
		  SELECT generate_series(date_trunc('hour', (now() AT TIME ZONE $2) - make_interval(days => $1)),
		                         date_trunc('hour', now() AT TIME ZONE $2), interval '1 hour') AS hour
		), w AS (
		  SELECT date_trunc('hour', started_at AT TIME ZONE $2) AS hour, stage, ok, audio_sec,
		         extract(epoch FROM finished_at - started_at) AS busy, extract(epoch FROM started_at - ready_at) AS wait
		  FROM work_runs WHERE started_at >= now() - make_interval(days => $1 + 1)
		)
		SELECT h.hour,
		  count(w.*) FILTER (WHERE w.stage = 'transcribe' AND w.ok),
		  COALESCE(sum(w.audio_sec) FILTER (WHERE w.stage = 'transcribe' AND w.ok), 0) / 60,
		  COALESCE(sum(w.busy) FILTER (WHERE w.stage = 'transcribe'), 0),
		  COALESCE(sum(w.busy) FILTER (WHERE w.stage = 'card'), 0),
		  COALESCE(sum(w.busy) FILTER (WHERE w.stage = 'review'), 0),
		  COALESCE(max(w.wait), 0)
		FROM h LEFT JOIN w ON w.hour = h.hour
		GROUP BY h.hour ORDER BY h.hour`, hourDays, loadZone)
	if err != nil {
		return out, mapErr(err)
	}
	for rows.Next() {
		var l HourLoad
		if err := rows.Scan(&l.Hour, &l.Appointments, &l.AudioMin, &l.TranscribeS, &l.CardS, &l.ReviewS, &l.MaxWaitSec); err != nil {
			rows.Close()
			return out, mapErr(err)
		}
		out.Hours = append(out.Hours, l)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return out, mapErr(err)
	}

	rows, err = s.pool.Query(ctx, `
		WITH w AS (
		  SELECT date_trunc('hour', started_at AT TIME ZONE $1) AS hour,
		         sum(extract(epoch FROM finished_at - started_at)) FILTER (WHERE stage = 'card') AS card,
		         count(*) FILTER (WHERE stage = 'transcribe' AND ok) AS appts,
		         COALESCE(sum(audio_sec) FILTER (WHERE stage = 'transcribe' AND ok), 0) / 60 AS audio
		  FROM work_runs WHERE started_at >= `+since+`
		  GROUP BY 1
		)
		SELECT extract(hour FROM hour)::int, count(*), COALESCE(avg(card), 0), COALESCE(max(card), 0),
		       max(appts), avg(audio)
		FROM w GROUP BY 1 ORDER BY 1`, loadZone)
	if err != nil {
		return out, mapErr(err)
	}
	for rows.Next() {
		var l HourOfDay
		if err := rows.Scan(&l.Hour, &l.Days, &l.AvgCardS, &l.MaxCardS, &l.MaxAppts, &l.AvgAudioMin); err != nil {
			rows.Close()
			return out, mapErr(err)
		}
		out.HourOfDay = append(out.HourOfDay, l)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return out, mapErr(err)
	}

	rows, err = s.pool.Query(ctx, `
		WITH w AS (
		  SELECT clinic_id, date_trunc('hour', started_at AT TIME ZONE $1) AS hour, stage, ok, audio_sec,
		         extract(epoch FROM finished_at - started_at) AS busy
		  FROM work_runs WHERE started_at >= `+since+`
		), per_hour AS (
		  SELECT clinic_id, hour, count(*) FILTER (WHERE stage = 'transcribe' AND ok) AS appts FROM w GROUP BY 1, 2
		)
		SELECT c.name,
		  count(*) FILTER (WHERE w.stage = 'transcribe' AND w.ok),
		  COALESCE(sum(w.audio_sec) FILTER (WHERE w.stage = 'transcribe' AND w.ok), 0) / 60,
		  COALESCE(sum(w.busy) FILTER (WHERE w.stage = 'card'), 0),
		  (SELECT COALESCE(max(appts), 0) FROM per_hour p WHERE p.clinic_id = w.clinic_id),
		  count(DISTINCT date_trunc('day', w.hour))
		FROM w JOIN clinics c ON c.id = w.clinic_id
		GROUP BY w.clinic_id, c.name ORDER BY 2 DESC, 1`, loadZone)
	if err != nil {
		return out, mapErr(err)
	}
	defer rows.Close()
	for rows.Next() {
		var l ClinicLoad
		if err := rows.Scan(&l.Name, &l.Appointments, &l.AudioMin, &l.CardS, &l.PeakHourAppt, &l.ActiveDays); err != nil {
			return out, mapErr(err)
		}
		out.Clinics = append(out.Clinics, l)
	}
	return out, mapErr(rows.Err())
}
