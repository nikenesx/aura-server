package card

import (
	"context"
	"fmt"
	"log/slog"
	"math"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
)

// maxDoubts caps what is shown for the doctor to check: a long list is not read.
const maxDoubts = 8

// priceRe is what a service costs: said to the owner, not for the card.
var priceRe = regexp.MustCompile(`(?i)\s*[(—–-]?\s*(?:около\s+)?\d[\d\s]*(?:руб\p{L}*|₽)\.?\)?`)

// maxPrescriptions caps the prescriptions of one card.
const maxPrescriptions = 40

// assemble puts the facts of all parts into a card. Facts are checked against
// the phrases they cite, repeats are dropped, and prescriptions told in several
// places become one item each.
func (g *Generator) assemble(ctx context.Context, facts []found, marks map[int]string, lines []Line, roles map[string]string, patientSpecies string) (*Card, error) {
	c := g.fill(nil, lines)
	for s := range c.Roles {
		if r := roles[s]; r == RoleDoctor || r == RoleOwner {
			c.Roles[s] = r
		}
	}
	ev := newEvidence(lines)
	byField := map[string][]Item{}
	verbatim := map[string]bool{}
	titles := map[string]string{}
	for _, s := range g.template.Sections {
		for _, f := range s.Fields {
			verbatim[f.Key], titles[f.Key] = f.Verbatim, f.Title
		}
	}
	doubt := func(f found) {
		if len(f.Sources) > 0 && !emptyFactRe.MatchString(f.Text) && !ev.inventsDrug(f.Text) {
			c.Doubts = append(c.Doubts, Item{Text: titles[f.Field] + ": " + f.Text, Sources: f.Sources})
		}
	}
	confirmed, err := g.confirm(ctx, facts, lines, roles)
	if err != nil {
		return nil, err
	}
	kind := patientKind(patientSpecies, facts)
	for i, f := range facts {
		slog.Debug("card fact", "field", f.Field, "about", f.About, "confirmed", confirmed[i], "verdict", judge(f, marks, confirmed[i]), "text", f.Text, "sources", f.Sources)
		if emptyFactRe.MatchString(f.Text) && f.Field != "anamnesis" && f.Field != "complaints" {
			continue
		}
		v := judge(f, marks, confirmed[i])
		if other := otherKind(f.Text, kind); other != "" && !slices.Contains(headerFields, f.Field) {
			slog.Debug("left out a fact about another kind of animal", "field", f.Field, "kind", other, "text", f.Text)
			continue
		}
		if f.Field == "sex" {
			if f.Text = sexOf(f.Text); f.Text == "" {
				continue
			}
		}
		if v == dropFact {
			slog.Debug("left out a fact not about the patient", "field", f.Field, "text", f.Text)
			continue
		}
		if f.Field == "examination" {
			// The weight is as often told among the findings.
			if m := weighedRe.FindString(f.Text); m != "" {
				if w, at := ev.checkMeasure(m, f.Sources, weightRe); w != "" {
					byField["weight"] = addFact(byField["weight"], Item{Text: w, Sources: at})
				}
			}
		}
		text, sources := f.Text, f.Sources
		switch {
		case verbatim[f.Field]:
			if !wordsInSources(text, sources, lines) {
				text = ""
			}
		case f.Field == "recommendations":
			text, sources = ev.checkPrescription(text, sources)
		case f.Field == "weight":
			text, sources = ev.checkMeasure(text, sources, weightRe)
		case f.Field == "temperature":
			text, sources = ev.checkMeasure(text, sources, tempRe)
		case f.Field == "diagnosis" || f.Field == "differential_diagnosis":
			// A disease is its name: one the recording does not have is not
			// "corrected", it is made up ("фипроник" is no "перитонит").
			text, sources = ev.checkFact(dropUnknown(text), sources)
			if text != "" && !ev.allHeard(text) {
				text = ""
			}
		default:
			text, sources = ev.checkFact(dropUnknown(text), sources)
		}
		if f.Text = priceRe.ReplaceAllString(f.Text, ""); text == "" && confirmed[i] == confirmYes &&
			slices.Contains(planFields, f.Field) && ev.backedLoosely(f.Text, f.Sources) {
			text, sources = f.Text, f.Sources
		}
		if text == "" {
			if ev.partly(f.Text, f.Sources) && slices.Contains([]string{"diagnosis", "tests", "recommendations"}, f.Field) {
				doubt(f)
			} else {
				slog.Warn("dropped a fact not said in the transcript", "field", f.Field, "text", f.Text)
			}
			continue
		}
		if v == doubtFact {
			f.Text, f.Sources = text, sources
			doubt(f)
			continue
		}
		byField[f.Field] = addFact(byField[f.Field], Item{Text: trimFact(priceRe.ReplaceAllString(text, "")), Sources: sources})
	}

	// The last four look at different fields, so they are asked at once.
	var recs, diagnoses, weight []Item
	weights := append(slices.Clone(byField["weight"]), weighed(lines)...)
	recsBefore, diagnosesBefore := byField["recommendations"], byField["diagnosis"]
	if err := together(
		func() error { return g.dropRepeats(ctx, byField) },
		func() (err error) { recs, err = g.joinSame(ctx, recsBefore, ev, 3); return },
		func() (err error) { diagnoses, err = g.joinSame(ctx, diagnosesBefore, ev, 2); return },
		func() (err error) { weight, err = g.pickWeight(ctx, weights, lines, roles); return },
	); err != nil {
		return nil, err
	}
	byField["recommendations"], byField["diagnosis"] = recs, diagnoses
	byField["weight"] = weight

	for si := range c.Sections {
		for fi := range c.Sections[si].Fields {
			f := &c.Sections[si].Fields[fi]
			items := byField[f.Key]
			if len(items) == 0 {
				continue
			}
			if f.List {
				f.Items = items[:min(len(items), maxPrescriptions)]
				continue
			}
			if si == 0 { // the header: one value, not a list of facts
				items = items[:1]
			}
			value := make([]string, len(items))
			for i, it := range items {
				value[i] = it.Text
				for _, s := range it.Sources {
					if !slices.Contains(f.Sources, s) {
						f.Sources = append(f.Sources, s)
					}
				}
			}
			text := strings.Join(value, "; ")
			slices.Sort(f.Sources)
			f.Value = &text
		}
	}
	c.Doubts = slices.DeleteFunc(c.Doubts, func(d Item) bool {
		for _, items := range byField {
			for _, it := range items {
				if sameFact(d.Text, it.Text) {
					return true // said of the patient elsewhere
				}
			}
		}
		return false
	})
	var doubts []Item
	for _, d := range c.Doubts {
		doubts = addFact(doubts, d)
	}
	c.Doubts = doubts[:min(len(doubts), maxDoubts)]
	dropOwnerThatIsThePet(c)
	c.Text = render(c)
	return c, nil
}

