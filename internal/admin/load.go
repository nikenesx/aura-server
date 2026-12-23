package admin

import (
	"context"
	"log/slog"
	"math"
	"net/http"
	"time"

	"github.com/nikenesx/aura-server/internal/gpustats"
	"github.com/nikenesx/aura-server/internal/httpx"
	"github.com/nikenesx/aura-server/internal/store"
)

// Load window: totals over loadDays, hour by hour over loadHourDays.
const (
	loadDays     = 30
	loadHourDays = 7
	// visitMin is the appointment the capacity is given for, in recorded minutes.
	visitMin = 30
	// targetBusy is how busy the GPU may be in an hour before the
	// appointments of that hour start waiting for each other noticeably:
	// past it the queue grows fast.
	targetBusy = 0.6
)

type LoadSource interface {
	Load(ctx context.Context, days, hourDays int) (store.Load, error)
}

type stageView struct {
	Stage          string  `json:"stage"`
	Runs           int     `json:"runs"`
	Failed         int     `json:"failed"`
	AvgSec         float64 `json:"avg_sec"`
	P90Sec         float64 `json:"p90_sec"`
	MaxSec         float64 `json:"max_sec"`
	AvgWaitSec     float64 `json:"avg_wait_sec"`
	P90WaitSec     float64 `json:"p90_wait_sec"`
	MaxWaitSec     float64 `json:"max_wait_sec"`
	AvgAudioSec    float64 `json:"avg_audio_sec"`
	SecPerAudioMin float64 `json:"sec_per_audio_min"`
}

type hourView struct {
	Hour         string  `json:"hour"` // Moscow time, "2006-01-02T15:00"
	Appointments int     `json:"appointments"`
	AudioMin     float64 `json:"audio_min"`
	TranscribeS  float64 `json:"transcribe_s"`
	CardS        float64 `json:"card_s"`
	ReviewS      float64 `json:"review_s"`
	BusyS        float64 `json:"busy_s"`
	MaxWaitSec   float64 `json:"max_wait_sec"`
}

type hourOfDayView struct {
	Hour        int     `json:"hour"`
	Days        int     `json:"days"`
	AvgBusyS    float64 `json:"avg_busy_s"`
	MaxBusyS    float64 `json:"max_busy_s"`
	MaxAppts    int     `json:"max_appts"`
	AvgAudioMin float64 `json:"avg_audio_min"`
}

type clinicLoadView struct {
	Name         string  `json:"name"`
	Appointments int     `json:"appointments"`
	AudioMin     float64 `json:"audio_min"`
	WorkS        float64 `json:"work_s"`
	PeakHourAppt int     `json:"peak_hour_appts"`
	ActiveDays   int     `json:"active_days"`
}

// capacityView is what the server could take, worked out from how long the GPU
// was busy per recorded minute. The time counts once when a recording is
// transcribed while a card is made: a load test on 2026-12-23 showed that the
// two slow each other down, so neither stage alone tells the limit.
type capacityView struct {
	Known bool `json:"known"`
	// VisitMin is the length of the appointment the figures are for: real ones
	// vary, and a few short tests would make the server look faster than it is.
	VisitMin float64 `json:"visit_min"`
	// VisitSec is how long the GPU works on such an appointment.
	VisitSec float64 `json:"visit_sec"`
	// MaxPerHour is appointments an hour with the GPU busy all the time;
	// PerHour at targetBusy, where waits stay short.
	MaxPerHour float64 `json:"max_per_hour"`
	PerHour    float64 `json:"per_hour"`
	// AudioMinPerHour is recorded minutes an hour at targetBusy.
	AudioMinPerHour float64 `json:"audio_min_per_hour"`
	TargetBusy      float64 `json:"target_busy"`
	// PeakBusy is the busiest hour of the last days, 0..1, and when it was.
	PeakBusy float64 `json:"peak_busy"`
	PeakHour string  `json:"peak_hour"`
	// Headroom is how many times the busiest hour's load fits under targetBusy.
	Headroom float64 `json:"headroom"`
}

