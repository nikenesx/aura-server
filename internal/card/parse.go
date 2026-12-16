package card

import (
	"regexp"
	"slices"
	"strings"
	"unicode"
	"unicode/utf8"
)

// slot is one field of a template: the text printed before its answer and the
// question the model is asked.
type slot struct {
	// head is the template's own text since the previous field; sep goes
	// between it and an answer.
	head, sep string
	// label is the question, with the section it stands in.
	label string
	// hint is the template's explanation of what to write. It is shown to the
	// model and is not printed.
	hint string
	// ready is the clinic's own wording after the question ("нет"), kept when
	// the appointment says nothing else.
	ready string
	// line is a one-line answer; optional leaves the head alone when there is none.
	line, optional bool
}

// maxSlots bounds how many fields one template asks about.
const maxSlots = 300

// labelMax is how much of the template before a field is shown to the model as
// the question: a section's heading and the question itself.
const labelMax = 300

// hintMax is how much of an explanation the model is shown.
const hintMax = 240

var slotRe = regexp.MustCompile(`(?i)\{\{\{\s*(textarea|textfield)\s*\}\}\}`)

// parseTemplate finds a template's fields and the text left after the last. A
// template with placeholders ({{{textarea}}}, {{{textfield}}}, as VetManager
// writes them) says itself where its fields are; in any other they are its
// headings, questions and list items.
func parseTemplate(template string) (slots []slot, tail string) {
	template = strings.TrimSpace(strings.ReplaceAll(template, "\r\n", "\n"))
	if slotRe.MatchString(template) {
		slots, tail = parsePlaceholders(template)
	} else {
		slots, tail = parseFree(template)
	}
	if len(slots) > maxSlots {
		slots = slots[:maxSlots]
	}
	if len(slots) == 0 {
		slots, tail = []slot{{head: template, sep: "\n", label: clipRunes(template, labelMax)}}, ""
	}
	return slots, tail
}

func parsePlaceholders(template string) ([]slot, string) {
	var out []slot
	prev := 0
	for _, m := range slotRe.FindAllStringSubmatchIndex(template, -1) {
		head := template[prev:m[0]]
		label := strings.TrimSpace(head)
		if n := utf8.RuneCountInString(label); n > labelMax {
			label = string([]rune(label)[n-labelMax:])
		}
		if label == "" && len(out) > 0 {
			// A field with nothing printed before it carries on with the one above.
			label = "Другое:"
			if r := ruleFor(out[len(out)-1].label); r != nil && slices.Contains(r.fields, "examination") {
				label = "Другие данные осмотра:"
			}
		}
		line := strings.EqualFold(template[m[2]:m[3]], "textfield")
		if line {
			// "Рвота: да/нет <поле>" becomes "Рвота: да": the ready choices give way to the answer.
			head = withoutChoices(head)
		}
		out = append(out, slot{head: head, label: label, line: line})
		prev = m[1]
	}
	return out, template[prev:]
}

var (
	bulletRe = regexp.MustCompile(`^\s*(?:[•*▪●–—-]|o|\d{1,2}[.)]|[a-zа-яА-Я][.)])(?:\s+|$)`)
	dashRe   = regexp.MustCompile(`\s+[–—-]\s+`)
	// readyRe are the words of a state, not of a question: the clinic's own
	// ready wording, which is printed as it is.
	readyRe = regexp.MustCompile(`(?i)(?:^|[^\p{L}])(?:нет|не|никуда|стабильн\p{L}*|сохран[её]н\p{L}*|адекватн\p{L}*|удовлетворительн\p{L}*|без\s+(?:особенностей|патолог\p{L}*)|в\s+норме)(?:[^\p{L}]|$)`)
	// instructionRe are lines that tell the doctor how to examine: not a
	// question and not the card's text.
	instructionRe = regexp.MustCompile(`(?i)(?:^|[^\p{L}])(?:проводится|проводят|выполня[её]тся|укладывается|вста[её]т|формируется|обратить внимание)(?:[^\p{L}]|$)`)
)

// freeLabelMax is the longest line without a colon still taken for a question.
const freeLabelMax = 120

