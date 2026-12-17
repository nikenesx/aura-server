package review

import (
	"regexp"
	"strings"
	"time"

	"github.com/nikenesx/aura-server/internal/card"
)

// Rules are the checks that need no judgement. They run even when the LLM is
// off, and what they find is certain: the card says so.
func Rules(c *card.Card) []Item { return RulesWithHistory(c, nil, time.Time{}) }

// weightFreshness is how long a weight written at an earlier appointment still
// stands in for one not taken today.
const weightFreshness = 30 * 24 * time.Hour

// RulesWithHistory is Rules for a patient with earlier appointments: a weight
// recorded there lately is known, so the doctor is not told it is missing. at
// is the day of this appointment.
func RulesWithHistory(c *card.Card, h *card.History, at time.Time) []Item {
	if c == nil {
		return nil
	}
	var items []Item
	hasRecs := len(listItems(c, "recommendations")) > 0

	// What a card should say about the patient: the model never guesses these,
	// so an empty field means nobody said it (or nobody wrote it down).
	if !filled(c, "weight") && h.RecentWeight(at, weightFreshness) == "" {
		it := Item{
			Category: CategoryMissedQuestion, Severity: SeverityInfo, Origin: OriginRule, CardField: "weight",
			Title:  "Не записан вес животного",
			Detail: "Вес нужен, чтобы подобрать дозу. Если вы его узнавали, внесите в карту.",
		}
		if hasRecs {
			it.Severity = SeverityWarning
			it.Detail = "В карте есть назначения, но нет веса: дозы нельзя проверить. Если вы взвешивали животное, внесите вес в карту."
		}
		items = append(items, it)
	}
	if !filled(c, "age") {
		items = append(items, Item{
			Category: CategoryMissedQuestion, Severity: SeverityInfo, Origin: OriginRule, CardField: "age",
			Title:  "Не записан возраст",
			Detail: "От возраста зависят и вероятные причины жалоб, и выбор препаратов.",
		})
	}
	if !filled(c, "temperature") {
		items = append(items, Item{
			Category: CategoryMissedQuestion, Severity: SeverityInfo, Origin: OriginRule, CardField: "temperature",
			Title:  "Не записана температура",
			Detail: "Температура не попала в карту. Если вы её измеряли, внесите значение.",
		})
	}
	if !filled(c, "complaints") {
		items = append(items, Item{
			Category: CategoryMissedQuestion, Severity: SeverityInfo, Origin: OriginRule, CardField: "complaints",
			Title:  "Не записаны жалобы владельца",
			Detail: "В карте нет жалоб: с чем пришёл владелец, неясно.",
		})
	}
	if !filled(c, "diagnosis") && filled(c, "complaints") {
		items = append(items, Item{
			Category: CategoryInconsistency, Severity: SeverityInfo, Origin: OriginRule, CardField: "diagnosis",
			Title:  "Нет диагноза",
			Detail: "Жалобы записаны, а диагноза, даже предварительного, в карте нет.",
		})
	}

	// "?" is where the card's check took out a figure nobody said.
	for _, rec := range listItems(c, "recommendations") {
		if strings.Contains(rec.Text, "?") {
			items = append(items, Item{
				Category: CategoryPrescription, Severity: SeverityWarning, Origin: OriginRule, CardField: "recommendations",
				Title:   "В назначении пропуск",
				Detail:  "«" + shorten(rec.Text, 160) + "»: на месте «?» была цифра, которой на приёме не называли. Впишите, что назначили.",
				Sources: rec.Sources,
			})
		}
	}

	// What the card's check did not find in the recording: not written down, and
	// not thrown away in silence either.
	for _, d := range c.Doubts {
		items = append(items, Item{
			Category: CategoryInconsistency, Severity: SeverityWarning, Origin: OriginRule, CardField: doubtField(c, d.Text),
			Title:   "Проверьте: в карту не внесено",
			Detail:  "«" + shorten(d.Text, 160) + "»: по записи не удалось подтвердить, что это сказано о пациенте. Если верно, допишите.",
			Sources: d.Sources,
		})
	}

	// A prescription with a dose should also say how often and for how long.
	for _, rec := range listItems(c, "recommendations") {
		if !hasDose(rec.Text) {
			continue
		}
		var missing []string
		if !hasFrequency(rec.Text) {
			missing = append(missing, "кратность приёма")
		}
		if !hasDuration(rec.Text) {
			missing = append(missing, "длительность")
		}
		if len(missing) == 0 {
			continue
		}
		items = append(items, Item{
			Category: CategoryPrescription, Severity: SeverityInfo, Origin: OriginRule, CardField: "recommendations",
			Title:   "В назначении не хватает сведений",
			Detail:  "«" + shorten(rec.Text, 160) + "»: не указана " + strings.Join(missing, " и ") + ". Если вы называли её на приёме, допишите.",
			Sources: rec.Sources,
		})
	}
	return items
}

