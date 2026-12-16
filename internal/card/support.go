package card

import (
	"regexp"
	"slices"
	"strconv"
	"strings"
)

// A card is only what was said. The model writes each value with the numbers
// of the phrases it took it from, and nothing it writes is kept unless those
// phrases (or, when it cited the wrong ones, some other phrase) carry its words.
// A value is checked piece by piece, so one invented diagnosis in a list of
// five does not survive because the other four were said.

// citeReach is how many phrases on each side of a cited one still count: a
// doctor finishes a thought in the next phrase, and the model cites one of them.
const citeReach = 2

// countedRun is the length of a run of consecutive phrase numbers that is a
// count, not a citation: the model has been seen "citing" 58, 59, … 70 for an
// examination none of those phrases describe.
const countedRun = 6

// pieceSep splits a value into the facts it lists: "; ", line breaks, ", " and
// ", но ". Parentheses keep their commas, so "(ватным диском, не заливать)"
// stays with its fact.
var pieceSep = regexp.MustCompile(`;\s*|\n+|,\s+(?:но\s+|а\s+)?`)

// pieces splits text at pieceSep outside parentheses; each piece keeps the
// separator in front of it, so the kept ones join back as they were written.
func pieces(text string) (parts, seps []string) {
	depth, start, sep := 0, 0, ""
	locs := pieceSep.FindAllStringIndex(text, -1)
	at := map[int]int{}
	for _, l := range locs {
		at[l[0]] = l[1]
	}
	for i := 0; i < len(text); i++ {
		switch text[i] {
		case '(':
			depth++
		case ')':
			if depth > 0 {
				depth--
			}
		}
		if end, ok := at[i]; ok && depth == 0 && i > start {
			parts, seps = append(parts, text[start:i]), append(seps, sep)
			sep, start = text[i:end], end
			i = end - 1
		}
	}
	if start < len(text) {
		parts, seps = append(parts, text[start:]), append(seps, sep)
	}
	return parts, seps
}

// evidence is the transcript ready for checking: the stems of every phrase.
type evidence struct {
	text   []string
	phrase []map[string]bool
	all    map[string]bool
	// heard is every word of the transcript, for names.
	heard map[string]bool
	// numbers is every number said, in digits or in words, as numberKey writes it.
	numbers map[string]bool
}

func newEvidence(lines []Line) *evidence {
	e := &evidence{all: map[string]bool{}, heard: map[string]bool{}, numbers: map[string]bool{}}
	for _, l := range lines {
		for _, n := range spokenNumbers(l.Text) {
			e.numbers[n] = true
		}
		for _, w := range words(l.Text) {
			e.heard[string(w)] = true
		}
		s := stems(l.Text)
		e.text = append(e.text, l.Text)
		e.phrase = append(e.phrase, s)
		for k := range s {
			e.all[k] = true
		}
	}
	return e
}

// window is the stems of the cited phrases and their neighbours.
func (e *evidence) window(sources []int) map[string]bool {
	out := map[string]bool{}
	for _, i := range sources {
		for j := max(0, i-citeReach); j <= min(len(e.phrase)-1, i+citeReach); j++ {
			for k := range e.phrase[j] {
				out[k] = true
			}
		}
	}
	return out
}

// said reports whether a piece of text is backed by these stems: at least half
// of its words were said there, no more than half of them were never said
// anywhere in the appointment, every name in it (a drug, a food brand) was
// said, give or take a speech-recognition slip, and so was every number. A piece with no long words (a
// number, "да") carries no evidence either way and is kept.
func (e *evidence) said(text string, near map[string]bool) bool {
	if !e.namesHeard(text) || !e.numbersHeard(text) {
		return false
	}
	words := stems(text)
	if len(words) == 0 {
		return true
	}
	hit, unheard := 0, 0
	for w := range words {
		if near[w] {
			hit++
		}
		if !e.all[w] {
			unheard++
		}
	}
	return hit*2 >= len(words) && unheard*2 <= len(words)
}