// parseFree reads a template written as plain text. Each question becomes a
// field; explanations after it become its hint; the clinic's ready phrases
// stay as they are.
func parseFree(template string) ([]slot, string) {
	var out []slot
	var head strings.Builder
	section := ""
	lines := strings.Split(template, "\n")
	add := func(s slot) {
		s.head = head.String() + s.head
		head.Reset()
		if section != "" && !strings.HasPrefix(s.label, section) {
			s.label = section + "\n" + s.label
		}
		out = append(out, s)
	}
	hint := func(text string) {
		if len(out) > 0 {
			out[len(out)-1].hint = clipRunes(strings.TrimSpace(out[len(out)-1].hint+" "+text), hintMax)
		}
	}
	for i, raw := range lines {
		nl := ""
		if i > 0 {
			nl = "\n"
		}
		line := strings.TrimRight(raw, " \t")
		mark := bulletRe.FindString(line)
		body := strings.TrimSpace(line[len(mark):])
		if body == "" {
			head.WriteString(nl + line)
			continue
		}
		indent := mark
		if indent == "" {
			indent = line[:len(line)-len(strings.TrimLeft(line, " \t"))]
		}
		label, rest, colon := strings.Cut(body, ":")
		label, rest = strings.TrimSpace(label), strings.TrimSpace(rest)
		if colon && utf8.RuneCountInString(label) > freeLabelMax {
			colon = false
		}
		if colon && !hasLetter(label) {
			hint(body) // a line of a scale: "0: хромота отсутствует"
			continue
		}
		if colon {
			s := slot{head: nl + indent + label + ":", sep: " ", label: label + ":", optional: isCaps(label) || nested(lines, i, mark)}
			switch {
			case rest == "":
			case isReady(rest):
				s.ready = rest
			default:
				s.hint = clipRunes(rest, hintMax)
			}
			if isCaps(label) {
				section = ""
			}
			add(s)
			if isCaps(label) {
				section = label
			}
			continue
		}
		if isCaps(body) {
			section = ""
			text := strings.TrimRight(body, ". ")
			add(slot{head: nl + indent + text, sep: ": ", label: text, optional: true})
			section = text
			continue
		}
		if isReady(body) {
			head.WriteString(nl + line)
			continue
		}
		if instructionRe.MatchString(body) {
			hint(body)
			continue
		}
		if mark != "" && nested(lines, i, mark) && utf8.RuneCountInString(body) <= freeLabelMax {
			// "1. Сбор анамнеза" with its own points under it is a heading.
			head.WriteString(nl + line)
			section = body
			continue
		}
		text, explained := body, ""
		if at := dashRe.FindStringIndex(body); at != nil && utf8.RuneCountInString(body[:at[0]]) <= freeLabelMax {
			text, explained = body[:at[0]], body[at[1]:]
		} else if utf8.RuneCountInString(body) > freeLabelMax {
			at := strings.IndexAny(body, "(.,")
			if at < 4 {
				hint(body)
				continue
			}
			text, explained = strings.TrimSpace(body[:at]), body[at:]
		}
		text = strings.TrimRight(text, ". ")
		sep := ": "
		if strings.HasSuffix(text, "?") {
			sep = " "
		}
		add(slot{head: nl + indent + text, sep: sep, label: text, hint: clipRunes(explained, hintMax), optional: true})
	}
	return out, head.String()
}

// nested reports that the line right after i starts points of another kind
// than mark: i is then the heading of them.
func nested(lines []string, i int, mark string) bool {
	if i+1 >= len(lines) || strings.TrimSpace(lines[i+1]) == "" {
		return false
	}
	next := bulletRe.FindString(lines[i+1])
	if mark == "" {
		return next != ""
	}
	return bulletKind(next) != bulletKind(mark)
}

// bulletKind tells "1." and "2." from "a." and "•".
func bulletKind(mark string) string {
	mark = strings.TrimSpace(mark)
	if mark == "" {
		return ""
	}
	r, _ := utf8.DecodeRuneInString(mark)
	switch {
	case unicode.IsDigit(r):
		return "1"
	case unicode.IsLetter(r) && mark != "o":
		return "a"
	}
	return mark
}

func isReady(text string) bool {
	return utf8.RuneCountInString(text) <= 90 && !strings.ContainsAny(text, `/\([?`) && readyRe.MatchString(text)
}

func hasLetter(s string) bool { return strings.IndexFunc(s, unicode.IsLetter) >= 0 }

// isCaps reports a heading in capitals.
func isCaps(s string) bool {
	upper := 0
	for _, r := range s {
		if unicode.IsLower(r) {
			return false
		}
		if unicode.IsUpper(r) {
			upper++
		}
	}
	return upper >= 4
}

func clipRunes(s string, n int) string {
	if r := []rune(s); len(r) > n {
		return strings.TrimSpace(string(r[:n])) + "…"
	}
	return s
}

// choicesRe is a run of words joined by "/" or "\" at the very end of a line
// of the template, right before a field: "да/нет", "патология\норма".
var choicesRe = regexp.MustCompile(`[\p{L}-]+(?:[ \t]*[/\\][ \t]*[\p{L}-]+)+[ \t]*$`)

// withoutChoices drops the choices the clinic printed before a one-line field.
func withoutChoices(head string) string {
	lineStart := strings.LastIndexAny(head, "\r\n") + 1
	loc := choicesRe.FindStringIndex(head[lineStart:])
	if loc == nil {
		return head
	}
	return head[:lineStart+loc[0]]
}