// doubtField is the field a doubt is about: its text starts with the field's title.
func doubtField(c *card.Card, text string) string {
	for _, s := range c.Sections {
		for _, f := range s.Fields {
			if strings.HasPrefix(text, f.Title+":") {
				return f.Key
			}
		}
	}
	return "recommendations"
}

// field finds a card field by key.
func field(c *card.Card, key string) *card.FieldValue {
	if c == nil {
		return nil
	}
	for si := range c.Sections {
		for fi := range c.Sections[si].Fields {
			if f := &c.Sections[si].Fields[fi]; f.Key == key {
				return f
			}
		}
	}
	return nil
}

// filled reports whether a plain field has a value, or a list field has items.
func filled(c *card.Card, key string) bool {
	f := field(c, key)
	switch {
	case f == nil:
		return false
	case f.List:
		return len(f.Items) > 0
	}
	return f.Value != nil && strings.TrimSpace(*f.Value) != ""
}

func listItems(c *card.Card, key string) []card.Item {
	if f := field(c, key); f != nil && f.List {
		return f.Items
	}
	return nil
}

// cardText is everything the card says, for checking that a number the model
// quotes is really there.
func cardText(c *card.Card) string {
	if c == nil {
		return ""
	}
	var b strings.Builder
	for _, s := range c.Sections {
		for _, f := range s.Fields {
			if f.Value != nil {
				b.WriteString(*f.Value)
				b.WriteByte('\n')
			}
			for _, it := range f.Items {
				b.WriteString(it.Text)
				b.WriteByte('\n')
			}
		}
	}
	return b.String()
}

func shorten(s string, n int) string {
	r := []rune(strings.TrimSpace(s))
	if len(r) <= n {
		return string(r)
	}
	return string(r[:n]) + "…"
}

// Go's \b only knows ASCII word characters, so Russian words are fenced with
// \P{L} (anything but a letter) instead.
const (
	before = `(?:^|[^\p{L}])`
	after  = `(?:$|[^\p{L}])`
)

var (
	// A number with a dosage unit: "0,5 мл", "10 мг/кг", "2 таб.", "1%". Grams
	// are left out: they are as often a portion of food as a dose.
	dosePattern = regexp.MustCompile(`(?i)\d+(?:[.,]\d+)?\s*(?:мг|мл|мкг|ме|ед|таб|капс|капл|шприц|ампул|%)`)
	// How often: "2 раза в день", "каждые 12 часов", "1 р/д", "утром и вечером", "однократно".
	frequencyPattern = regexp.MustCompile(`(?i)` + before + `(?:раз(?:а)?\s+в\s+(?:день|сутки|сут|неделю|\d+)|` +
		`\d+\s*(?:раз|р)\s*(?:в|/)\s*(?:день|сутки|сут|дн|нед|д)|р/д|по\s+\d+\s*час|` +
		`кажд(?:ый|ые|ую|ое|ых)|ежедневно|утром|вечером|на ночь|натощак|` +
		`однократно|разово|единоразово|(?:bid|sid|tid)` + after + `)`)
	// For how long: "7 дней", "курс", "до исчезновения симптомов", "3 недели".
	durationPattern = regexp.MustCompile(`(?i)(?:\d|\p{L}+\s)\s*(?:дн(?:я|ей|и)|недел\p{L}*|месяц\p{L}*|суток)|курс|` +
		`до\s+(?:улучшения|исчезновения|выздоровления|окончания|конца|нормализации)|однократно|разово|единоразово`)
)

func hasDose(text string) bool      { return dosePattern.MatchString(text) }
func hasFrequency(text string) bool { return frequencyPattern.MatchString(text) }
func hasDuration(text string) bool  { return durationPattern.MatchString(text) }

// Discrepancies are the card's prescriptions and findings with a number or a
// name that nobody said at the appointment: a dose of 0,005 where the doctor
// said 0,05, a drug the conversation never mentioned. The card may have been
// edited by hand since, which is why it is checked again here.
func Discrepancies(c *card.Card, lines []card.Line) []Item {
	if c == nil || len(lines) == 0 {
		return nil
	}
	var items []Item
	check := func(key, text string, sources []int) {
		nums, names := card.Unsaid(lines, text)
		if len(nums) == 0 && len(names) == 0 {
			return
		}
		var what []string
		if len(names) > 0 {
			what = append(what, strings.Join(names, ", "))
		}
		if len(nums) > 0 {
			what = append(what, strings.Join(nums, ", "))
		}
		items = append(items, Item{
			Category: CategoryInconsistency, Severity: SeverityWarning, Origin: OriginRule, CardField: key,
			Title:   "В карте то, что на приёме не звучало",
			Detail:  "«" + shorten(text, 160) + "»: в разговоре не было " + strings.Join(what, "; ") + ". Проверьте.",
			Sources: sources,
		})
	}
	for _, rec := range listItems(c, "recommendations") {
		check("recommendations", rec.Text, rec.Sources)
	}
	for _, key := range []string{"weight", "temperature", "examination"} {
		if f := field(c, key); f != nil && f.Value != nil {
			check(key, *f.Value, f.Sources)
		}
	}
	return items
}