type loadView struct {
	GeneratedAt time.Time         `json:"generated_at"`
	Days        int               `json:"days"`
	HourDays    int               `json:"hour_days"`
	FirstRun    *time.Time        `json:"first_run"`
	Capacity    capacityView      `json:"capacity"`
	Stages      []stageView       `json:"stages"`
	Hours       []hourView        `json:"hours"`
	HourOfDay   []hourOfDayView   `json:"hour_of_day"`
	Clinics     []clinicLoadView  `json:"clinics"`
	GPU         []gpustats.Sample `json:"gpu"`
	GPUSampling bool              `json:"gpu_sampling"`
}

func (h *Handler) load(w http.ResponseWriter, r *http.Request) {
	if h.Loads == nil {
		httpx.WriteError(w, http.StatusNotFound, "not found")
		return
	}
	l, err := h.Loads.Load(r.Context(), loadDays, loadHourDays)
	if err != nil {
		slog.Error("admin load", "error", err)
		httpx.WriteError(w, http.StatusInternalServerError, "internal error")
		return
	}
	out := loadView{
		GeneratedAt: h.now().UTC(), Days: l.Days, HourDays: loadHourDays, FirstRun: l.FirstRun,
		Stages: []stageView{}, Hours: []hourView{}, HourOfDay: []hourOfDayView{}, Clinics: []clinicLoadView{},
		GPU: []gpustats.Sample{},
	}
	for _, s := range l.Stages {
		out.Stages = append(out.Stages, stageView{
			Stage: s.Stage, Runs: s.Runs, Failed: s.Failed, AvgSec: s.AvgSec, P90Sec: s.P90Sec, MaxSec: s.MaxSec,
			AvgWaitSec: s.AvgWaitSec, P90WaitSec: s.P90WaitSec, MaxWaitSec: s.MaxWaitSec,
			AvgAudioSec: s.AvgAudio, SecPerAudioMin: s.SecPerAudioMin,
		})
	}
	for _, x := range l.Hours {
		out.Hours = append(out.Hours, hourView{
			Hour: x.Hour.Format("2006-01-02T15:04"), Appointments: x.Appointments, AudioMin: x.AudioMin,
			TranscribeS: x.TranscribeS, CardS: x.CardS, ReviewS: x.ReviewS, BusyS: x.BusyS, MaxWaitSec: x.MaxWaitSec,
		})
	}
	for _, x := range l.HourOfDay {
		out.HourOfDay = append(out.HourOfDay, hourOfDayView(x))
	}
	for _, x := range l.Clinics {
		out.Clinics = append(out.Clinics, clinicLoadView(x))
	}
	out.Capacity = capacity(l)
	if h.GPU != nil {
		out.GPUSampling = true
		out.GPU = append(out.GPU, h.GPU()...)
	}
	httpx.WriteJSON(w, http.StatusOK, out)
}

func capacity(l store.Load) capacityView {
	c := capacityView{TargetBusy: targetBusy, VisitMin: visitMin}
	if l.BusySec > 0 && l.AudioMin > 0 {
		perMin := l.BusySec / l.AudioMin
		c.Known = true
		c.VisitSec = perMin * visitMin
		c.MaxPerHour = 3600 / c.VisitSec
		c.PerHour = targetBusy * c.MaxPerHour
		c.AudioMinPerHour = targetBusy * 3600 / perMin
	}
	for _, x := range l.Hours {
		if busy := x.BusyS / 3600; busy > c.PeakBusy {
			c.PeakBusy, c.PeakHour = busy, x.Hour.Format("2006-01-02T15:04")
		}
	}
	if c.PeakBusy > 0 {
		c.Headroom = math.Round(targetBusy/c.PeakBusy*10) / 10
	}
	return c
}
