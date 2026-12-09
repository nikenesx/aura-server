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
	maxMissed       = 3
	maxPrescription = 6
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

	// The cap counts the topics kept, so one the guards drop does not use up
	// a place.
	kept := 0
	for i, t := range r.MissedTopics {
		if kept >= maxMissed {
			dropped += len(r.MissedTopics) - i
			break
		}
		before := len(items)
		it, ok := g.missed(t)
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

// missed turns a topic the model picked into the question the doctor reads,
// when the conversation really did not cover it. With the card alone there is
// nothing to check that against, so no topic is kept.
func (g *guard) missed(t missedTopic) (Item, bool) {
	def, ok := topicByKey(t.Topic)
	if !ok || len(g.lines) == 0 || def.said.MatchString(g.transcript) {
		return Item{}, false
	}
	return Item{
		Category: CategoryMissedQuestion, Severity: SeverityInfo, Origin: OriginLLM,
		Title: def.title, Detail: def.detail, Sources: []int{},
	}, true
}

var (
	// Page and phrase numbers are not figures of a prescription.
	citation      = regexp.MustCompile(`(?i)\[\d+\]|фраз\p{L}*\s*\d+`)
	numberPattern = regexp.MustCompile(`\d+(?:[.,]\d+)?`)
)

// prescription keeps a finding only when what it says was said is in the
// phrases it cites, what it says was written is in the card, and the two
// differ. Anything else is the model's opinion, which this review no longer
// asks for. With the card alone there is nothing to compare, so none is kept.
func (g *guard) prescription(f finding) (Item, bool) {
	said, written := strings.TrimSpace(f.Said), strings.TrimSpace(f.Written)
	title := shorten(stripCitations(f.Title), 200)
	sources := cleanSources(f.Sources, len(g.lines))
	if len(g.lines) == 0 || said == "" || title == "" || len(sources) == 0 {
		return Item{}, false
	}
	if normalize(said) == normalize(written) {
		return Item{}, false
	}
	var cited strings.Builder
	for _, i := range sources {
		cited.WriteString(g.lines[i].Text)
		cited.WriteByte(' ')
	}
	// "said" is a quotation: most of its words are in the cited phrases, and
	// all of its figures.
	if coverage(said, cited.String()) < quoteCoverage {
		return Item{}, false
	}
	for _, n := range numberPattern.FindAllString(said, -1) {
		if !strings.Contains(normalizeNumber(cited.String()), normalizeNumber(n)) {
			return Item{}, false
		}
	}
	if written != "" {
		// "written" is one of the card's prescriptions, and about the same
		// thing as what was said: a drug of the same name or a figure in common.
		// A small model otherwise pairs the drops with the steroid.
		if !slices.ContainsFunc(listItems(g.card, "recommendations"), func(it card.Item) bool {
			return coverage(written, it.Text) >= quoteCoverage
		}) {
			return Item{}, false
		}
		if !sameDrug(said, written) && !sharesNumber(said, written) {
			return Item{}, false
		}
	}
	detail := "На приёме: «" + shorten(said, 300) + "»."
	if written == "" {
		detail += " В карте этого нет."
	} else {
		detail += " В карте: «" + shorten(written, 300) + "»."
	}
	return Item{
		Category: CategoryPrescription, Severity: SeverityWarning, Origin: OriginLLM, CardField: "recommendations",
		Title: title, Detail: detail, Sources: sources,
	}, true
}

// sharesNumber reports a number of a in b.
func sharesNumber(a, b string) bool {
	b = normalizeNumber(b)
	for _, n := range numberPattern.FindAllString(a, -1) {
		if strings.Contains(b, normalizeNumber(n)) {
			return true
		}
	}
	return false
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

// quoteCoverage is the share of a quotation's words that must be in what it
// quotes.
const quoteCoverage = 0.6

// coverage is the share of a's words (five-letter stems) found in b; 1 when a
// has none.
func coverage(a, b string) float64 {
	words := stems(a)
	if len(words) == 0 {
		return 1
	}
	have := stems(b)
	n := 0
	for w := range words {
		if have[w] {
			n++
		}
	}
	return float64(n) / float64(len(words))
}

var drugName = regexp.MustCompile(`(?:^|[^\p{L}])(\p{L}{6,})`)

// sameDrug reports a long word of a and one of b that start alike: the same
// drug, spelled as speech recognition heard it or as the card corrected it.
// "Диксометазон" and "Дексаметазон" differ in the vowels, so the key is the
// first letter and the third and fourth: "д…кс".
func sameDrug(a, b string) bool {
	key := func(w string) string {
		r := []rune(strings.ToLower(w))
		return string(r[0]) + string(r[2:4])
	}
	have := map[string]bool{}
	for _, m := range drugName.FindAllStringSubmatch(b, -1) {
		have[key(m[1])] = true
	}
	for _, m := range drugName.FindAllStringSubmatch(a, -1) {
		if have[key(m[1])] {
			return true
		}
	}
	return false
}
