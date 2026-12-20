package card

import (
	"bufio"
	"encoding/json"
	"fmt"
	"os"
	"regexp"
	"slices"
	"strings"
	"unicode/utf8"
)

// Drugs is a clinic's list of drug names, one per line. Speech recognition
// garbles names it has not learned («Диксометазон», «Селофорт»); a word close
// to one name of the clinic's list, and to no other, is read as that name.
// It costs no request to the model: the card takes no longer.
type Drugs struct {
	names []drugName
}

type drugName struct {
	key   []rune // lower case, ё as е
	shown string
}

// DrugFix is a word of the recording read as a name from the clinic's list.
type DrugFix struct {
	Line  int
	Heard string
	Name  string
}

// drugMinLen is the shortest word read as a drug name: a short word is too
// near too many others.
const drugMinLen = 6

// ParseDrugs reads names one per line; blank lines and lines starting with #
// are skipped.
func ParseDrugs(text string) *Drugs {
	d := &Drugs{}
	seen := map[string]bool{}
	sc := bufio.NewScanner(strings.NewReader(text))
	for sc.Scan() {
		name := strings.TrimSpace(sc.Text())
		if name == "" || strings.HasPrefix(name, "#") {
			continue
		}
		key := drugKey(name)
		if utf8.RuneCountInString(key) < drugMinLen-1 || seen[key] {
			continue
		}
		seen[key] = true
		d.names = append(d.names, drugName{key: []rune(key), shown: name})
	}
	return d
}

// LoadDrugs reads a list written for ParseDrugs.
func LoadDrugs(path string) (*Drugs, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	d := ParseDrugs(string(raw))
	if len(d.names) == 0 {
		return nil, fmt.Errorf("%s: no drug names", path)
	}
	return d, nil
}

func (d *Drugs) Len() int {
	if d == nil {
		return 0
	}
	return len(d.names)
}

var drugWordRe = regexp.MustCompile(`[А-Яа-яЁё]+(?:-[А-Яа-яЁё]+)?`)

func drugKey(s string) string {
	return strings.ReplaceAll(strings.ToLower(s), "ё", "е")
}

// Correct returns a copy of lines with garbled names put right, and what was
// put right. The lines themselves are left as they are.
func (d *Drugs) Correct(lines []Line) ([]Line, []DrugFix) {
	if d.Len() == 0 {
		return lines, nil
	}
	var fixes []DrugFix
	out := lines
	for i, l := range lines {
		changed := false
		text := drugWordRe.ReplaceAllStringFunc(l.Text, func(w string) string {
			name, ok := d.match(w)
			if !ok {
				return w
			}
			changed = true
			fixes = append(fixes, DrugFix{Line: i, Heard: w, Name: name})
			return name
		})
		if changed {
			if &out[0] == &lines[0] {
				out = slices.Clone(lines)
			}
			out[i].Text = text
		}
	}
	return out, fixes
}

// match finds the one name a heard word stands for. A word that already is a
// name of the list, in any case ending, is left alone.
func (d *Drugs) match(word string) (string, bool) {
	w := []rune(drugKey(word))
	if len(w) < drugMinLen {
		return "", false
	}
	best, bestCost, tie := -1, 99.0, false
	for i, n := range d.names {
		if sameName(w, n.key) {
			return "", false
		}
		if n.key[0] != w[0] {
			continue
		}
		c := nameCost(w, n.key)
		switch {
		case c < bestCost:
			best, bestCost, tie = i, c, false
		case c == bestCost:
			tie = true
		}
	}
	if best < 0 || tie || bestCost > allowedCost(len(d.names[best].key)) {
		return "", false
	}
	return d.names[best].shown, true
}

// allowedCost is how far a heard word may be from a name of n letters: a name
// of up to eight letters only takes a vowel or a voiced consonant heard for its
// pair, a longer one up to two slips. One slip more in a short name turns other
// drugs into it: «триотик» (ПреОтик) is a slip from Триттико.
func allowedCost(n int) float64 {
	switch {
	case n <= 8:
		return 0.5
	case n <= 10:
		return 1.5
	}
	return 2
}

