package card

import (
	"regexp"
	"slices"
	"strconv"
	"strings"
)

func itoa(n int) string { return strconv.Itoa(n) }

// fact is one thing the card says: a plain field's value is a list of them
// ("факт; факт"), a list field's item is one. Templates are filled from facts,
// not from whole fields, so an answer points at the very phrase behind it and
// a fact no field took can be named.
type fact struct {
	key, title, text string
	sources          []int
	origin           string
}

// line is the fact as the model reads it.
func (f fact) line() string { return f.title + ": " + f.text }

// cardFacts splits the card into facts, each with its own phrases: a field
// cites up to a dozen for all it says.
func cardFacts(c *Card, ev *evidence) []fact {
	var out []fact
	if c == nil {
		return nil
	}
	for _, s := range c.Sections {
		for _, f := range s.Fields {
			if f.List {
				for _, it := range f.Items {
					out = append(out, fact{f.Key, f.Title, it.Text, ev.locate(it.Text, it.Sources), f.Origin})
				}
				continue
			}
			if f.Value == nil {
				continue
			}
			for _, t := range splitFacts(dropUnknown(*f.Value)) {
				if bareRe.MatchString(t) {
					continue
				}
				out = append(out, fact{f.Key, f.Title, t, ev.locate(t, f.Sources), f.Origin})
			}
		}
	}
	return out
}

// splitFacts splits a value at ";" and line breaks, outside parentheses.
func splitFacts(text string) []string {
	var out []string
	depth, start := 0, 0
	add := func(end int) {
		if t := strings.TrimSpace(text[start:end]); t != "" {
			out = append(out, t)
		}
	}
	for i := 0; i < len(text); i++ {
		switch text[i] {
		case '(':
			depth++
		case ')':
			depth = max(0, depth-1)
		case ';', '\n':
			if depth == 0 || text[i] == '\n' {
				add(i)
				start = i + 1
				depth = 0
			}
		}
	}
	add(len(text))
	return out
}

// unknownRe is the model saying that it does not know: "ЧСС — не указана".
var unknownRe = regexp.MustCompile(`(?i)(?:не указан|не упомин|не уточн|не назван|не сообщ|не прозвуч|нет информации|нет данных|нет сведений|информация отсутств)`)

// dropUnknown leaves out the pieces that only say nothing was said: an empty
// field tells the doctor the same.
//
// A fact that starts with it goes whole: what follows "анализы — не указаны,
// рвоты, поноса" has lost its "нет" and would read as the opposite.
func dropUnknown(text string) string {
	if !unknownRe.MatchString(text) {
		return text
	}
	var out []string
	for _, f := range splitFacts(text) {
		parts, seps := pieces(f)
		var b strings.Builder
		for i, p := range parts {
			if unknownRe.MatchString(p) {
				if i == 0 {
					break
				}
				continue
			}
			if b.Len() > 0 {
				b.WriteString(seps[i])
			}
			b.WriteString(p)
		}
		if b.Len() > 0 {
			out = append(out, strings.TrimSpace(b.String()))
		}
	}
	return strings.Join(out, "; ")
}

// bareRe is a measure without its value: "ЧСС".
var bareRe = regexp.MustCompile(`(?i)^(?:чсс|чдд|снк|пульс|вес|температура|дыхание)[\s:—–-]*$`)

// maxLocated is how many phrases one fact points at.
const maxLocated = 2

// wordKey cuts a word to what its case forms share; "" for a word too short
// to tell anything.
func wordKey(w []rune) string {
	switch {
	case len(w) >= 5:
		return string(w[:len(w)-max(1, len(w)/4)])
	case len(w) == 4:
		return string(w[:3])
	}
	return ""
}

// overlap counts how many of keys begin a word of the phrase.
func overlap(keys []string, phrase [][]rune) int {
	n := 0
	for _, k := range keys {
		for _, w := range phrase {
			if strings.HasPrefix(string(w), k) {
				n++
				break
			}
		}
	}
	return n
}

// locate narrows sources to the phrases that carry text's own words, looking
// also at their neighbours: what the doctor hears on "play the source" must be
// the fact itself, not the field's first phrase. Sources none of which share a
// word with it are kept as they are, the first few.
func (e *evidence) locate(text string, sources []int) []int {
	if len(sources) == 0 {
		return []int{}
	}
	var keys []string
	for _, w := range words(text) {
		if k := wordKey(w); k != "" && !slices.Contains(keys, k) {
			keys = append(keys, k)
		}
	}
	numbers := map[string]bool{}
	for _, d := range digitsRe.FindAllString(text, -1) {
		if k := numberKey(d); k != "1" {
			numbers[k] = true
		}
	}
	type scored struct{ at, score int }
	var all []scored
	seen := map[int]bool{}
	look := func(at int) {
		if seen[at] {
			return
		}
		seen[at] = true
		score := 2 * overlap(keys, words(e.text[at]))
		if len(numbers) > 0 {
			for _, n := range spokenNumbers(e.text[at]) {
				if numbers[n] {
					score += 2
					break
				}
			}
		}
		if score > 0 && slices.Contains(sources, at) {
			score++ // the cited one wins a tie with its neighbour
		}
		if score > 0 {
			all = append(all, scored{at, score})
		}
	}
	best := 0
	for _, s := range sources {
		for at := max(0, s-citeReach); at <= min(len(e.text)-1, s+citeReach); at++ {
			look(at)
		}
	}
	for _, s := range all {
		best = max(best, s.score)
	}
	// The cited phrases hold less than half of the words: the model cited the
	// wrong ones, and the right one is wherever the words are.
	if best < len(keys)+len(numbers) {
		for at := range e.text {
			look(at)
		}
	}
	if len(all) == 0 {
		return slices.Clone(sources[:min(len(sources), maxLocated)])
	}
	slices.SortStableFunc(all, func(a, b scored) int {
		if a.score != b.score {
			return b.score - a.score
		}
		return a.at - b.at
	})
	var out []int
	for _, s := range all {
		if len(out) == maxLocated || 2*s.score <= all[0].score {
			break
		}
		out = append(out, s.at)
	}
	slices.Sort(out)
	return out
}