// together runs the steps at once and returns the first error.
func together(steps ...func() error) error {
	errs := make([]error, len(steps))
	var wg sync.WaitGroup
	for i, step := range steps {
		wg.Add(1)
		go func() {
			defer wg.Done()
			errs[i] = step()
		}()
	}
	wg.Wait()
	for _, err := range errs {
		if err != nil {
			return err
		}
	}
	return nil
}

func trimFact(text string) string { return strings.TrimRight(strings.TrimSpace(text), " .;,") }

// factWords are the words that tell one fact from another, cut to what their
// case forms share.
func factWords(text string) map[string]bool {
	out := map[string]bool{}
	for _, w := range words(text) {
		if k := wordKey(w); k != "" && !slices.Contains(factNoise, k) {
			out[k] = true
		}
	}
	return out
}

// factNoise are the words any prescription has.
var factNoise = []string{"ден", "дне", "дня", "раз", "раза", "дав", "дава", "через", "нед", "неде", "недел", "меся", "врач", "при", "посл", "пере", "пер", "для", "мож", "можн", "нуж", "нужн", "кот", "кош", "кошк", "соба", "соб", "живо", "живот", "животн"}

func factNumbers(text string) map[string]bool {
	out := map[string]bool{}
	for _, d := range digitsRe.FindAllString(text, -1) {
		out[numberKey(d)] = true
	}
	return out
}

