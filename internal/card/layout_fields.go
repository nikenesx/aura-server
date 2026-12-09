package card

import (
	"log/slog"
	"slices"
	"strings"
)

// slotRule says where a template field's answer may come from: which fields of
// the card, and whether the doctor's words in the transcript too. It is chosen
// by the field's question, in code, the same way for every appointment: a small
// model left to decide put the complaints into «Лечение, проведенное ранее» and
// the day's prescriptions into «препараты на постоянной основе».
type slotRule struct {
	// asked are word stems of the question, any of which picks the rule.
	asked []string
	// fields are the card fields (keys) the answer may cite.
	fields []string
	// transcript lets the answer cite the transcript as well. Off for what
	// happened before this visit and for conclusions: the transcript would let
	// today's words through.
	transcript bool
	// said, when set, are stems one of which must be in the answer itself:
	// «полость пасти» is not filled with the eyes.
	said []string
}

// slotRules go from the narrowest question to the widest: the first that
// matches wins («лечение на приёме» before «лечение»).
var slotRules = []slotRule{
	{asked: []string{"на приём", "на прием"}, fields: []string{"tests", "examination"}},
	{asked: []string{"стационар"}, fields: []string{"recommendations"}, transcript: true},
	{asked: []string{"полост", "пасти", "стоматол"}, fields: []string{"examination"}, transcript: true,
		said: []string{"зуб", "десн", "паст", "рот", "рта", "язык", "клык", "резц", "моляр", "прикус", "ротов"}},
	{asked: []string{"постоянной основе"}, fields: []string{"anamnesis"},
		said: []string{"принима", "получа", "даю", "дают", "давал", "лечил", "лечен", "препарат", "капл", "таблет", "укол", "инъекц", "ингаляц", "витамин", "сироп", "мазь"}},
	{asked: []string{"лечение", "препарат", "перенес"}, fields: []string{"anamnesis"}},
	{asked: []string{"диурез"}, fields: []string{"anamnesis", "examination"}, transcript: true,
		said: []string{"моч", "диурез", "лужи", "писа", "пьёт", "пьет"}},
	{asked: []string{"дефекац"}, fields: []string{"anamnesis", "examination"}, transcript: true,
		said: []string{"стул", "помёт", "помет", "кал", "дефекац", "горош", "понос", "диаре", "запор"}},
	{asked: []string{"снк"}, fields: []string{"examination"}, transcript: true,
		said: []string{"снк", "капилляр", "сек", "норм"}},
	{asked: []string{"анализ", "исследован", "диагностик"}, fields: []string{"tests"}},
	{asked: []string{"комментари", "диагноз", "диф."}, fields: []string{"diagnosis", "differential_diagnosis", "tests", "prognosis"}},
	{asked: []string{"прогноз"}, fields: []string{"prognosis"}},
	{asked: []string{"жалу", "жалоб"}, fields: []string{"complaints"}, transcript: true},
	{asked: []string{"сколько времени", "давно", "заметил"}, fields: []string{"complaints", "anamnesis"}, transcript: true},
	{asked: []string{"репродуктив", "кастрир", "стерилиз", "половом цикл"}, fields: []string{"sex", "anamnesis"}, transcript: true},
	{asked: []string{"наследствен", "пород"}, fields: []string{"breed", "anamnesis"}, transcript: true},
	{asked: []string{"рацион", "питани", "диет", "корм"}, fields: []string{"anamnesis"}, transcript: true},
	{asked: []string{"дегельм", "вакцин", "паразит", "ареал", "контакт", "содержан", "аллерг", "наводящ"}, fields: []string{"anamnesis"}, transcript: true},
	{asked: []string{"диурез", "дефекац", "рвот", "понос", "диаре", "стул"}, fields: []string{"anamnesis", "examination"}, transcript: true},
	{asked: []string{"вес", "масс"}, fields: []string{"weight", "examination"}, transcript: true},
	{asked: []string{"температур"}, fields: []string{"temperature", "examination"}, transcript: true},
	{asked: []string{"рефлекс"}, fields: []string{"examination"}, transcript: true,
		said: []string{"рефлекс", "зрачк", "реагир", "реакц", "трахе", "кашл"}},
	{asked: []string{"габитус", "положение тела"}, fields: []string{"examination"}, transcript: true,
		said: []string{"состоян", "положен", "стоит", "лежит", "сидит", "активн", "угнет", "вял", "габитус", "поз"}},
	{asked: []string{ "рефлекс", "слизист", "конъюнктив", "ринит", "лимфоуз", "аускульт", "пальпац",
		"кожн", "шерст", "снк", "тургор", "чсс", "чдд", "пульс", "дыхан", "осмотр", "патологи"}, fields: []string{"examination"}, transcript: true},
}

