package review

import (
	"regexp"
	"slices"
	"sort"
	"strings"

	"github.com/nikenesx/aura-server/internal/card"
)

// Caps on what the doctor is shown, however much the model wrote.
const (
	maxMissed       = 4
	maxPrescription = 6
	maxDifferential = 5
)

// guard throws out what the model said that has nothing to stand on. The card
// prompt already works this way: a small model invents a dose or cites a phrase
// at random, and a value nobody can trace is worse than none.
type guard struct {
	lines []card.Line // empty in card_only mode
	card  *card.Card
	rules []Item

	transcript string // everything said, lower case
	cardTxt    string
	numbers    map[string]bool // numbers that occur in the conversation or the card
}

func newGuard(lines []card.Line, c *card.Card, rules []Item) *guard {
	g := &guard{lines: lines, card: c, rules: rules, cardTxt: cardText(c)}
	var b strings.Builder
	for _, l := range lines {
		b.WriteString(l.Text)
		b.WriteByte('\n')
	}
	g.transcript = strings.ToLower(b.String())
	g.numbers = map[string]bool{}
	for _, n := range numberPattern.FindAllString(b.String()+"\n"+g.cardTxt, -1) {
		g.numbers[normalizeNumber(n)] = true
	}
	return g
}

// assemble checks the model's findings and puts them after the rules' own,
// numbered. dropped is how many findings the guards refused.
func (g *guard) assemble(r reply) (items []Item, dropped int) {
	items = slices.Clone(g.rules)
	seen := map[string]bool{}
	for _, it := range items {
		seen[normalize(it.Title)] = true
	}

	add := func(it Item, ok bool) {
		key := normalize(it.Title)
		if !ok || key == "" || seen[key] {
			dropped++
			return
		}
		seen[key] = true
		items = append(items, it)
	}

	// The cap counts the questions kept, so one the guards drop does not use
	// up a place.
	kept := 0
	for i, f := range r.MissedQuestions {
		if kept >= maxMissed {
			dropped += len(r.MissedQuestions) - i
			break
		}
		before := len(items)
		it, ok := g.missed(f)
		add(it, ok)
		kept += len(items) - before
	}
	for i, f := range r.PrescriptionIssues {
		if i >= maxPrescription {
			dropped += len(r.PrescriptionIssues) - i
			break
		}
		it, ok := g.prescription(f)
		add(it, ok)
	}
	for i, f := range r.Differential {
		if i >= maxDifferential {
			dropped += len(r.Differential) - i
			break
		}
		it, ok := g.diagnosis(f)
		add(it, ok)
	}

	// Most pressing first; within the same weight, prescriptions before gaps
	// before diagnoses, and the model's own order otherwise.
	sort.SliceStable(items, func(a, b int) bool {
		if sa, sb := severityRank(items[a].Severity), severityRank(items[b].Severity); sa != sb {
			return sa < sb
		}
		return categoryRank(items[a].Category) < categoryRank(items[b].Category)
	})
	return number(items), dropped
}

func severityRank(s string) int {
	switch s {
	case SeverityCritical:
		return 0
	case SeverityWarning:
		return 1
	}
	return 2
}

func categoryRank(c string) int {
	switch c {
	case CategoryPrescription:
		return 0
	case CategoryInconsistency:
		return 1
	case CategoryMissedQuestion:
		return 2
	}
	return 3
}

// citationInProse is a phrase reference the model leaves in its prose, like [1, 2];
// the sources field already carries them.
var citationInProse = regexp.MustCompile(`\s*\[\d+(?:\s*[,;–-]\s*\d+)*\]`)

func stripCitations(s string) string {
	return strings.TrimSpace(citationInProse.ReplaceAllString(s, ""))
}

// base turns a model finding into an item, or says there is nothing in it.
func (g *guard) base(f finding, category string) (Item, bool) {
	title, detail := shorten(stripCitations(f.Title), 200), shorten(stripCitations(f.Detail), 700)
	if title == "" || detail == "" {
		return Item{}, false
	}
	severity := SeverityInfo
	if f.Severity == SeverityWarning {
		// The model may call something worth checking, never critical.
		severity = SeverityWarning
	}
	return Item{
		Category: category, Severity: severity, Origin: OriginLLM, Title: title, Detail: detail,
		Sources: cleanSources(f.Sources, len(g.lines)),
	}, true
}

// missed keeps a question only when the conversation did not already cover it
// and no rule already says it.
func (g *guard) missed(f finding) (Item, bool) {
	it, ok := g.base(f, CategoryMissedQuestion)
	if !ok {
		return it, false
	}
	// A question not asked is a hint, never an alarm.
	it.Severity = SeverityInfo
	for _, t := range topics {
		if !t.title.MatchString(it.Title) {
			continue
		}
		// A field the card has a place for: the rules already speak of it.
		if t.field != "" {
			return it, false
		}
		if len(g.lines) > 0 && t.said.MatchString(g.transcript) {
			return it, false
		}
	}
	return it, true
}

var (
	duplicatesGap = regexp.MustCompile(`(?i)кратност|длительност|продолжительност|как часто|сколько дней|не указан`)
	// Page and phrase numbers are not figures of a prescription.
	citation      = regexp.MustCompile(`(?i)\[\d+\]|фраз\p{L}*\s*\d+`)
	numberPattern = regexp.MustCompile(`\d+(?:[.,]\d+)?`)
)