// find looks for the phrase that backs a piece the model cited wrongly: the
// best single window anywhere in the transcript. -1 when there is none.
func (e *evidence) find(text string) int {
	best, bestHit := -1, 0
	words := stems(text)
	for i := range e.phrase {
		near := e.window([]int{i})
		if !e.said(text, near) {
			continue
		}
		hit := 0
		for w := range words {
			if e.phrase[i][w] {
				hit++
			}
		}
		if hit > bestHit {
			best, bestHit = i, hit
		}
	}
	return best
}

// check keeps what of text was said, with the phrases that back it. kept is
// empty when nothing was.
func (e *evidence) check(text string, sources []int, split bool) (kept string, backed []int) {
	if counted(sources) {
		sources = nil
	}
	near := e.window(sources)
	parts, seps := []string{text}, []string{""}
	if split {
		parts, seps = pieces(text)
	}
	var b strings.Builder
	backed = slices.Clone(sources)
	// seen drops a piece the reply already gave: a model that loops writes
	// "ранее: кашель, отёк глаза" thirty times until the length cap.
	seen := map[string]bool{}
	for i, p := range parts {
		key := strings.ToLower(strings.TrimSpace(p))
		if key == "" || seen[key] {
			continue
		}
		seen[key] = true
		ok := e.said(p, near)
		if !ok {
			if at := e.find(p); at >= 0 {
				ok = true
				if !slices.Contains(backed, at) {
					backed = append(backed, at)
				}
			}
		}
		if !ok {
			continue
		}
		if b.Len() > 0 {
			b.WriteString(seps[i])
		}
		b.WriteString(p)
	}
	slices.Sort(backed)
	kept = strings.TrimSpace(strings.Trim(strings.TrimSpace(b.String()), ",;"))
	if kept == "" || len(backed) == 0 {
		return "", nil
	}
	return kept, backed
}

// counted reports a run of countedRun or more consecutive phrase numbers.
func counted(sources []int) bool {
	run := 1
	for i := 1; i < len(sources); i++ {
		if sources[i] == sources[i-1]+1 {
			run++
			if run >= countedRun {
				return true
			}
		} else {
			run = 1
		}
	}
	return false
}

// nameRe is a capitalised word of five letters or more: in a card that is a
// drug, a food or a brand far more often than an ordinary word.
// Go's \b knows only ASCII letters, so the boundary is spelled out.
var nameRe = regexp.MustCompile(`(?:^|[^\p{L}])(\p{Lu}[\p{L}-]{4,})`)

// namesHeard reports whether every name in text was said. Speech recognition
// garbles drug names ("Диксометазон" for "Дексаметазон"), so a name two letters
// away from a word that was said counts as said; "Тобекс", never said at all,
// does not.
func (e *evidence) namesHeard(text string) bool {
	for _, m := range nameRe.FindAllStringSubmatch(text, -1) {
		w := strings.ToLower(strings.ReplaceAll(m[1], "ё", "е"))
		if e.heard[w] || e.nearWord(w) {
			continue
		}
		return false
	}
	return true
}

// nearWord reports a said word within two edits of w that shares its first
// letter and roughly its length, or one that w is a case form of.
func (e *evidence) nearWord(w string) bool {
	rw := []rune(w)
	for h := range e.heard {
		rh := []rune(h)
		if rh[0] != rw[0] && len(rw) < 8 {
			continue
		}
		if d := len(rh) - len(rw); d > 3 || d < -3 {
			continue
		}
		if common := commonPrefix(rw, rh); common >= 5 && common >= max(len(rw), len(rh))-2 {
			return true // a case ending: "Энроксила", "Энроксил"
		}
		// Two slips in a long name, one in a short one: "Тобrex" is not "тобой".
		slips := 1
		if len(rw) >= 8 {
			slips = 2
		}
		if editDistance(rw, rh) <= slips {
			return true
		}
	}
	return false
}