func subset(a, b map[string]bool) bool {
	for k := range a {
		if !b[k] {
			return false
		}
	}
	return true
}

func common(a, b map[string]bool) int {
	n := 0
	for k := range a {
		if b[k] {
			n++
			continue
		}
		for o := range b { // "зубов" keeps "зубо", "зуба" keeps "зуб"
			if d := len([]rune(k)) - len([]rune(o)); d >= -1 && d <= 1 && (strings.HasPrefix(k, o) || strings.HasPrefix(o, k)) {
				n++
				break
			}
		}
	}
	return n
}

// sameFact reports that a and b say the same: nearly all words of the shorter
// are in the longer, with its numbers and its "не".
func sameFact(a, b string) bool {
	wa, wb := factWords(a), factWords(b)
	if len(wa) > len(wb) {
		a, b, wa, wb = b, a, wb, wa
	}
	if len(wa) == 0 {
		return strings.EqualFold(strings.TrimSpace(a), strings.TrimSpace(b))
	}
	return 5*common(wa, wb) >= 4*len(wa) && subset(factNumbers(a), factNumbers(b)) && negated(a) == negated(b)
}

func negated(text string) bool {
	for _, w := range words(text) {
		if s := string(w); s == "не" || s == "нет" || s == "без" {
			return true
		}
	}
	return false
}

// addFact appends it unless the list says it already; of two the same the
// fuller stays, with the phrases of both.
func addFact(list []Item, it Item) []Item {
	for i := range list {
		if sameFact(list[i].Text, it.Text) {
			list[i] = mergeItems(list[i], it)
			return list
		}
	}
	return append(list, it)
}

func mergeItems(a, b Item) Item {
	out := a
	if len(factWords(b.Text)) > len(factWords(a.Text)) {
		out.Text = b.Text
	}
	out.Sources = slices.Clone(a.Sources)
	for _, s := range b.Sources {
		if !slices.Contains(out.Sources, s) && len(out.Sources) < maxSources {
			out.Sources = append(out.Sources, s)
		}
	}
	slices.Sort(out.Sources)
	return out
}

// repeatFields are the fields that gather facts from all over the appointment.
var repeatFields = []string{"complaints", "anamnesis", "examination", "differential_diagnosis", "prognosis", "tests"}

const repeatPrompt = `Перед тобой записи из карты ветеринарного приёма, по полям. Некоторые говорят одно и то же разными словами. Для каждой записи выбери номер более ранней записи того же поля, которую она повторяет (сообщает то же самое и не добавляет ничего нового), или 0, если запись сообщает что-то своё. Похожие записи о разном («рвота была однократно» и «рвота с пеной», разные зубы, разные анализы) — не повтор. Если сомневаешься, выбери 0.
Ответ — объект: номер записи и выбранный номер.`

// dropRepeats asks which facts of a field repeat each other, and drops those
// that really add nothing: the words are compared too.
func (g *Generator) dropRepeats(ctx context.Context, byField map[string][]Item) error {
	type ref struct {
		key string
		at  int
	}
	var refs []ref
	var b strings.Builder
	var props orderedProps
	var required []string
	for _, key := range repeatFields {
		if len(byField[key]) < 2 {
			continue
		}
		fmt.Fprintf(&b, "%s:\n", key)
		allowed := []int{0}
		for at, it := range byField[key] {
			refs = append(refs, ref{key, at})
			n := len(refs)
			fmt.Fprintf(&b, "%d. %s\n", n, it.Text)
			if len(allowed) > 1 {
				props.set(itoa(n), map[string]any{"type": "integer", "enum": slices.Clone(allowed)})
				required = append(required, itoa(n))
			}
			allowed = append(allowed, n)
		}
	}
	if len(required) == 0 {
		return nil
	}
	var got map[string]int
	err := g.ask(ctx, "fact_repeats", repeatPrompt, b.String(),
		map[string]any{"type": "object", "properties": props, "required": required, "additionalProperties": false}, 1500, &got)
	if err != nil {
		return err
	}
	gone := map[ref]bool{}
	for n := len(refs); n > 0; n-- { // from the end, so a chain folds into its first
		of := got[itoa(n)]
		if of < 1 || of >= n {
			continue
		}
		from, to := refs[n-1], refs[of-1]
		if from.key != to.key {
			continue
		}
		a, bb := byField[to.key][to.at], byField[from.key][from.at]
		wa, wb := factWords(a.Text), factWords(bb.Text)
		if 2*common(wa, wb) < min(len(wa), len(wb)) || negated(a.Text) != negated(bb.Text) {
			continue
		}
		na, nb := factNumbers(a.Text), factNumbers(bb.Text)
		if !subset(na, nb) && !subset(nb, na) {
			continue
		}
		merged := mergeItems(a, bb)
		if !subset(na, factNumbers(merged.Text)) || !subset(nb, factNumbers(merged.Text)) {
			continue
		}
		byField[to.key][to.at] = merged
		gone[from] = true
	}
	for _, key := range repeatFields {
		var left []Item
		for at, it := range byField[key] {
			if !gone[ref{key, at}] {
				left = append(left, it)
			}
		}
		byField[key] = left
	}
	return nil
}