// prescription keeps a finding only when it points at something said (or, with
// the card alone, at something written) and every figure in it is one that
// occurs there. A dose the conversation never mentioned is the model's own.
func (g *guard) prescription(f finding) (Item, bool) {
	it, ok := g.base(f, CategoryPrescription)
	if !ok {
		return it, false
	}
	text := it.Title + " " + it.Detail
	if g.hasRule(CategoryPrescription) && duplicatesGap.MatchString(it.Title) {
		return it, false
	}
	for _, n := range numberPattern.FindAllString(citation.ReplaceAllString(text, " "), -1) {
		if !g.numbers[normalizeNumber(n)] {
			return it, false
		}
	}
	if len(g.lines) == 0 {
		return it, sharesStem(text, g.cardTxt)
	}
	if len(it.Sources) == 0 {
		return it, false
	}
	var cited strings.Builder
	for _, i := range it.Sources {
		cited.WriteString(g.lines[i].Text)
		cited.WriteByte(' ')
	}
	// The card is a source too: a finding may be about how the card wrote down
	// what was said.
	return it, sharesStem(text, cited.String()) || sharesStem(text, g.cardTxt)
}

func (g *guard) hasRule(category string) bool {
	return slices.ContainsFunc(g.rules, func(r Item) bool { return r.Category == category })
}

// diagnosis keeps a hypothesis that rests on something said. One that is the
// card's own diagnosis is no news: it is kept, and says so.
func (g *guard) diagnosis(f finding) (Item, bool) {
	it, ok := g.base(f, CategoryDiagnosis)
	if !ok {
		return it, false
	}
	if len(g.lines) > 0 && len(it.Sources) == 0 {
		return it, false
	}
	for _, s := range f.NextSteps {
		if s = shorten(s, 200); s != "" {
			it.NextSteps = append(it.NextSteps, s)
		}
	}
	// A hypothesis is a hint, never more than that.
	it.Severity = SeverityInfo
	if d := field(g.card, "diagnosis"); d != nil && d.Value != nil && sharesStem(it.Title, *d.Value) {
		it.Detail = "Совпадает с диагнозом в карте. " + it.Detail
	}
	return it, true
}

// topic is a subject a doctor is expected to ask about. title recognises it in
// the model's finding; said recognises it in the conversation; field is the
// card field that holds it, when there is one.
type topic struct {
	title *regexp.Regexp
	said  *regexp.Regexp
	field string
}

func rx(s string) *regexp.Regexp { return regexp.MustCompile(`(?i)` + s) }

var topics = []topic{
	{title: rx(`(?:^|[^\p{L}])вес(?:а|у|ом|е)?(?:$|[^\p{L}])|взвеш|масс[аы] тела`), field: "weight"},
	{title: rx(`возраст|сколько\s+лет`), field: "age"},
	{title: rx(`температур|градусник`), field: "temperature"},
	{title: rx(`вакцин|прививк`), said: rx(`вакцин|прививк|привит`)},
	{title: rx(`паразит|глист|дегельминт|блох|клещ|обработк`), said: rx(`паразит|глист|дегельминт|блох|клещ|обработ`)},
	{title: rx(`аппетит`), said: rx(`аппетит|не\s+ест|кушает|кушать|поедает`)},
	{title: rx(`рвот|стул|диаре|понос|тошн|кишечн`), said: rx(`рвот|рвёт|рвет|рвало|стул|понос|диаре|тошн`)},
	{title: rx(`питьё|питье|жажд|моч`), said: rx(`пьёт|пьет|питьё|питье|жажд|моч|писа`)},
	{title: rx(`аллерг|непереносим`), said: rx(`аллерг|непереносим|реакци`)},
	{title: rx(`ранее|уже\s+(?:давал|получал|лечил)|чем\s+лечил|предыдущ`), said: rx(`давали|давал|лечил|получал|принима|кололи|колол`)},
	{title: rx(`давност|как\s+давно|когда\s+(?:началось|появил)|развити[ея]\s+симптом`), said: rx(`давно|началось|начал[аи]сь|появил|с\s+утра|со\s+вчера|вчера|сегодня|\d+\s*(?:дн|нед|мес)|недел`)},
	{title: rx(`хроническ|сопутствующ|перенесён|перенесен`), said: rx(`хроническ|болел|болеет|операци|перенес`)},
	{title: rx(`кастрац|стерилиз|беремен`), said: rx(`кастр|стерил|беремен|течк`)},
	{title: rx(`кормлен|рацион|диет|питани`), said: rx(`корм|рацион|диет`)},
	{title: rx(`контакт|других\s+животн|прогулк`), said: rx(`контакт|других\s+животн|гуля|улиц|прогулк`)},
}

// stems cuts words to five letters so "обработка" and "обработки" match; short
// words carry no evidence.
func stems(text string) map[string]bool {
	out := map[string]bool{}
	for _, w := range notWord.Split(strings.ToLower(strings.ReplaceAll(text, "ё", "е")), -1) {
		if r := []rune(w); len(r) >= 5 {
			out[string(r[:5])] = true
		}
	}
	return out
}

var notWord = regexp.MustCompile(`[^\p{L}\p{Nd}]+`)

func sharesStem(a, b string) bool {
	have := stems(b)
	for s := range stems(a) {
		if have[s] {
			return true
		}
	}
	return false
}

func cleanSources(in []int, n int) []int {
	out := []int{}
	for _, i := range in {
		if i >= 0 && i < n && !slices.Contains(out, i) {
			out = append(out, i)
		}
	}
	slices.Sort(out)
	return out
}

func normalizeNumber(n string) string { return strings.ReplaceAll(n, ",", ".") }

// normalize makes titles comparable, to drop repeats.
func normalize(title string) string {
	return strings.Join(strings.Fields(notWord.ReplaceAllString(strings.ToLower(title), " ")), " ")
}
