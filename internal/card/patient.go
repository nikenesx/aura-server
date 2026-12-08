package card

import (
	"fmt"
	"strings"
	"time"
)

// OriginPatient marks a card field filled from the patient's record, not from
// the conversation. Such a field has no phrase sources. Cards made before
// patients were Aura's own say "vetmanager" instead.
const OriginPatient = "patient"

// Patient is the header of a patient: what the clinic's record says about the
// animal. It is stored with the appointment as a snapshot, so the card keeps
// saying what the record said at the time of the visit. Together with the
// History it is all the model sees of the record.
type Patient struct {
	// ID is the Aura patient.
	ID      string `json:"patient_id,omitempty"`
	Name    string `json:"name,omitempty"`
	Species string `json:"species,omitempty"`
	Breed   string `json:"breed,omitempty"`
	// Sex is VetManager's own value: "male", "female".
	Sex       string `json:"sex,omitempty"`
	OwnerName string `json:"owner_name,omitempty"`
	// Birthday is "2006-01-02", empty when unknown.
	Birthday string `json:"birthday,omitempty"`
	// At is the moment of the visit, for working out the age. Not stored.
	At time.Time `json:"-"`
	// History is the patient's earlier appointments the model may use as
	// background. It is kept apart (the appointment's history column), not in
	// the snapshot.
	History *History `json:"-"`
}

// ApplyPatient writes the patient's header over the card's header fields:
// what the clinic's record says is more reliable than what speech recognition
// heard. Fields the record leaves empty are not touched.
func ApplyPatient(c *Card, p *Patient) {
	if c == nil || p == nil {
		return
	}
	at := p.At
	if at.IsZero() {
		at = time.Now()
	}
	var age string
	if t, err := time.Parse("2006-01-02", p.Birthday); err == nil {
		age = AgeAt(t, at)
	}
	values := map[string]string{
		"owner_name": p.OwnerName,
		"pet_name":   p.Name,
		"species":    p.Species,
		"breed":      p.Breed,
		"sex":        SexTitle(p.Sex),
		"age":        age,
	}
	for si := range c.Sections {
		for fi := range c.Sections[si].Fields {
			f := &c.Sections[si].Fields[fi]
			if v := strings.TrimSpace(values[f.Key]); v != "" && !f.List {
				f.Value, f.Sources, f.Origin = &v, nil, OriginPatient
			}
		}
	}
	if !c.TextEdited {
		c.Text = render(c)
	}
}

// SexTitle writes VetManager's sex the way the printed card does.
func SexTitle(vm string) string {
	switch strings.ToLower(strings.TrimSpace(vm)) {
	case "male":
		return "М"
	case "female":
		return "Ж"
	}
	return ""
}

// AgeAt is the age on a given day in the clinic's usual words: "5 дн.",
// "3 нед.", "9 мес.", "1 год", "5 лет". Empty when the birthday is after the day.
func AgeAt(birthday, at time.Time) string {
	if at.Before(birthday) {
		return ""
	}
	y1, m1, d1 := birthday.Date()
	y2, m2, d2 := at.Date()
	months := (y2-y1)*12 + int(m2-m1)
	if d2 < d1 {
		months--
	}
	switch {
	case months < 1:
		days := int(at.Sub(birthday).Hours() / 24)
		if days < 7 {
			return fmt.Sprintf("%d дн.", days)
		}
		return fmt.Sprintf("%d нед.", days/7)
	case months < 12:
		return fmt.Sprintf("%d мес.", months)
	}
	years := months / 12
	return fmt.Sprintf("%d %s", years, yearsWord(years))
}

func yearsWord(n int) string {
	switch {
	case n%100 >= 11 && n%100 <= 14:
		return "лет"
	case n%10 == 1:
		return "год"
	case n%10 >= 2 && n%10 <= 4:
		return "года"
	}
	return "лет"
}

// PatientHeader is the patient's header as the model is told it. Other
// prompts that look at an appointment (the card review) use it too, so that
// whatever else the clinic's record holds never reaches the model.
func PatientHeader(p *Patient) string { return patientPrompt(p) }

// patientPrompt tells the model what the clinic's record says, so it can
// recognise the pet's name and the owner's in the transcript. It carries the
// header only; the earlier appointments are a separate block (HistoryPrompt).
func patientPrompt(p *Patient) string {
	if p == nil {
		return ""
	}
	if strings.TrimSpace(p.Name+p.Species+p.Breed+p.OwnerName) == "" {
		return ""
	}
	var b strings.Builder
	b.WriteString("Данные пациента из карточки клиники (это не часть разговора; не ссылайся на них в sources, они нужны, чтобы правильно понять кличку и имена в расшифровке):")
	for _, kv := range [][2]string{
		{"кличка", p.Name}, {"вид", p.Species}, {"порода", p.Breed}, {"владелец", p.OwnerName},
	} {
		if strings.TrimSpace(kv[1]) != "" {
			fmt.Fprintf(&b, " %s — %s;", kv[0], strings.TrimSpace(kv[1]))
		}
	}
	b.WriteString("\n\n")
	return b.String()
}