const groupPrompt = `Перед тобой записи, выписанные из разных мест одного ветеринарного приёма. Об одном и том же препарате, деле или болезни врач мог сказать несколько раз, и каждый раз добавить своё: сначала назвать, потом сказать дозу, потом повторить в конце. Для каждой записи выбери номер самой ранней записи о том же препарате, деле или болезни, или 0, если о нём сказано впервые. Разные препараты, разные анализы, разные советы, разные болезни — не одно и то же. Если сомневаешься, выбери 0.
Ответ — объект: номер записи и выбранный номер.`

const joinPrompt = `Из нескольких записей врача об одном и том же собери одну: для назначения — что назначено, доза, как давать, сколько раз, сколько дней, условия; для болезни — название и где. Сохрани все названия, цифры и условия из записей, ничего не добавляй и не повторяй дважды одно и то же. Пиши коротко, словами записей.
Ответ — объект: номер записи и её текст.`

// joinSame puts together what was said of one prescription, or one disease, in
// several places, at most most records into one. A joined text that lost a
// figure or a name is not used: the records then stay apart, so nothing is lost
// either way.
func (g *Generator) joinSame(ctx context.Context, items []Item, ev *evidence, most int) ([]Item, error) {
	if len(items) < 2 {
		return items, nil
	}
	var b strings.Builder
	var props orderedProps
	var required []string
	allowed := []int{0}
	for i, it := range items {
		fmt.Fprintf(&b, "%d. %s\n", i+1, it.Text)
		if i > 0 {
			props.set(itoa(i+1), map[string]any{"type": "integer", "enum": slices.Clone(allowed)})
			required = append(required, itoa(i+1))
		}
		allowed = append(allowed, i+1)
	}
	var got map[string]int
	err := g.ask(ctx, "same_records", groupPrompt, b.String(),
		map[string]any{"type": "object", "properties": props, "required": required, "additionalProperties": false}, 800, &got)
	if err != nil {
		return nil, err
	}
	group := make([]int, len(items))
	members := map[int][]int{}
	for i, it := range items {
		group[i] = i
		if of := got[itoa(i+1)] - 1; of >= 0 && of < i {
			root := group[of]
			if len(members[root]) >= most {
				root = i
			} else if common(factWords(items[root].Text), factWords(it.Text)) > 0 || common(factWords(items[of].Text), factWords(it.Text)) > 0 {
				group[i] = root
			}
		}
		members[group[i]] = append(members[group[i]], i)
	}
	var q strings.Builder
	props, required = orderedProps{}, nil
	for root := range items {
		if len(members[root]) < 2 {
			continue
		}
		key := itoa(root + 1)
		fmt.Fprintf(&q, "Запись %s:\n", key)
		for _, i := range members[root] {
			fmt.Fprintf(&q, "- %s\n", items[i].Text)
		}
		props.set(key, map[string]any{"type": "string", "maxLength": maxItemChars})
		required = append(required, key)
	}
	texts := map[string]string{}
	if len(required) > 0 {
		err := g.ask(ctx, "joined_records", joinPrompt, q.String(),
			map[string]any{"type": "object", "properties": props, "required": required, "additionalProperties": false}, 2500, &texts)
		if err != nil {
			return nil, err
		}
	}
	var out []Item
	for root := range items {
		if len(members[root]) == 0 {
			continue
		}
		it := items[root]
		var all []string
		numbers, names := map[string]bool{}, map[string]bool{}
		for _, i := range members[root] {
			if i != root {
				it = mergeItems(it, items[i])
			}
			all = append(all, items[i].Text)
			for n := range factNumbers(items[i].Text) {
				numbers[n] = true
			}
			for _, n := range namesIn(items[i].Text) {
				names[strings.ToLower(n)] = true
			}
		}
		if len(all) > 1 {
			joined, sources := ev.checkPrescription(trimFact(texts[itoa(root+1)]), it.Sources)
			ok := joined != "" && subset(numbers, factNumbers(joined))
			for n := range names {
				ok = ok && strings.Contains(strings.ToLower(joined), n)
			}
			if ok {
				it = Item{Text: trimFact(joined), Sources: sources}
			} else {
				for _, i := range members[root] {
					out = append(out, items[i])
				}
				continue
			}
		}
		out = append(out, it)
	}
	return out, nil
}