// ruleFor picks the rule for a field by its question (the label's last line,
// else the whole label); nil leaves the field free, as before.
func ruleFor(label string) *slotRule {
	for _, q := range []string{strings.ToLower(lastLine(label)), strings.ToLower(label)} {
		for i := range slotRules {
			if containsAny(q, slotRules[i].asked) {
				return &slotRules[i]
			}
		}
	}
	return nil
}

// cardLineFields says which card field each line of the card's text belongs
// to: "Анамнез: …" opens a field, "1) …" continues it, a section heading
// ("Рекомендации и назначения:") ends it. "" for a line of no known field.
func cardLineFields(lines []string, tpl Template) []string {
	titles := map[string]string{}
	for _, s := range tpl.Sections {
		for _, f := range s.Fields {
			titles[strings.ToLower(f.Title)] = f.Key
		}
	}
	out := make([]string, len(lines))
	current := ""
	for i, l := range lines {
		head, _, found := strings.Cut(l, ":")
		if found {
			if key, ok := titles[strings.ToLower(strings.TrimSpace(head))]; ok {
				current = key
			} else if strings.TrimSpace(l[len(head)+1:]) == "" {
				current = "" // a section heading
			}
		}
		out[i] = current
	}
	return out
}

// fieldTitles names the rule's card fields for the prompt.
func fieldTitles(r *slotRule, tpl Template) string {
	var names []string
	for _, s := range tpl.Sections {
		for _, f := range s.Fields {
			for _, k := range r.fields {
				if f.Key == k {
					names = append(names, f.Title)
				}
			}
		}
	}
	if r.transcript {
		names = append(names, "слова врача в расшифровке")
	}
	return strings.Join(names, ", ")
}

// allows says whether line i (card lines first, then the transcript's) may be
// cited for a field under r.
func (r *slotRule) allows(i, nCard int, lineFields []string) bool {
	if i >= nCard {
		return r.transcript
	}
	// A line of no known field (a card the doctor rewrote) is not held back.
	return lineFields[i] == "" || slices.Contains(r.fields, lineFields[i])
}

// guard is guardSlot for a field with a rule: sources it may not cite are
// dropped first, and the answer is checked against what is left only.
func (r *slotRule) guard(ev *evidence, all []Line, sl slot, answer string, sources []int, nCard int, lineFields []string) string {
	if cleanValue(answer) == "" {
		return ""
	}
	var kept []int
	for _, i := range sources {
		if i >= 0 && i < len(all) && r.allows(i, nCard, lineFields) {
			kept = append(kept, i)
		}
	}
	if len(r.said) > 0 {
		// Only the pieces about what the field asks: «Габитус» keeps
		// «состояние удовлетворительное», not the whole examination.
		parts, seps := pieces(answer)
		var b strings.Builder
		for i, p := range parts {
			if !containsAny(strings.ToLower(p), r.said) {
				continue
			}
			if b.Len() > 0 {
				b.WriteString(seps[i])
			}
			b.WriteString(p)
		}
		if b.Len() == 0 {
			slog.Warn("dropped template answer: not about what the field asks", "question", lastLine(sl.label), "answer", answer)
			return ""
		}
		answer = strings.TrimSpace(b.String())
	}
	if len(kept) < len(sources) && len(kept) == 0 {
		slog.Warn("dropped template answer from the wrong card field", "question", lastLine(sl.label), "answer", answer)
		return ""
	}
	return guardSlot(ev, all, sl, answer, kept)
}