// endings are the letters a Russian case ending is made of.
const endings = "аеиоуыэюяйьмхвг"

// wordTrims are the heard word with up to three ending letters cut off.
func wordTrims(w []rune) [][]rune {
	out := [][]rune{w}
	for k := 1; k <= 3 && len(w)-k >= drugMinLen-1; k++ {
		if !strings.ContainsRune(endings, w[len(w)-k]) {
			break
		}
		out = append(out, w[:len(w)-k])
	}
	return out
}

// nameTrims are a name and, ending in a vowel, the name without it:
// «Кладакса» is said «Кладаксу».
func nameTrims(n []rune) [][]rune {
	out := [][]rune{n}
	if strings.ContainsRune("аеиоуыяю", n[len(n)-1]) {
		out = append(out, n[:len(n)-1])
	}
	return out
}

// sameName tells a name said in another case: «Дексаметазона» is Дексаметазон.
func sameName(w, name []rune) bool {
	for _, a := range wordTrims(w) {
		for _, b := range nameTrims(name) {
			if string(a) == string(b) {
				return true
			}
		}
	}
	return false
}

// nameCost is how far a heard word is from a name. A word that only parts
// from the name in its last two letters is an ordinary word made from the
// same root («успокоить» and Успокоин, «корней» and Корнам) unless it is a
// pair slip («Оралвед»).
func nameCost(w, name []rune) float64 {
	best := 99.0
	for _, a := range wordTrims(w) {
		for _, b := range nameTrims(name) {
			c := editCost(a, b)
			if c > 0.5 && commonPrefix(a, b) >= len(b)-2 {
				continue
			}
			best = min(best, c)
		}
	}
	return best
}

// pairs are the sounds speech recognition takes for each other: unstressed
// vowels and voiced and voiceless consonants.
var pairs = func() map[[2]rune]bool {
	m := map[[2]rune]bool{}
	for _, p := range []string{"ао", "еи", "ея", "иы", "дт", "бп", "гк", "вф", "зс", "жш"} {
		r := []rune(p)
		m[[2]rune{r[0], r[1]}], m[[2]rune{r[1], r[0]}] = true, true
	}
	return m
}()

// editCost is the edit distance where a sound heard for its pair costs half.
func editCost(a, b []rune) float64 {
	prev := make([]float64, len(b)+1)
	cur := make([]float64, len(b)+1)
	for j := range prev {
		prev[j] = float64(j)
	}
	for i := 1; i <= len(a); i++ {
		cur[0] = float64(i)
		for j := 1; j <= len(b); j++ {
			sub := 1.0
			switch {
			case a[i-1] == b[j-1]:
				sub = 0
			case pairs[[2]rune{a[i-1], b[j-1]}]:
				sub = 0.5
			}
			cur[j] = min(prev[j]+1, cur[j-1]+1, prev[j-1]+sub)
		}
		prev, cur = cur, prev
	}
	return prev[len(b)]
}

// AddDrugFixes shows the doctor each name put right that went into the card:
// the recording had another word there.
func AddDrugFixes(c *Card, fixes []DrugFix) {
	if c == nil || len(fixes) == 0 {
		return
	}
	raw, _ := json.Marshal(c.Sections)
	text := strings.ReplaceAll(strings.ToLower(string(raw)), "ё", "е")
	var add []Item
	seen := map[string]bool{}
	for _, f := range fixes {
		key := drugKey(f.Heard) + "→" + drugKey(f.Name)
		if seen[key] || !strings.Contains(text, drugKey(f.Name)) {
			continue
		}
		seen[key] = true
		add = append(add, Item{
			Text:    fmt.Sprintf("название препарата — в записи «%s», в карте «%s» по списку клиники", f.Heard, f.Name),
			Sources: []int{f.Line},
		})
	}
	c.Doubts = append(add, c.Doubts...)
	c.Doubts = c.Doubts[:min(len(c.Doubts), maxDoubts)]
}