// weighedRe is a weight among other findings: "вес — 7,3 кг".
var weighedRe = regexp.MustCompile(`(?i)вес[^\d;,.]{0,12}\d+(?:[.,]\d+)?\s*(?:кг|г)(?:[^\p{L}]|$)`)

// weighingRe is how the weighing itself sounds.
var weighingRe = regexp.MustCompile(`(?i)взве[сш]|завес|на вес(?:ы|ах)|наш вес|вес у (?:нас|него|неё|нее)|меняем вес`)

// weighed finds the weight where the weighing itself is heard: "Семь 280,
// кажется. Семь даже 300", "меняем вес на 3340".
func weighed(lines []Line) []Item {
	var out []Item
	for i, l := range lines {
		near := false
		for j := max(0, i-weighingReach); j <= min(len(lines)-1, i+weighingReach); j++ {
			near = near || weighingRe.MatchString(lines[j].Text)
		}
		if !near {
			continue
		}
		grams := kiloGrams(l.Text)
		if m := gramsRe.FindStringSubmatch(l.Text); m != nil {
			g, _ := strconv.Atoi(m[1])
			grams = append(grams, g)
		}
		for _, g := range grams {
			kg := strings.ReplaceAll(strconv.FormatFloat(float64(g)/1000, 'f', -1, 64), ".", ",")
			out = append(out, Item{Text: kg + " кг", Sources: []int{i}})
		}
	}
	return out
}

// weighingReach is how many phrases after stepping on the scales the figure may come.
const weighingReach = 3

var gramsRe = regexp.MustCompile(`(?i)вес[^\d;]{0,20}(\d{4,5})(?:[^\d]|$)`)

const weightPrompt = `На ветеринарном приёме несколько раз звучали числа, похожие на вес животного: вес сегодня, вес раньше, предел дозировки препарата, прибавка. Выбери номер варианта, который врач получил, взвесив это животное сегодня. Если ни один не подходит, выбери 0.`