func editDistance(a, b []rune) int {
	prev := make([]int, len(b)+1)
	cur := make([]int, len(b)+1)
	for j := range prev {
		prev[j] = j
	}
	for i := 1; i <= len(a); i++ {
		cur[0] = i
		for j := 1; j <= len(b); j++ {
			cost := 1
			if a[i-1] == b[j-1] {
				cost = 0
			}
			cur[j] = min(prev[j]+1, cur[j-1]+1, prev[j-1]+cost)
		}
		prev, cur = cur, prev
	}
	return prev[len(b)]
}

var (
	digitsRe   = regexp.MustCompile(`\d+(?:[.,]\d+)?`)
	fractionRe = regexp.MustCompile(`\d+\s*/\s*\d+`)
	kiloGramRe = regexp.MustCompile(`(?i)(\d+)\s*(?:кг|кило\p{L}*)\s*(\d+)\s*(?:г|гр\p{L}*)(?:[^\p{L}]|$)`)
	unitRe     = regexp.MustCompile(`(?i)(\d+(?:[.,]\d+)?)\s*(кг|кило\p{L}*|г|гр\p{L}*)(?:[^\p{L}]|$)`)
)

// numberKey writes a number one way: "0,07" and "0.070" are both "0.07".
func numberKey(s string) string {
	s = strings.ReplaceAll(s, ",", ".")
	if strings.Contains(s, ".") {
		s = strings.TrimRight(strings.TrimRight(s, "0"), ".")
	}
	s = strings.TrimLeft(s, "0")
	if s == "" || strings.HasPrefix(s, ".") {
		s = "0" + s
	}
	return s
}

// numbersHeard reports whether every number in text was said somewhere in the
// appointment. A dose the doctor did not say ("0,005" for "0,05") or a rate
// nobody measured is the worst thing a card can invent. "1" passes: "раз в
// день" is said without it.
func (e *evidence) numbersHeard(text string) bool {
	// "1/2 таблетки" is "по половине таблетки": a fraction is checked as its value.
	text = fractionRe.ReplaceAllStringFunc(text, func(f string) string {
		var a, b float64
		parts := strings.SplitN(f, "/", 2)
		a, _ = strconv.ParseFloat(strings.TrimSpace(parts[0]), 64)
		b, _ = strconv.ParseFloat(strings.TrimSpace(parts[1]), 64)
		if b == 0 {
			return f
		}
		return strconv.FormatFloat(a/b, 'f', -1, 64)
	})
	for _, d := range digitsRe.FindAllString(text, -1) {
		if k := numberKey(d); k != "1" && !e.numbers[k] {
			return false
		}
	}
	return true
}

// numberWords are the stems of Russian numerals, longest first so that
// "семнадцат" is not read as "сем". Ordinals share them: "семнадцатого" is 17.
var numberWords = []struct {
	stem  string
	value float64
}{
	{"одиннадцат", 11}, {"двенадцат", 12}, {"тринадцат", 13}, {"четырнадцат", 14},
	{"пятнадцат", 15}, {"шестнадцат", 16}, {"семнадцат", 17}, {"восемнадцат", 18},
	{"девятнадцат", 19}, {"восемьдесят", 80}, {"восьмидесят", 80}, {"семьдесят", 70},
	{"семидесят", 70}, {"шестьдесят", 60}, {"шестидесят", 60}, {"пятьдесят", 50},
	{"пятидесят", 50}, {"девяност", 90}, {"двадцат", 20}, {"тридцат", 30},
	{"сорок", 40}, {"девятьсот", 900}, {"восемьсот", 800}, {"семьсот", 700},
	{"шестьсот", 600}, {"пятьсот", 500}, {"четыреста", 400}, {"триста", 300},
	{"двести", 200}, {"тысяч", 1000}, {"полтор", 1.5}, {"половин", 0.5}, {"десят", 10},
	{"девят", 9}, {"восем", 8}, {"восьм", 8}, {"седьм", 7}, {"сем", 7},
	{"шест", 6}, {"пят", 5}, {"четыр", 4}, {"четвер", 4}, {"трет", 3},
	{"три", 3}, {"втор", 2}, {"два", 2}, {"две", 2}, {"двух", 2},
	{"перв", 1}, {"один", 1}, {"одна", 1}, {"одну", 1}, {"сто", 100},
}

