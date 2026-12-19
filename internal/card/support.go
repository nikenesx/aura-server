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
	// spoken is the same for each phrase.
	spoken []map[string]bool
}

func newEvidence(lines []Line) *evidence {
	e := &evidence{all: map[string]bool{}, heard: map[string]bool{}, numbers: map[string]bool{}}
	for _, l := range lines {
		spoken := map[string]bool{}
		for _, n := range spokenNumbers(l.Text) {
			e.numbers[n], spoken[n] = true, true
		}
		e.spoken = append(e.spoken, spoken)
		for _, w := range words(l.Text) {
			e.heard[string(w)] = true
		}
		s := heardStems(l.Text)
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

// sentenceStart is what may stand before a word that is capitalised only for
// opening a sentence, not for being a name.
var sentenceStart = regexp.MustCompile(`(?:^|[.!?:;\n])[\s\d).«"—-]*$`)

// ordinaryEndings and ordinaryWords tell an ordinary word that opens a
// sentence ("Обеспечить доступ", "Общий анализ") from a drug that does
// ("Тобекс в оба глаза"): drugs are called neither by verbs nor by adjectives.
var (
	ordinaryEndings = []string{"ть", "ться", "ние", "ния", "ий", "ый", "ой", "ая", "яя", "ое", "ее", "ые", "ие", "ость", "ция", "ции", "овка", "отка"}
	ordinaryWords   = []string{"анализ", "контрол", "осмотр", "рентген", "прием", "диета", "корма", "порош", "капли", "таблет",
		"мазью", "гелем", "гингивит", "антибиот", "вакцин", "привив", "запах", "зубно", "камни", "животн", "после", "через", "перед",
		"кошка", "собака", "клещи", "глист", "лимфо", "слизист", "диабет", "операц", "пробиот", "витамин", "ингаляц", "консульт", "подозрен", "признак"}
)

func ordinaryWord(w string) bool {
	for _, e := range ordinaryEndings {
		if strings.HasSuffix(w, e) {
			return true
		}
	}
	for _, o := range ordinaryWords {
		if strings.HasPrefix(w, o) {
			return true
		}
	}
	return false
}

// namesIn are the words of text that are names: capitalised, long, and not an
// ordinary word that only opens a sentence. They come as they are written.
func namesIn(text string) []string {
	var out []string
	for _, m := range nameRe.FindAllStringSubmatchIndex(text, -1) {
		w := text[m[2]:m[3]]
		if ordinaryWord(strings.ToLower(strings.ReplaceAll(w, "ё", "е"))) && sentenceStart.MatchString(text[:m[2]]) {
			continue
		}
		out = append(out, w)
	}
	return out
}

// namesHeard reports whether every name in text was said. Speech recognition
// garbles drug names ("Диксометазон" for "Дексаметазон"), so a name two letters
// away from a word that was said counts as said; "Тобекс", never said at all,
// does not.
func (e *evidence) namesHeard(text string) bool {
	for _, name := range namesIn(text) {
		w := strings.ToLower(strings.ReplaceAll(name, "ё", "е"))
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

// kiloGrams are the weights, in grams, said as two numbers: "семь триста" and
// "Семь даже 300" are 7300, "четыре 120" is 4120.
func kiloGrams(text string) []int {
	var out []int
	ws := words(text)
	value := func(w []rune) (int, bool) {
		if v, err := strconv.Atoi(string(w)); err == nil {
			return v, true
		}
		v, ok := numberValue(string(w))
		return int(v), ok && v == float64(int(v))
	}
	for i, w := range ws {
		kg, ok := value(w)
		if !ok || kg < 1 || kg > 99 {
			continue
		}
		for j := i + 1; j <= min(i+2, len(ws)-1); j++ {
			g, ok := value(ws[j])
			if !ok {
				continue
			}
			// "триста сорок" goes on with its tens.
			if j+1 < len(ws) && g >= 100 {
				if tens, ok := value(ws[j+1]); ok && tens >= 10 && tens < 100 {
					g += tens
				}
			}
			if g >= 100 && g < 1000 && g%10 == 0 {
				out = append(out, kg*1000+g)
			}
			break
		}
	}
	return out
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
	for _, g := range kiloGrams(text) {
		out = append(out, strconv.Itoa(g), numberKey(strconv.FormatFloat(float64(g)/1000, 'f', -1, 64)))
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
	head := text
	if l := itemSep.FindStringIndex(text); l != nil {
		head = text[:l[0]]
	}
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
		dose := digitsRe.MatchString(p.text)
		if dose && !e.doseHeard(head, p.text, backed) {
			// Said, but of something else: not this prescription's dose.
			continue
		}
		if dose && e.numbersHeard(p.text) && e.namesHeard(p.text) || keep(p.text) {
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

// doseReach is how many phrases around a prescription its dose may be said in:
// the doctor names the drug, looks the dose up, and says it.
const doseReach = 3

// doseHeard reports whether every figure of a prescription's detail was said of
// this prescription: near the phrases it cites, or near its head. In a long
// appointment nearly every number is said of something.
func (e *evidence) doseHeard(head, detail string, sources []int) bool {
	near := map[int]bool{}
	around := func(i, reach int) {
		for j := max(0, i-reach); j <= min(len(e.text)-1, i+reach); j++ {
			near[j] = true
		}
	}
	for _, i := range sources {
		around(i, citeReach)
	}
	about := stems(head)
	for i := range e.phrase {
		for w := range about {
			if e.phrase[i][w] {
				around(i, doseReach)
				break
			}
		}
	}
	plain := fractionRe.ReplaceAllString(detail, " ")
	for _, loc := range digitsRe.FindAllStringIndex(plain, -1) {
		k, ok := numberKey(plain[loc[0]:loc[1]]), false
		unit := timesUnit(plain[loc[1]:])
		for i := range near {
			if unit != nil && k != "1" {
				// "3 раза" is not backed by "за три дня".
				if ok = e.saidWithUnit(i, k, unit); ok {
					break
				}
				continue
			}
			if e.spoken[i][k] || k == "1" && e.oneHeard(i, plain[loc[1]:]) {
				ok = true
				break
			}
		}
		if !ok {
			return false
		}
	}
	return true
}

// timesUnits are the units of how often and how long, by the stems they are
// said with.
var timesUnits = [][]string{{"раз"}, {"ден", "дне", "дня", "сут"}, {"недел"}, {"месяц", "полгод"}}

var timesRe = regexp.MustCompile(`^[\s-]*(?:\p{L}{1,2}\s+)?(\p{L}+)`)

// timesUnit is the unit right after a number, when it is one of timesUnits.
func timesUnit(after string) []string {
	m := timesRe.FindStringSubmatch(strings.ToLower(after))
	if m == nil {
		return nil
	}
	for _, u := range timesUnits {
		for _, stem := range u {
			if strings.HasPrefix(m[1], stem) {
				return u
			}
		}
	}
	return nil
}

// unitReach is how many words may stand between a number and its unit: "три,
// да, три недели", "дней на десять".
const unitReach = 3

// saidWithUnit reports whether phrase i, or it and the next, says the number
// with that unit.
func (e *evidence) saidWithUnit(i int, number string, unit []string) bool {
	text := e.text[i]
	if i+1 < len(e.text) {
		text += " " + e.text[i+1]
	}
	if unit[0] == "раз" && slices.Contains([]string{"2", "3"}, number) {
		for _, w := range words(text) {
			if strings.HasPrefix(string(w), map[string]string{"2": "двукратн", "3": "трехкратн"}[number]) ||
				number == "2" && string(w) == "дважды" {
				return true
			}
		}
	}
	if unit[0] == "месяц" && number == "6" && strings.Contains(strings.ToLower(text), "полгод") {
		return true
	}
	ws := words(text)
	for at, w := range ws {
		isUnit := false
		for _, stem := range unit {
			isUnit = isUnit || strings.HasPrefix(string(w), stem)
		}
		if !isUnit {
			continue
		}
		from, to := max(0, at-unitReach), min(len(ws), at+unitReach)
		var b strings.Builder
		for _, near := range ws[from:to] {
			b.WriteString(string(near) + " ")
		}
		if slices.Contains(spokenNumbers(b.String()), number) {
			return true
		}
	}
	return false
}

// oneUnits are the units whose "one" is said without the number: "сантиметр
// геля", "раз в день", "по таблетке".
var oneUnits = []struct{ written, said []string }{
	{[]string{"раз", "р/"}, []string{"раз в", "кажд", "ежедневн", "в день", "в сутки", "однократно"}},
	{[]string{"см", "сантим"}, []string{"сантим", " см"}},
	{[]string{"таб"}, []string{"по таблетк", "по таблеточк", "таблетку", "таблеточку"}},
	{[]string{"мерн", "лож"}, []string{"лож"}},
	{[]string{"капс"}, []string{"по капсуле", "капсулу"}},
	{[]string{"капл", "капел"}, []string{"по капле", "по капельке", "капельку"}},
	{[]string{"мл"}, []string{"мл", "миллилитр"}},
	{[]string{"нед"}, []string{"недел"}},
	{[]string{"мес"}, []string{"месяц"}},
	{[]string{"кг"}, []string{"на килограмм", "на кг", "на кило"}},
}

// oneHeard reports whether phrase i says "one" of what after starts with.
func (e *evidence) oneHeard(i int, after string) bool {
	after = strings.ToLower(strings.TrimLeft(after, "  -–—"))
	said := " " + strings.ToLower(e.text[i])
	for _, u := range oneUnits {
		for _, w := range u.written {
			if strings.HasPrefix(after, w) {
				return containsAny(said, u.said)
			}
		}
	}
	return false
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
	for _, name := range namesIn(text) {
		w := strings.ToLower(strings.ReplaceAll(name, "ё", "е"))
		if !e.heard[w] && !e.nearWord(w) && !slices.Contains(names, name) {
			names = append(names, name)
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

// partly reports a piece that fails the check but has most of its words said
// near what it cites: misheard or misplaced, not made up.
func (e *evidence) partly(text string, sources []int) bool {
	near, hit := e.window(sources), 0
	ws := stems(text)
	for w := range ws {
		if near[w] {
			hit++
		}
	}
	return len(ws) > 0 && 2*hit >= len(ws)
}

// clauseRe is a piece that leans on the one before it and means nothing alone.
var clauseRe = regexp.MustCompile(`(?i)^\s*(?:котор|что |чтобы|возможно|если|когда|хотя|так как|потому|поскольку|после чего|из-за|при |но |а |и |особенно|например|либо|или )`)

// omnibusPieces is how many pieces make a fact a list of everything at once.
const omnibusPieces = 4

// checkFact checks one fact of a part. A fact is a sentence: it stays whole when
// its words were said, and is cut piece by piece only when something in it was
// not; then a clause that lost its beginning goes too.
func (e *evidence) checkFact(text string, sources []int) (string, []int) {
	if !e.doseHeard("", text, sources) {
		// A figure said of something else: keep the pieces without it.
		parts, seps := pieces(text)
		var b strings.Builder
		for i, p := range parts {
			if !e.doseHeard("", p, sources) {
				if i == 0 {
					return "", nil
				}
				continue
			}
			if b.Len() > 0 {
				b.WriteString(seps[i])
			}
			b.WriteString(p)
		}
		text = b.String()
	}
	parts, seps := pieces(text)
	// A list of everything at once ("не кастрирован, прививок не было, аппетит
	// сохранён") is where the model fills in what nobody said: such a fact is
	// never taken on the strength of its other pieces.
	omnibus := len(parts) >= omnibusPieces
	if at, ok := e.saidWhole(text, sources); ok && !omnibus {
		return text, at
	}
	if len(parts) < 2 {
		return e.check(text, sources, false)
	}
	near := e.window(sources)
	var b strings.Builder
	last := true
	var backed []int
	for i, p := range parts {
		kept, src := e.check(p, sources, false)
		if kept != "" && negated(p) && !e.said(p, near) {
			kept = "" // "прививок не было" of a talk about vaccines elsewhere
		}
		if kept == "" {
			if i == 0 && !omnibus {
				return "", nil
			}
			last = false
			continue
		}
		if !last && clauseRe.MatchString(p) {
			continue
		}
		last = true
		if b.Len() > 0 {
			b.WriteString(seps[i])
		}
		b.WriteString(kept)
		for _, s := range src {
			if !slices.Contains(backed, s) {
				backed = append(backed, s)
			}
		}
	}
	slices.Sort(backed)
	return strings.TrimSpace(b.String()), backed
}

// saidWhole reports a text nearly all of which was said near what it cites:
// every name and number, half of its words near, three quarters anywhere.
func (e *evidence) saidWhole(text string, sources []int) ([]int, bool) {
	if len(sources) == 0 || counted(sources) || !e.said(text, e.window(sources)) {
		return nil, false
	}
	ws, unheard := stems(text), 0
	for w := range ws {
		if !e.all[w] {
			unheard++
		}
	}
	return slices.Clone(sources), 4*unheard <= len(ws)
}

// allHeard reports that every word of text, but the short ones, was said
// somewhere in the appointment, allowing for a recognition slip.
func (e *evidence) allHeard(text string) bool {
	for _, w := range words(text) {
		if len(w) < 6 || e.all[stem(w)] {
			continue
		}
		if s := string(w); !e.heard[s] && !e.nearWord(s) {
			return false
		}
	}
	return true
}

// backedLoosely reports a text another reading has confirmed against its
// phrases ("увеличить потребление воды" for "надо заставлять пить больше"): the
// model's own words may be in it, but not its own drugs and doses, and half of
// the words must have been said.
func (e *evidence) backedLoosely(text string, sources []int) bool {
	return len(sources) > 0 && !e.inventsDrug(text) && e.namesHeard(text) &&
		e.doseHeard("", text, sources) && e.unitsHeard(text, sources) && e.partly(text, sources)
}

// drugRe is how the names of drugs end: празиквантел, метронидазол, амоксициллин.
var drugRe = regexp.MustCompile(`(?:ин|ол|ел|ил|ам|он|ид|ен|кс|акт|лан|вет|форт|зон|зона|зоном|ином|олом|елом)$`)

// inventsDrug reports a word that looks like a drug and was said nowhere in the
// appointment.
func (e *evidence) inventsDrug(text string) bool {
	for _, w := range words(text) {
		if s := string(w); len(w) >= 6 && drugRe.MatchString(s) && !e.heard[s] && !e.nearWord(s) && !e.all[stem(w)] {
			return true
		}
	}
	return false
}

// doseUnits are the units only a dose has, by how they are written and said.
var doseUnits = []struct {
	written *regexp.Regexp
	said    []string
}{
	{regexp.MustCompile(`(?i)\d\s*мг(?:[^\p{L}]|$)`), []string{"мг", "миллиграм", "милиграм"}},
	{regexp.MustCompile(`(?i)\d\s*мл(?:[^\p{L}]|$)`), []string{"мл", "миллилитр", "милилитр", "кубик", "куб"}},
	{regexp.MustCompile(`(?i)однократно`), []string{"однократно", "один раз", "разово", "1 раз"}},
}

// unitsHeard reports whether the dose units of text were said near its phrases.
func (e *evidence) unitsHeard(text string, sources []int) bool {
	for _, u := range doseUnits {
		if !u.written.MatchString(text) {
			continue
		}
		ok := false
		for _, s := range sources {
			for j := max(0, s-doseReach); j <= min(len(e.text)-1, s+doseReach); j++ {
				ok = ok || containsAny(strings.ToLower(e.text[j]), u.said)
			}
		}
		if !ok {
			return false
		}
	}
	return true
}

// checkPrescription is checkItem that keeps a prescription as it is written when
// it was said whole, doses included.
func (e *evidence) checkPrescription(text string, sources []int) (string, []int) {
	if at, ok := e.saidWhole(text, sources); ok && e.doseHeard("", text, sources) {
		return text, at
	}
	return e.checkItem(text, sources)
}

var (
	weightRe = regexp.MustCompile(`(?i)\d+(?:[.,]\d+)?\s*(?:кг|кило\p{L}*|грамм\p{L}*|гр?)(?:[^\p{L}]|$)(?:\s*\d+\s*(?:грамм\p{L}*|гр?)(?:[^\p{L}]|$))?`)
	tempRe   = regexp.MustCompile(`\d{2}(?:[.,]\d+)?`)
)

// checkMeasure keeps a weight or a temperature: the figure alone, said near the
// phrases it cites.
func (e *evidence) checkMeasure(text string, sources []int, re *regexp.Regexp) (string, []int) {
	m := strings.TrimRight(strings.TrimSpace(re.FindString(text)), " .,;)")
	if m == "" || len(sources) == 0 || !e.doseHeard("", m, sources) {
		return "", nil
	}
	return m, sources
}