// pickWeight leaves the weight taken today of all that sounded like one.
func (g *Generator) pickWeight(ctx context.Context, items []Item, lines []Line, roles map[string]string) ([]Item, error) {
	// "Семь триста" gives both "7,3 кг" and its tail, "300 г".
	tails := map[string]bool{}
	for _, it := range items {
		if v, err := strconv.ParseFloat(numberKey(digitsRe.FindString(it.Text)), 64); err == nil && strings.Contains(it.Text, "к") && v > 1 {
			tails[strconv.Itoa(int(math.Round((v-math.Floor(v))*1000)))] = true
		}
	}
	items = slices.DeleteFunc(slices.Clone(items), func(it Item) bool {
		n := digitsRe.FindString(it.Text)
		return n == "" || !strings.Contains(strings.ToLower(it.Text), "к") && tails[n]
	})
	if len(items) < 2 {
		return items, nil
	}
	// Said while weighing: the exact figure, and of those the last.
	best, bestScore := -1, 0
	for i, it := range items {
		score := 0
		for _, s := range it.Sources {
			for j := max(0, s-citeReach); j <= min(len(lines)-1, s+citeReach); j++ {
				if weighingRe.MatchString(lines[j].Text) {
					score = 1
				}
			}
		}
		if score > 0 && strings.ContainsAny(it.Text, ".,") {
			score = 2
		}
		if score > 0 && score >= bestScore {
			best, bestScore = i, score
		}
	}
	if best >= 0 {
		return items[best : best+1], nil
	}
	var b strings.Builder
	allowed := []int{0}
	for i, it := range items {
		fmt.Fprintf(&b, "Вариант %d: %s\n", i+1, it.Text)
		from, to := it.Sources[0], it.Sources[0]
		b.WriteString(spokenLines(lines, roles, max(0, from-2), min(len(lines), to+3)) + "\n")
		allowed = append(allowed, i+1)
	}
	var got struct {
		Weight int `json:"weight"`
	}
	err := g.ask(ctx, "weight", weightPrompt, b.String(), map[string]any{
		"type": "object", "properties": map[string]any{"weight": map[string]any{"type": "integer", "enum": allowed}},
		"required": []string{"weight"}, "additionalProperties": false}, 50, &got)
	if err != nil || got.Weight < 1 || got.Weight > len(items) {
		return nil, err
	}
	return items[got.Weight-1 : got.Weight], nil
}

// kinds are the animals a doctor sees, by the words for them. A fact that names
// another kind than the patient's is about someone else: the owner's other pet,
// the patient before, a cat in the corridor.
var kinds = map[string][]string{
	"cat": {"кот", "кота", "коту", "котом", "коты", "котов", "котам", "кошка", "кошки", "кошку", "кошкой", "кошке", "кошек", "кошкам",
		"котенок", "котенка", "котенку", "котенком", "котята", "котят", "котятам", "кошачий", "кошачья", "кошачьего", "кошачьей", "кошачьи"},
	"dog": {"собака", "собаки", "собаку", "собакой", "собаке", "собак", "собакам", "пес", "пса", "псу", "псом", "щенок", "щенка", "щенку",
		"щенком", "щенки", "щенков", "собачий", "собачья", "собачьего", "собачьей", "собачьи"},
	"rat":    {"крыса", "крысы", "крысу", "крысой", "крысе", "крыс", "крысам", "крысенок", "крысиный"},
	"rabbit": {"кролик", "кролика", "кролику", "кроликом", "кролики", "кроликов", "крольчиха"},
}

// kindOf is the kind text names, "" when none or several.
func kindOf(text string) string {
	found := ""
	for _, w := range words(strings.ReplaceAll(strings.ToLower(text), "ё", "е")) {
		for k, forms := range kinds {
			if slices.Contains(forms, string(w)) {
				if found != "" && found != k {
					return ""
				}
				found = k
			}
		}
	}
	return found
}

// patientKind is the patient's kind: from the clinic's record, else from what
// the appointment said it is.
func patientKind(species string, facts []found) string {
	if k := kindOf(species); k != "" {
		return k
	}
	for _, f := range facts {
		if f.Field == "species" {
			if k := kindOf(f.Text); k != "" {
				return k
			}
		}
	}
	return ""
}

// otherKind is the kind of animal text names when it is not the patient's.
func otherKind(text, patient string) string {
	if patient == "" {
		return ""
	}
	for _, w := range words(strings.ReplaceAll(strings.ToLower(text), "ё", "е")) {
		for k, forms := range kinds {
			if k != patient && slices.Contains(forms, string(w)) {
				return k
			}
		}
	}
	return ""
}

// sexOf is a sex the model wrote, in the card's letters; "" for anything else
// ("кота", "собаки").
func sexOf(text string) string {
	switch t := strings.ToLower(strings.Trim(strings.TrimSpace(text), ".")); {
	case t == "м" || strings.HasPrefix(t, "муж") || strings.HasPrefix(t, "самец") || t == "мальчик" || strings.HasPrefix(t, "кобел"):
		return "М"
	case t == "ж" || strings.HasPrefix(t, "жен") || strings.HasPrefix(t, "самка") || t == "девочка" || strings.HasPrefix(t, "сук"):
		return "Ж"
	}
	return ""
}