// numberValue is the value of a numeral word, false for any other word.
// Short stems must be the whole word or nearly: "сто" is not "стол".
func numberValue(w string) (float64, bool) {
	for _, n := range numberWords {
		if !strings.HasPrefix(w, n.stem) {
			continue
		}
		rest := len([]rune(w)) - len([]rune(n.stem))
		if len([]rune(n.stem)) <= 4 && rest > 3 {
			continue
		}
		switch n.stem {
		case "сто":
			if w != "сто" && w != "ста" {
				continue
			}
		case "сем":
			if w != "семь" && w != "семи" && !strings.HasPrefix(w, "седьм") {
				continue
			}
		}
		return n.value, true
	}
	return 0, false
}

// spokenNumbers lists every number said in text: in digits, each numeral word,
// and runs of them added up ("триста восемьдесят" is 380, "две тысячи" 2000).
func spokenNumbers(text string) []string {
	var out []string
	for _, d := range digitsRe.FindAllString(text, -1) {
		out = append(out, numberKey(d))
	}
	// A weight is said in kilos and grams and written in either: "7 кг 800 г"
	// is 7,8 кг, "650 г" is 0,65 кг, "1,2 кг" is 1200 г.
	for _, m := range kiloGramRe.FindAllStringSubmatch(text, -1) {
		kg, _ := strconv.ParseFloat(m[1], 64)
		g, _ := strconv.ParseFloat(m[2], 64)
		out = append(out, numberKey(strconv.FormatFloat(kg+g/1000, 'f', -1, 64)),
			numberKey(strconv.FormatFloat(kg*1000+g, 'f', -1, 64)))
	}
	for _, m := range unitRe.FindAllStringSubmatch(text, -1) {
		v, _ := strconv.ParseFloat(strings.ReplaceAll(m[1], ",", "."), 64)
		if strings.HasPrefix(strings.ToLower(m[2]), "к") {
			v *= 1000
		} else {
			v /= 1000
		}
		out = append(out, numberKey(strconv.FormatFloat(v, 'f', -1, 64)))
	}
	add := func(v float64) {
		out = append(out, numberKey(strconv.FormatFloat(v, 'f', -1, 64)))
	}
	total, run := 0.0, false
	for _, w := range words(text) {
		v, ok := numberValue(string(w))
		if !ok {
			if run {
				add(total)
			}
			total, run = 0, false
			continue
		}
		add(v)
		if v == 1000 && run {
			total *= 1000
		} else {
			total += v
		}
		run = true
	}
	if run {
		add(total)
	}
	return out
}

// itemSep splits a prescription into what is given and its details: "Энроксил
// 0,07 мл — внутрь, 2 раза в день, 14 дней".
var (
	itemSep  = regexp.MustCompile(`\s+—\s+|,\s+|;\s*`)
	parensRe = regexp.MustCompile(`\s*\([^()]*\)`)
)

