package card

import (
	"regexp"
	"slices"
	"strings"
)

// Kinds of a laid-out text.
const (
	// KindCard is the appointment card by the clinic's card template.
	KindCard = "card"
	// KindRecommendations is what the owner takes home.
	KindRecommendations = "recommendations"
)

// OriginTemplate marks a block whose value is the clinic's own ready wording
// from the template ("Состояние стабильное"), not what was said.
const OriginTemplate = "template"

// maxBlocks and maxDocChars bound a laid-out text a client sends back.
const (
	maxBlocks   = 400
	maxDocChars = 60000
)

// Doc is a text laid out by a template, block by block: each field of the
// template with its answer and the phrases the answer came from. Text gives
// the whole as it is pasted into the clinic's system.
type Doc struct {
	Blocks []Block `json:"blocks"`
	// Tail is the template's text after its last field.
	Tail string `json:"tail,omitempty"`
	// Rest is what the appointment says that no field of the template took. It
	// is shown to the doctor and is not part of the text.
	Rest []Item `json:"rest,omitempty"`
}

// Block is one field of a template.
type Block struct {
	// Head is the template's own text before the answer.
	Head string `json:"head"`
	// Sep goes between the head and the answer, when there is one to put.
	Sep   string `json:"sep,omitempty"`
	Value string `json:"value"`
	// Sources are the transcript phrases behind the answer, in order.
	Sources []int `json:"sources"`
	// Line is a one-line answer.
	Line bool `json:"line,omitempty"`
	// Optional fields are left as their head alone when there is no answer;
	// the others get a dash.
	Optional bool `json:"optional,omitempty"`
	// Key is the card field this block is a copy of, when it is one: the
	// doctor's edit of the block is then an edit of that field.
	Key string `json:"key,omitempty"`
	// Fields are the card fields the answer may come from, so a hint about a
	// field can point at its block.
	Fields []string `json:"fields,omitempty"`
	Origin string   `json:"origin,omitempty"`
	// Edited says the doctor wrote the value.
	Edited bool `json:"edited,omitempty"`
}

// Text is the block as it is pasted.
func (b Block) Text() string {
	value := strings.TrimSpace(b.Value)
	if value == "" {
		if b.Optional {
			return b.Head
		}
		value = "—"
	}
	return b.Head + b.Sep + value
}

// Text is the whole document as it is pasted.
func (d *Doc) Text() string {
	if d == nil {
		return ""
	}
	var b strings.Builder
	for _, bl := range d.Blocks {
		b.WriteString(bl.Text())
	}
	b.WriteString(d.Tail)
	return strings.TrimSpace(b.String())
}

// clean checks a document a client sent: sources inside the transcript, sizes
// within reason. nil when it is not worth keeping.
func (d *Doc) clean(phrases int) *Doc {
	if d == nil || len(d.Blocks) == 0 || len(d.Blocks) > maxBlocks {
		return nil
	}
	out := &Doc{Blocks: slices.Clone(d.Blocks), Tail: d.Tail, Rest: slices.Clone(d.Rest)}
	size := len(d.Tail)
	for i := range out.Blocks {
		b := &out.Blocks[i]
		b.Sources = cleanSources(b.Sources, phrases)
		size += len(b.Head) + len(b.Value)
	}
	for i := range out.Rest {
		out.Rest[i].Sources = cleanSources(out.Rest[i].Sources, phrases)
		size += len(out.Rest[i].Text)
	}
	if size > 4*maxDocChars {
		return nil
	}
	return out
}

// recommendationFields are the card fields the owner takes home.
var recommendationFields = []string{"diagnosis", "tests", "recommendations"}

// OwnDoc lays the card out in our own form, for a clinic without a template
// of this kind and for when the model does not answer. No model is asked.
func OwnDoc(c *Card, kind string) *Doc {
	d := &Doc{Blocks: []Block{}}
	if c == nil {
		return d
	}
	for si, s := range c.Sections {
		lead := ""
		if si > 0 {
			lead = "\n"
		}
		if s.Title != "" && kind == KindCard {
			lead += s.Title + ":\n"
		}
		for _, f := range s.Fields {
			if kind == KindRecommendations {
				if !slices.Contains(recommendationFields, f.Key) {
					continue
				}
				lead = strings.TrimPrefix(lead, "\n")
			}
			b := Block{Head: lead, Sep: " ", Key: f.Key, Fields: []string{f.Key}, Sources: []int{}, Origin: f.Origin}
			if len(d.Blocks) > 0 {
				b.Head = "\n" + b.Head
			}
			b.Head += f.Title + ":"
			lead = ""
			switch {
			case f.List && len(f.Items) > 0:
				b.Sep = "\n"
				b.Value, b.Sources = itemsValue(f.Items)
			case !f.List && f.Value != nil:
				b.Value = *f.Value
				b.Sources = append(b.Sources, f.Sources...)
			}
			d.Blocks = append(d.Blocks, b)
		}
	}
	if kind == KindCard {
		d.addDoubts(c)
	}
	return d
}

