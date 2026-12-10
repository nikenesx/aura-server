// Package alerts watches the servers and the appointments and tells the
// operator in Telegram when something needs them: a server down, an
// appointment that failed or got stuck. It also sends a daily summary. Without
// Telegram it still runs, and the admin dashboard shows what it noticed.
package alerts

import (
	"context"
	"fmt"
	"log/slog"
	"strings"
	"sync"
	"time"

	"github.com/nikenesx/aura-server/internal/health"
	"github.com/nikenesx/aura-server/internal/store"
)

const (
	// A server must be down this long before it is reported: ASR may not
	// answer for a minute while it is busy, and a restart takes a while.
	downFor = 5 * time.Minute
	// A problem that lasts is repeated this often.
	repeatEvery = 30 * time.Minute
	// An appointment in the pipeline that has not moved for this long is stuck.
	stuckAfter = 30 * time.Minute
	// At most this many failures are spelled out in one check.
	maxFailuresListed = 5
	// The daily summary goes out at this hour, Moscow time.
	summaryHour = 20
	keepEvents  = 30
)

type Notifier interface {
	Notify(ctx context.Context, text string) error
}

type DB interface {
	FailedSince(ctx context.Context, since time.Time) ([]store.AlertAppointment, error)
	StuckSince(ctx context.Context, since time.Time) ([]store.AlertAppointment, error)
	DaySummary(ctx context.Context, at time.Time) (store.DaySummary, error)
}

// Event is something the monitor noticed, newest first on the dashboard.
type Event struct {
	At   time.Time `json:"at"`
	Kind string    `json:"kind"` // problem, resolved, failure, summary
	Text string    `json:"text"`
	// Sent is false when there is no Telegram or it did not take the message.
	Sent bool `json:"sent"`
}

type problem struct {
	since    time.Time
	notified time.Time
}

type Monitor struct {
	db     DB
	check  func(context.Context) health.Status
	notify Notifier // nil: dashboard only
	now    func() time.Time
	loc    *time.Location

	mu          sync.Mutex
	events      []Event
	problems    map[string]*problem
	lastFailure time.Time
	lastSummary string // the day (YYYY-MM-DD) the summary was sent for
}

// NewMonitor watches db and the health check; notify may be nil.
func NewMonitor(db DB, check func(context.Context) health.Status, notify Notifier) *Monitor {
	loc, err := time.LoadLocation(store.MetricsTZ)
	if err != nil {
		loc = time.FixedZone("MSK", 3*60*60)
	}
	m := &Monitor{db: db, check: check, notify: notify, now: time.Now, loc: loc, problems: map[string]*problem{}}
	m.lastFailure = m.now()
	// A restart after the summary hour must not send the day's summary again.
	if t := m.now().In(loc); t.Hour() >= summaryHour {
		m.lastSummary = t.Format(time.DateOnly)
	}
	return m
}

// Events lists what the monitor noticed, newest first.
func (m *Monitor) Events() []Event {
	m.mu.Lock()
	defer m.mu.Unlock()
	out := make([]Event, len(m.events))
	for i, e := range m.events {
		out[len(m.events)-1-i] = e
	}
	return out
}

// Run checks once a minute until ctx ends.
func (m *Monitor) Run(ctx context.Context) {
	ticker := time.NewTicker(time.Minute)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			m.Tick(ctx)
		}
	}
}

// Tick runs every check once.
func (m *Monitor) Tick(ctx context.Context) {
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	m.checkServers(ctx)
	m.checkFailures(ctx)
	m.checkStuck(ctx)
	m.checkSummary(ctx)
}

var serverNames = map[string]string{
	"db":  "База данных",
	"asr": "ASR (распознавание речи, GPU)",
	"llm": "LLM (карточки, GPU)",
	"s3":  "Хранилище записей S3",
}

func (m *Monitor) checkServers(ctx context.Context) {
	if m.check == nil {
		return
	}
	st := m.check(ctx)
	for key, state := range map[string]string{"db": st.DB, "asr": st.ASR, "llm": st.LLM, "s3": st.S3} {
		m.condition(ctx, "server:"+key, state == "unavailable", downFor,
			func(d time.Duration) string {
				return fmt.Sprintf("🔴 %s не отвечает уже %s.", serverNames[key], humanDuration(d))
			},
			func(d time.Duration) string {
				return fmt.Sprintf("🟢 %s снова работает (был недоступен %s).", serverNames[key], humanDuration(d))
			})
	}
}

