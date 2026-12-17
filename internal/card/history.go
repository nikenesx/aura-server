package card

import (
	"fmt"
	"strings"
	"time"
	"unicode/utf8"
)

// Sources of a history item.
const (
	HistoryAura       = "aura"       // an appointment recorded in Aura
	HistoryVetManager = "vetmanager" // a medical card from the clinic's VetManager
)

// HistoryItem is what is kept of one earlier appointment of the patient. It is
// a digest for the model and the doctor, never the whole record.
type HistoryItem struct {
	Source string    `json:"source"`
	At     time.Time `json:"at"`
	// AppointmentID is the Aura appointment, so the app can open it.
	AppointmentID   string   `json:"appointment_id,omitempty"`
	Complaints      string   `json:"complaints,omitempty"`
	Diagnosis       string   `json:"diagnosis,omitempty"`
	Weight          string   `json:"weight,omitempty"`
	Recommendations []string `json:"recommendations,omitempty"`
	// Note is free text from VetManager that does not fit the fields above.
	Note string `json:"note,omitempty"`
}

// History is the patient's earlier appointments, newest first.
type History struct {
	Items []HistoryItem `json:"items"`
	// Partial says a source could not be read, so the list may be incomplete.
	Partial bool `json:"partial,omitempty"`
}

// Empty reports whether there is nothing to show.
func (h *History) Empty() bool { return h == nil || len(h.Items) == 0 }

// Digest limits for one item: a long record must not crowd out the transcript.
const (
	maxHistoryField = 300
	maxHistoryRecs  = 6
	maxHistoryNote  = 400
)

// HistoryFromCard digests a stored card into a history item. The card is what
// the doctor last saw, edits included.
func HistoryFromCard(c *Card, id string, at time.Time) HistoryItem {
	it := HistoryItem{Source: HistoryAura, At: at, AppointmentID: id}
	if c == nil {
		return it
	}
	it.Note = Shorten(c.editedNotes(), maxHistoryNote)
	c = c.Effective()
	for _, s := range c.Sections {
		for _, f := range s.Fields {
			switch {
			case f.Key == "recommendations":
				for _, r := range f.Items {
					if len(it.Recommendations) == maxHistoryRecs {
						break
					}
					if t := Shorten(r.Text, maxHistoryField); t != "" {
						it.Recommendations = append(it.Recommendations, t)
					}
				}
			case f.Value == nil:
			case f.Key == "complaints":
				it.Complaints = Shorten(*f.Value, maxHistoryField)
			case f.Key == "diagnosis":
				it.Diagnosis = Shorten(*f.Value, maxHistoryField)
			case f.Key == "weight":
				it.Weight = Shorten(*f.Value, 40)
			}
		}
	}
	return it
}

// Shorten collapses whitespace and cuts s to at most n characters.
func Shorten(s string, n int) string {
	s = strings.Join(strings.Fields(s), " ")
	if utf8.RuneCountInString(s) <= n {
		return s
	}
	return strings.TrimSpace(string([]rune(s)[:n-1])) + "…"
}

// Size is the length of the item as the model reads it, in characters.
func (it HistoryItem) Size() int { return utf8.RuneCountInString(it.Line()) }

// Line is the item as one paragraph of a prompt.
func (it HistoryItem) Line() string {
	src := "приём в Aura"
	if it.Source == HistoryVetManager {
		src = "медкарта ВетМенеджера"
	}
	parts := []string{fmt.Sprintf("%s (%s)", it.At.Format("02.01.2006"), src)}
	add := func(title, v string) {
		if v != "" {
			parts = append(parts, title+": "+v)
		}
	}
	add("жалобы", it.Complaints)
	add("диагноз", it.Diagnosis)
	add("вес", it.Weight)
	if len(it.Recommendations) > 0 {
		add("назначения", strings.Join(it.Recommendations, "; "))
	}
	add("заметка", Shorten(it.Note, maxHistoryNote))
	return strings.Join(parts, " — ")
}

// HistoryLines lays the history out for a prompt, one appointment a line,
// newest first. Empty when there is none.
func HistoryLines(h *History) string {
	if h.Empty() {
		return ""
	}
	var b strings.Builder
	for _, it := range h.Items {
		b.WriteString("- ")
		b.WriteString(it.Line())
		b.WriteByte('\n')
	}
	return b.String()
}

// RecentWeight is the weight written at an earlier appointment no more than
// maxAge before at, "" when none was.
func (h *History) RecentWeight(at time.Time, maxAge time.Duration) string {
	if h.Empty() {
		return ""
	}
	for _, it := range h.Items {
		if it.Weight != "" && !it.At.After(at) && at.Sub(it.At) <= maxAge {
			return it.Weight
		}
	}
	return ""
}

// before is the history without this very visit: the clinic's record of the day
// is being written while the appointment is recorded, and a model that sees it
// copies it into the card as if it had been said. An appointment in Aura on the
// same day is a real earlier one and stays.
func (h *History) before(at time.Time) *History {
	if h.Empty() || at.IsZero() {
		return h
	}
	out := &History{Partial: h.Partial}
	for _, it := range h.Items {
		y, m, d := it.At.Date()
		ty, tm, td := at.In(it.At.Location()).Date()
		if it.Source == HistoryVetManager && (y == ty && m == tm && d == td || it.At.After(at)) {
			continue
		}
		out.Items = append(out.Items, it)
	}
	return out
}

// historyPrompt gives the model the earlier appointments as background for
// the card. They are a reference for what the doctor and the owner leave
// unsaid ("the same course as last time"), never a source of the card's
// values: whatever is not said at this appointment stays out of the card.
func historyPrompt(h *History) string {
	if h.Empty() {
		return ""
	}
	return "Прошлые приёмы этого пациента (справка, это не часть сегодняшнего разговора). " +
		"Они нужны только для того, чтобы понять отсылки вроде «продолжаем ту же схему» или «как в прошлый раз». " +
		"Ничего из них не переноси в поля карты и не ссылайся на них в sources: в карту попадает только то, что сказано на этом приёме.\n" +
		HistoryLines(h) + "\n"
}