// addDoubts puts what the recording does not bear out beside the text, for the
// doctor to check; it never gets into the text by itself.
func (d *Doc) addDoubts(c *Card) {
	if c == nil {
		return
	}
	for _, it := range c.Doubts {
		d.Rest = append(d.Rest, Item{Text: "Проверьте: " + it.Text, Sources: it.Sources})
	}
}

// itemsValue writes a list as numbered lines, with all its sources.
func itemsValue(items []Item) (string, []int) {
	lines, sources := make([]string, len(items)), []int{}
	for i, it := range items {
		lines[i] = it.Text
		for _, s := range it.Sources {
			if !slices.Contains(sources, s) {
				sources = append(sources, s)
			}
		}
	}
	slices.Sort(sources)
	return numberedLines(lines), sources
}

func numberedLines(lines []string) string {
	if len(lines) == 1 {
		return lines[0]
	}
	var b strings.Builder
	for i, l := range lines {
		if i > 0 {
			b.WriteByte('\n')
		}
		b.WriteString(itoa(i+1) + ") " + l)
	}
	return b.String()
}

var listMark = regexp.MustCompile(`^\s*(?:\d+[.)]|[•*–—-])\s+`)

// Effective is the card with what the doctor wrote in the laid-out texts put
// back into its fields. The fields are the model's draft; the next visit's
// history, the review and the list of appointments must read what the doctor
// left, not what they corrected.
func (c *Card) Effective() *Card {
	if c == nil || (c.TextDoc == nil && c.RecommendationsDoc == nil) {
		return c
	}
	out := *c
	out.Sections = make([]SectionValue, len(c.Sections))
	values := map[string]*string{}
	if c.TextEdited && c.TextDoc != nil {
		for _, b := range c.TextDoc.Blocks {
			if b.Edited && b.Key != "" {
				v := strings.TrimSpace(b.Value)
				if v == "—" {
					v = ""
				}
				values[b.Key] = &v
			}
		}
	}
	if c.RecommendationsEdited && c.RecommendationsDoc != nil {
		byKey := map[string][]string{}
		seen := map[string]bool{}
		for _, b := range c.RecommendationsDoc.Blocks {
			if b.Key == "" {
				continue
			}
			seen[b.Key] = true
			if v := strings.TrimSpace(b.Value); v != "" && v != "—" {
				byKey[b.Key] = append(byKey[b.Key], v)
			}
		}
		for k := range seen {
			v := strings.Join(byKey[k], "\n")
			values[k] = &v
		}
	}
	for si, s := range c.Sections {
		out.Sections[si] = SectionValue{Title: s.Title, Fields: slices.Clone(s.Fields)}
		for fi := range out.Sections[si].Fields {
			f := &out.Sections[si].Fields[fi]
			v, ok := values[f.Key]
			if !ok {
				continue
			}
			if !f.List {
				if f.Value != nil && *f.Value == *v {
					continue
				}
				f.Origin = ""
				f.Value = nil
				if *v != "" {
					f.Value = v
				}
				continue
			}
			var items []Item
			for _, l := range strings.Split(*v, "\n") {
				l = strings.TrimSpace(listMark.ReplaceAllString(l, ""))
				if l == "" {
					continue
				}
				it := Item{Text: l, Sources: []int{}}
				for _, was := range f.Items {
					if was.Text == l {
						it = was
					}
				}
				items = append(items, it)
			}
			f.Items = items
		}
	}
	return &out
}

// editedNotes are the doctor's answers in blocks that are no card field's copy,
// as "question: answer".
func (c *Card) editedNotes() string {
	if c == nil || !c.TextEdited || c.TextDoc == nil {
		return ""
	}
	var out []string
	for _, b := range c.TextDoc.Blocks {
		if v := strings.TrimSpace(b.Value); b.Edited && b.Key == "" && v != "" && v != "—" {
			q := strings.TrimRight(lastLine(b.Head), ": ")
			out = append(out, strings.TrimSpace(q+": "+v))
		}
	}
	return strings.Join(out, "; ")
}