// condition tracks a problem that comes and goes: reported once it has lasted
// grace, repeated every repeatEvery, and its end reported if its start was.
func (m *Monitor) condition(ctx context.Context, key string, bad bool, grace time.Duration, down, up func(time.Duration) string) {
	now := m.now()
	m.mu.Lock()
	p := m.problems[key]
	if bad && p == nil {
		p = &problem{since: now}
		m.problems[key] = p
	}
	switch {
	case bad && now.Sub(p.since) >= grace && (p.notified.IsZero() || now.Sub(p.notified) >= repeatEvery):
		p.notified = now
		m.mu.Unlock()
		m.emit(ctx, "problem", down(now.Sub(p.since)))
		return
	case !bad && p != nil:
		delete(m.problems, key)
		m.mu.Unlock()
		if !p.notified.IsZero() {
			m.emit(ctx, "resolved", up(now.Sub(p.since)))
		}
		return
	}
	m.mu.Unlock()
}

func (m *Monitor) checkFailures(ctx context.Context) {
	now := m.now()
	m.mu.Lock()
	since := m.lastFailure
	m.mu.Unlock()
	failed, err := m.db.FailedSince(ctx, since)
	if err != nil {
		slog.Warn("alerts: failed appointments", "error", err)
		return
	}
	m.mu.Lock()
	m.lastFailure = now
	m.mu.Unlock()
	if len(failed) == 0 {
		return
	}
	var b strings.Builder
	fmt.Fprintf(&b, "⚠️ Приёмы с ошибкой: %d\n", len(failed))
	for i, a := range failed {
		if i == maxFailuresListed {
			fmt.Fprintf(&b, "…и ещё %d\n", len(failed)-maxFailuresListed)
			break
		}
		what, msg := "нет карточки", a.CardError
		if a.Status == store.StatusFailed {
			what, msg = "нет расшифровки", a.Error
		}
		fmt.Fprintf(&b, "\n• %s, %s — %s\n  %s\n  id %s\n", a.ClinicName, a.UserName, what, short(msg, 300), a.ID)
	}
	m.emit(ctx, "failure", strings.TrimSpace(b.String()))
}

func (m *Monitor) checkStuck(ctx context.Context) {
	stuck, err := m.db.StuckSince(ctx, m.now().Add(-stuckAfter))
	if err != nil {
		slog.Warn("alerts: stuck appointments", "error", err)
		return
	}
	m.condition(ctx, "stuck", len(stuck) > 0, 0,
		func(time.Duration) string {
			oldest := stuck[0]
			return fmt.Sprintf("⏳ Обработка стоит: %d приём(ов) без движения дольше %s.\nСамый старый: %s, %s, статус %s, создан %s.",
				len(stuck), humanDuration(stuckAfter), oldest.ClinicName, oldest.UserName, oldest.Status,
				oldest.CreatedAt.In(m.loc).Format("02.01 15:04"))
		},
		func(d time.Duration) string {
			return fmt.Sprintf("✅ Обработка снова идёт (стояла %s).", humanDuration(d))
		})
}

func (m *Monitor) checkSummary(ctx context.Context) {
	now := m.now().In(m.loc)
	day := now.Format(time.DateOnly)
	m.mu.Lock()
	due := now.Hour() >= summaryHour && m.lastSummary != day
	m.mu.Unlock()
	if !due {
		return
	}
	d, err := m.db.DaySummary(ctx, now)
	if err != nil {
		slog.Warn("alerts: day summary", "error", err)
		return
	}
	m.mu.Lock()
	m.lastSummary = day
	m.mu.Unlock()
	text := fmt.Sprintf("📊 Итоги дня %s\nПриёмов: %d\nГотово: %d\nБез карточки: %d\nОшибка расшифровки: %d",
		now.Format("02.01"), d.Total, d.Done, d.CardFailed, d.Failed)
	if d.AvgProcessingSec > 0 {
		text += fmt.Sprintf("\nСредняя обработка: %s", humanDuration(time.Duration(d.AvgProcessingSec)*time.Second))
	}
	m.emit(ctx, "summary", text)
}

func (m *Monitor) emit(ctx context.Context, kind, text string) {
	e := Event{At: m.now().UTC(), Kind: kind, Text: text}
	if m.notify != nil {
		if err := m.notify.Notify(ctx, text); err != nil {
			slog.Warn("alerts: telegram", "kind", kind, "error", err)
		} else {
			e.Sent = true
		}
	}
	slog.Info("alert", "kind", kind, "sent", e.Sent, "text", text)
	m.mu.Lock()
	m.events = append(m.events, e)
	if len(m.events) > keepEvents {
		m.events = m.events[len(m.events)-keepEvents:]
	}
	m.mu.Unlock()
}

func humanDuration(d time.Duration) string {
	switch {
	case d < time.Minute:
		return fmt.Sprintf("%d с", int(d.Seconds()))
	case d < time.Hour:
		return fmt.Sprintf("%d мин", int(d.Minutes()))
	default:
		return fmt.Sprintf("%d ч %d мин", int(d.Hours()), int(d.Minutes())%60)
	}
}

func short(s string, n int) string {
	r := []rune(strings.TrimSpace(s))
	if len(r) <= n {
		return string(r)
	}
	return string(r[:n]) + "…"
}