// checkItem keeps a prescription whose head (the drug, the procedure: what
// comes before the first dash or comma) was said, with those of its details that
// were said too. Unsaid words in parentheses go first: "Энроксил (Unidox
// Solubilis)" is still Энроксил. An item whose head was not said goes whole.
func (e *evidence) checkItem(text string, sources []int) (string, []int) {
	if counted(sources) {
		sources = nil
	}
	text = parensRe.ReplaceAllStringFunc(text, func(p string) string {
		if e.namesHeard(p) && e.numbersHeard(p) {
			return p
		}
		return ""
	})
	// A figure nobody said becomes "?": the model fills a dose from an earlier
	// visit or gets it wrong ("0,005" for "0,05"), and the prescription itself
	// is worth keeping with a gap the doctor sees and fills.
	text = e.maskUnsaidNumbers(text)
	locs := itemSep.FindAllStringIndex(text, -1)
	type part struct{ sep, text string }
	var parts []part
	prev, sep := 0, ""
	for _, l := range locs {
		if l[0] > prev {
			parts = append(parts, part{sep, text[prev:l[0]]})
		}
		sep, prev = text[l[0]:l[1]], l[1]
	}
	if prev < len(text) {
		parts = append(parts, part{sep, text[prev:]})
	}
	if len(parts) == 0 {
		return "", nil
	}
	near := e.window(sources)
	backed := slices.Clone(sources)
	keep := func(t string) bool {
		if e.said(t, near) {
			return true
		}
		if at := e.find(t); at >= 0 {
			if !slices.Contains(backed, at) {
				backed = append(backed, at)
			}
			near = e.window(backed)
			return true
		}
		return false
	}
	if !keep(parts[0].text) {
		return "", nil
	}
	var b strings.Builder
	b.WriteString(parts[0].text)
	unread := false
	for _, p := range parts[1:] {
		// A detail with a number is its number: "0,07 мл внутрь" stands when
		// 0,07 was said, though the doctor said "выпаивать".
		dose := digitsRe.MatchString(p.text) && e.numbersHeard(p.text) && e.namesHeard(p.text)
		if dose || keep(p.text) {
			b.WriteString(p.sep + p.text)
			continue
		}
		unread = unread || !e.namesHeard(p.text)
	}
	// "При необходимости — Мелоксикам" with the name garbled in the recording
	// is left with no drug at all: say so, instead of a prescription of nothing.
	if unread && conditionRe.MatchString(b.String()) {
		b.WriteString(" — " + Unread)
	}
	slices.Sort(backed)
	if len(backed) == 0 {
		return "", nil
	}
	return strings.TrimSpace(b.String()), backed
}

// Unread stands for a drug's name that was said but cannot be read from the
// recording: the doctor listens to the source and writes it in.
const Unread = "[название препарата неразборчиво]"

// conditionRe is an item that says only when to give something, not what.
var conditionRe = regexp.MustCompile(`(?i)^\s*(?:при|если|в случае|по необходимости)(?:[^\p{L}]|$)`)

func commonPrefix(a, b []rune) int {
	n := 0
	for n < len(a) && n < len(b) && a[n] == b[n] {
		n++
	}
	return n
}

// Unsaid lists the numbers and names in text that nobody said in lines: what a
// card written or edited after the appointment holds that the appointment did
// not. The review shows them to the doctor.
func Unsaid(lines []Line, text string) (numbers, names []string) {
	e := newEvidence(lines)
	for _, d := range digitsRe.FindAllString(fractionRe.ReplaceAllString(text, " "), -1) {
		if k := numberKey(d); k != "1" && !e.numbers[k] && !slices.Contains(numbers, d) {
			numbers = append(numbers, d)
		}
	}
	for _, m := range nameRe.FindAllStringSubmatch(text, -1) {
		w := strings.ToLower(strings.ReplaceAll(m[1], "ё", "е"))
		if !e.heard[w] && !e.nearWord(w) && !slices.Contains(names, m[1]) {
			names = append(names, m[1])
		}
	}
	return numbers, names
}

// doseRe is a figure with its unit, if any: "0,005 мг", "5%", "250".
var doseRe = regexp.MustCompile(`\d+(?:[.,]\d+)?(?:\s*/\s*\d+)?(?:\s*(?:%|мг/кг|мг|мл|г|кг|ед|ME|МЕ|капл\p{L}*|таб\p{L}*))?`)

// maskUnsaidNumbers puts "?" for each figure in text that was not said, unit
// and all, keeping the unit: "по 0,005 мг" becomes "по ? мг".
func (e *evidence) maskUnsaidNumbers(text string) string {
	return doseRe.ReplaceAllStringFunc(text, func(m string) string {
		if e.numbersHeard(m) {
			return m
		}
		unit := strings.TrimLeft(digitsRe.ReplaceAllString(fractionRe.ReplaceAllString(m, ""), ""), " ,.")
		if unit == "" || unit == "%" {
			return "?" + unit
		}
		return "? " + strings.TrimSpace(unit)
	})
}
