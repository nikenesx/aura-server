package card

import (
	"log/slog"
	"slices"
	"strings"
	"unicode"
	"unicode/utf8"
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
	// topic, when set, are stems one of which must be in the answer or in what
	// it cites. «Рвота: нет» needs somebody to have spoken of vomiting; without
	// this the model answers «нет» and «норма» to whatever was not mentioned.
	topic []string
	// part is a question about a part of what a wider rule asks ("мясо" of the
	// diet): its words do not end the wider answer.
	part bool
	// not are stems that put a piece out of the field although it has one of
	// the others: «рацион» is not "на корма реакций нет".
	not []string
	// ask leaves the choice among the card's facts to the model: the stems tell
	// what cannot be an answer, not what is one.
	ask bool
	// key is the one card field the question is another name of.
	key string
	// whole asks for everything the fields say, under their titles.
	whole bool
	// rest is a question without a subject of its own ("дополнительно"): the
	// model is not asked, and what no other field took goes there.
	rest bool
}

// slotRules go from the narrowest question to the widest: the first that
// matches wins («лечение на приёме» before «лечение»).
var slotRules = []slotRule{
	{asked: []string{"на приём", "на прием", "проведено"}, fields: []string{"tests", "examination"}, ask: true,
		said: []string{"сдел", "взят", "взял", "провед", "провел", "обработ", "снят", "сняли", "введ", "ввел", "укол", "инъекц", "капельниц", "рентген", "узи", "измер", "чист", "промы", "перевяз"}},
	{asked: []string{"стационар"}, fields: []string{"recommendations"}, transcript: true, topic: []string{"стационар", "оставить", "оставля"}},
	{asked: []string{"комментари", "заключени", "assessment"}, fields: []string{"diagnosis", "differential_diagnosis", "tests", "prognosis"}, whole: true},
	{asked: []string{"диф."}, fields: []string{"differential_diagnosis", "diagnosis"}},
	{asked: []string{"диагноз"}, fields: []string{"diagnosis"}, key: "diagnosis"},
	{asked: []string{"наводящ", "дополнительные вопросы"}, fields: []string{"anamnesis"}, rest: true},
	{asked: []string{"другие данные осмотра"}, fields: []string{"examination"}, rest: true},
	{asked: []string{"аппетит, дефекац"}, fields: []string{"complaints", "anamnesis", "examination"}, transcript: true,
		topic: []string{"аппетит", "куша", "еды", "ест ", "корм", "стул", "кака", "дефекац", "понос", "моч", "писа", "диурез"}},
	{asked: []string{"крысин"}, fields: []string{"complaints", "anamnesis"}, transcript: true, topic: []string{"крыс", "яд", "отрав"}},
	{asked: []string{"растени"}, fields: []string{"complaints", "anamnesis"}, transcript: true, topic: []string{"растен", "цвет", "лили"}},
	{asked: []string{"бытовая хим"}, fields: []string{"complaints", "anamnesis"}, transcript: true, topic: []string{"хими", "порош", "средств"}},
	{asked: []string{"насеком"}, fields: []string{"complaints", "anamnesis"}, transcript: true, topic: []string{"насеком", "укус", "оса", "осы", "пчел", "таракан"}},
	{asked: []string{"анорекс"}, fields: []string{"complaints", "anamnesis"}, transcript: true, topic: []string{"аппетит", "отказ", "не ест", "куша"}},
	{asked: []string{"жажд"}, fields: []string{"complaints", "anamnesis"}, transcript: true, topic: []string{"жажд", "пьет", "пить", "пила", "воды", "воду"}},
	{asked: []string{"сопутств"}, fields: []string{"anamnesis"}, transcript: true},
	{asked: []string{"за границ", "выезжал"}, fields: []string{"anamnesis"}, transcript: true, topic: []string{"границ", "выезж", "поезд", "ездил", "возил"}},
	{asked: []string{"молочк", "молочн"}, fields: []string{"anamnesis"}, transcript: true, part: true, topic: []string{"молок", "молоч", "творог", "кефир", "сметан", "сыр"}},
	{asked: []string{"мясо"}, fields: []string{"anamnesis"}, transcript: true, part: true, topic: []string{"мяс", "куриц", "курин", "говяд", "индейк", "фарш"}},
	{asked: []string{"овощ"}, fields: []string{"anamnesis"}, transcript: true, part: true, topic: []string{"овощ", "морков", "огур", "тыкв", "кабач", "салат"}},
	{asked: []string{"угощен", "со стола", "лакомств"}, fields: []string{"anamnesis"}, transcript: true, part: true, topic: []string{"лакомств", "вкусняш", "угощ", "стола"}},
	{asked: []string{"прогноз"}, fields: []string{"prognosis"}, key: "prognosis"},
	{asked: []string{"дегельм", "гельминт"}, fields: []string{"anamnesis"}, transcript: true,
		topic: []string{"глист", "гельм", "паразит"}},
	{asked: []string{"вакцин"}, fields: []string{"anamnesis"}, transcript: true, topic: []string{"вакцин", "привив", "привит"}},
	{asked: []string{"эктопараз", "паразит"}, fields: []string{"anamnesis"}, transcript: true,
		topic: []string{"паразит", "клещ", "блох", "холк", "ошейник", "наружн"}},
	{asked: []string{"аллерг"}, fields: []string{"anamnesis"}, transcript: true, topic: []string{"аллерг", "реакци", "непереносим"}},
	{asked: []string{"слизистая оболочка", "слизистые", "видимых слизист"}, fields: []string{"examination"}, transcript: true,
		topic: []string{"слизист", "дёсн", "десн", "дёсен", "десен", "розов", "конъюнктив"}},
	{asked: []string{"области сердца", "сердечн"}, fields: []string{"examination"}, transcript: true, topic: []string{"серд", "тоны", "шум", "толч"}},
	{asked: []string{"пальпац", "брюшн", "живот:", "живота"}, fields: []string{"examination"}, transcript: true,
		topic: []string{"пальпа", "брюш", "живот", "кишеч", "кишк", "желуд", "перистальт", "мочевой пузыр"}},
	{asked: []string{"полост", "пасти", "стоматол", "зубов"}, fields: []string{"examination"}, transcript: true,
		said: []string{"зуб", "десн", "дёсн", "дёсен", "десен", "паст", "рот", "рта", "язык", "клык", "резц", "моляр", "прикус", "камень", "камня"}},
	{asked: []string{"постоянной основе"}, fields: []string{"anamnesis"}, not: []string{"реакц", "ранее"},
		said: []string{"принимает", "принимают", "получает", "дают", "даем", "даю", "постоянно", "витамин", "сидит на"}},
	{asked: []string{"перенес"}, fields: []string{"anamnesis"},
		said: []string{"бол", "забол", "операц", "удален", "удалял", "травм", "перен", "хронич", "диагноз", "диагност", "подозрев", "проблем", "инфекц", "кастрац"}},
	{asked: []string{"лечение", "препарат", "медикамент", "терапи"}, fields: []string{"anamnesis"},
		not:  []string{"реакц", "глист", "гельм", "паразит", "привив", "вакцин"},
		said: []string{"лечил", "лечен", "лечат", "препарат", "капельниц", "укол", "инъекц", "антибиот", "таблет", "операц", "удален", "курс", "терап", "назнач", "принима", "получал", "получает", "стероид", "пропи", "давал", "дают", "обрабатыв", "ингаляц", "мазь", "сироп"}},
	{asked: []string{"диурез", "мочеиспуск"}, fields: []string{"anamnesis", "examination"}, transcript: true,
		said: []string{"моч", "диурез", "лужи", "писа", "пьёт", "пьет"}},
	{asked: []string{"дефекац", "стул"}, fields: []string{"complaints", "anamnesis", "examination"}, transcript: true,
		said: []string{"стул", "помёт", "помет", "кал", "кака", "дефекац", "горош", "понос", "диаре", "запор"}},
	{asked: []string{"рвот"}, fields: []string{"complaints", "anamnesis", "examination"}, transcript: true,
		topic: []string{"рвот", "рвал", "рвёт", "рвет", "тошн", "срыг", "понос", "диаре"}},
	{asked: []string{"понос", "диаре"}, fields: []string{"complaints", "anamnesis", "examination"}, transcript: true,
		topic: []string{"понос", "диаре", "жидк"}},
	{asked: []string{"снк"}, fields: []string{"examination"}, transcript: true, topic: []string{"снк", "капилляр"}},
	{asked: []string{"тургор"}, fields: []string{"examination"}, transcript: true, topic: []string{"тургор", "складк", "обезвож"}},
	{asked: []string{"анализ", "исследован", "диагностик"}, fields: []string{"tests", "examination"}},
	{asked: []string{"жалу", "жалоб"}, fields: []string{"complaints"}, transcript: true, key: "complaints"},
	{asked: []string{"сколько времени", "давно", "заметил"}, fields: []string{"complaints", "anamnesis"}, transcript: true, ask: true,
		said: []string{"день", "дня", "дней", "недел", "месяц", "год", "лет", "сутк", "вчера", "сегодня", "позавчера", "давно", "недавно", "час", "утр", "вечер", "ноч", "назад", "понедельник", "вторник", "сред", "четверг", "пятниц", "суббот", "воскресен", "рождени", "щенячеств", "сразу"}},
	{asked: []string{"репродуктив", "кастрир", "стерилиз", "половом цикл", "эструс"}, fields: []string{"sex", "anamnesis", "complaints"}, transcript: true,
		topic: []string{"кастр", "стерил", "течк", "эструс", "вязк", "полов", "рожал", "щенн"}},
	{asked: []string{"наследствен", "пород"}, fields: []string{"breed", "anamnesis"}, transcript: true,
		topic: []string{"пород", "родител", "наследств", "мутаци", "мама", "папа"}},
	{asked: []string{"рацион", "питани", "диет", "корм"}, fields: []string{"anamnesis"}, transcript: true,
		topic: []string{"питан", "корм", "рацион", "лакомств", "натурал", "вкусняш", "стола", "мясо", "диет", "ест "}, not: []string{"аллерг", "реакц", "защища"}},
	{asked: []string{"аппетит"}, fields: []string{"complaints", "anamnesis", "examination"}, transcript: true,
		topic: []string{"аппетит", "куша", "ест ", "ела ", "едят", "едой", "еды", "корм"}},
	{asked: []string{"ареал", "контакт", "содерж", "образ жизни"}, fields: []string{"anamnesis"}, transcript: true,
		not: []string{"кака", "стул", "писа", "дефекац", "чем "}, topic: []string{"живет", "живут", "улиц", "гуля", "выгул", "поводк", "квартир", "частн", "вольер", "клетк", "животн", "питомц", "кошк", "кошек", "собак", "контакт", "таракан", "мусор"}},
	{asked: []string{"вес животн", "масса", "вес:"}, fields: []string{"weight", "examination"}, transcript: true, key: "weight"},
	{asked: []string{"температур"}, fields: []string{"temperature", "examination"}, transcript: true, key: "temperature"},
	{asked: []string{"зрачк"}, fields: []string{"examination"}, transcript: true, said: []string{"зрач", "реакц", "реагир"}},
	{asked: []string{"рефлекс"}, fields: []string{"examination"}, transcript: true,
		said: []string{"рефлекс", "зрачк", "реагир", "реакц", "трахе", "кашл"}},
	{asked: []string{"габитус", "положение тела"}, fields: []string{"examination"}, transcript: true,
		said: []string{"состоян", "положен", "стоит", "лежит", "сидит", "активен", "активность", "активны ", "угнет", "вял", "габитус", "поз"}},
	{asked: []string{"ринит"}, fields: []string{"examination"}, transcript: true, topic: []string{"ринит", "нос", "чиха", "сопл"}},
	{asked: []string{"конъюнктив"}, fields: []string{"examination"}, transcript: true, topic: []string{"конъюнктив", "глаз"}},
	{asked: []string{"лимфоуз", "лимфатич"}, fields: []string{"examination"}, transcript: true, topic: []string{"лимфоуз", "лимфатич"}},
	{asked: []string{"чсс", "пульс"}, fields: []string{"examination"}, transcript: true, topic: []string{"серд", "пульс", "чсс", "удар"}},
	{asked: []string{"чдд"}, fields: []string{"examination"}, transcript: true, topic: []string{"дыха", "дыш", "чдд"}},
	{asked: []string{"аускульт", "отдел"}, fields: []string{"examination"}, transcript: true,
		topic: []string{"аускульт", "хрип", "легкие", "легких", "бронх", "везикул", "послуша"}},
	{asked: []string{"кожн", "кожи", "шерст"}, fields: []string{"examination"}, transcript: true,
		topic: []string{"кож", "шерст", "шов", "шва", "швы", "залысин", "расчёс", "расчес", "зуд", "корочк"}},
	{asked: []string{"хромот", "походк", "двигательн"}, fields: []string{"complaints", "anamnesis", "examination"}, transcript: true,
		topic: []string{"хром", "поход", "лап", "сустав", "конечн"}},
	{asked: []string{"ушн", "уши", "ушей"}, fields: []string{"examination"}, transcript: true, topic: []string{"уш", "ухо", "отит"}},
	{asked: []string{"параанальн"}, fields: []string{"examination"}, transcript: true, topic: []string{"анальн", "ануса", "желез"}},
	{asked: []string{"осмотр", "патологи", "дыхан", "objective"}, fields: []string{"examination"}, transcript: true},
}

// ruleFor picks the rule for a field by its question (the label's last line,
// else the whole label); nil leaves the field free.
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

// fieldTitles names the rule's card fields for the prompt.
func fieldTitles(r *slotRule, tpl Template) string {
	var names []string
	for _, s := range tpl.Sections {
		for _, f := range s.Fields {
			if slices.Contains(r.fields, f.Key) {
				names = append(names, f.Title)
			}
		}
	}
	if r.transcript {
		names = append(names, "слова врача в расшифровке")
	}
	return strings.Join(names, ", ")
}

// allows says whether line i (the card's facts first, then the transcript) may
// be cited for a field under r. A field without a rule may cite anything.
func (r *slotRule) allows(i int, facts []fact) bool {
	if r == nil {
		return true
	}
	if i >= len(facts) {
		return r.transcript
	}
	return slices.Contains(r.fields, facts[i].key)
}

// takes says whether a fact may be put into a field under r as it is. Without
// a rule it must share a word with the question: a small model asked to choose
// puts «желудок полный» under «Выезжало ли животное за границу».
func (r *slotRule) takes(label string, f fact) bool {
	if r == nil {
		return hasStem(f.text, r.topicOf(label))
	}
	text := f.text
	return slices.Contains(r.fields, f.key) && !hasStem(text, r.not) &&
		(len(r.said) == 0 || hasStem(text, r.said)) &&
		(len(r.topic) == 0 || hasStem(text, r.topic))
}

// questionWords are the words a question is made of, not what it is about.
var questionWords = []string{"имеют", "какие", "какая", "какой", "описа", "налич", "состо", "живот", "возмо", "норма", "патол", "отсут", "прису", "часто", "когда"}

// topicOf are the stems that say what a question is about: the rule's, else the
// question's own words.
func (r *slotRule) topicOf(label string) []string {
	if r != nil && len(r.topic) > 0 {
		return r.topic
	}
	if r != nil && len(r.said) > 0 {
		return r.said
	}
	question := strings.ToLower(lastLine(label))
	choices := choicesOf(question)
	var out []string
	for _, w := range words(question) {
		if len(w) < 5 || slices.Contains(choices, string(w)) || slices.Contains(questionWords, string(w[:5])) {
			continue
		}
		out = append(out, string(w[:5]))
	}
	return out
}

// aboutTopic reports whether what an answer cites speaks of the topic. An
// answer of a word or two is often said right after the question ("рвоты не
// замечали? — нет"), so the phrase before and after count too.
func (in *layoutInput) aboutTopic(sources []int, topic []string) bool {
	for _, i := range sources {
		if i < len(in.facts) {
			if hasStem(in.facts[i].text, topic) {
				return true
			}
			continue
		}
		for at := max(len(in.facts), i-1); at <= min(len(in.all)-1, i+1); at++ {
			if hasStem(in.all[at].Text, topic) {
				return true
			}
		}
	}
	return false
}

// guard keeps what of a field's answer was said in what it cites, the card or
// the transcript, and is about what the field asks; "" when nothing is. r is
// nil for a question no rule knows.
func (r *slotRule) guard(ev *evidence, in *layoutInput, sl slot, answer string, cited []int) string {
	answer = strings.TrimSpace(answer)
	if cleanValue(answer) == "" {
		return ""
	}
	question := strings.ToLower(lastLine(sl.label))
	drop := func(why string) string {
		slog.Warn("dropped template answer: "+why, "question", question, "answer", answer)
		return ""
	}
	if counted(cited) {
		cited = nil
	}
	var sources []int
	for _, i := range cited {
		if i >= 0 && i < len(in.all) && r.allows(i, in.facts) {
			sources = append(sources, i)
		}
	}
	if len(sources) < len(cited) && len(sources) == 0 {
		return drop("from the wrong card field")
	}

	if isChoice(answer, question) {
		// The word is the clinic's, so there is nothing to compare: what it
		// cites has to be about the question at all.
		topic := r.topicOf(sl.label)
		if len(sources) == 0 || len(topic) == 0 || !in.aboutTopic(sources, topic) {
			return drop("a ready choice nobody spoke of")
		}
		// "патология/норма: норма; размер: норма" repeats the question.
		return answer
	}

	if about := r.stems(); len(about) > 0 {
		switch {
		case hasStem(answer, about):
			answer = segments(answer, about, r.not)
		case len(r.said) > 0 || !in.aboutTopic(sources, about):
			return drop("not about what the field asks")
		}
	}

	if digitRe.MatchString(answer) {
		for _, v := range vitals {
			if !containsAny(question, v.label) {
				continue
			}
			var said strings.Builder
			for _, i := range sources {
				said.WriteString(in.all[i].Text + " ")
			}
			if !hasStem(said.String(), v.said) || !newEvidence([]Line{{Text: said.String()}}).numbersHeard(answer) {
				return drop("a value cited from elsewhere")
			}
		}
	}
	kept, _ := ev.check(dropUnknown(answer), sources, true)
	if kept != answer {
		slog.Warn("dropped from template answer what was not said", "question", question, "answer", answer, "kept", kept)
	}
	return kept
}

// stems are what the field's answers speak of, when the rule knows.
func (r *slotRule) stems() []string {
	if r == nil {
		return nil
	}
	if len(r.said) > 0 {
		return r.said
	}
	return r.topic
}

// allTopics are the subjects of every rule: a piece of text about one of them
// is not a continuation of another.
var allTopics = func() []string {
	var out []string
	for _, r := range slotRules {
		if !r.part {
			out = append(out, r.topic...)
		}
	}
	return append(out, "стул", "помет", "кал", "зуб", "глаз", "температур")
}()

// segments keeps the pieces of text about the stems. A piece that names no
// subject of its own goes with the one before it: in "лимфоузлы — мягкие,
// подвижные, дёсны красные" «подвижные» is still the lymph nodes, «дёсны» is not.
func segments(text string, about, not []string) string {
	var out []string
	for _, f := range splitFacts(text) {
		parts, seps := pieces(f)
		var b strings.Builder
		on := false
		for i, p := range parts {
			if hasStem(p, not) {
				on = false
			} else if hasStem(p, about) {
				on = true
			} else if hasStem(p, allTopics) {
				on = false
			}
			if !on {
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

// fromFacts answers a field from the card alone, without the model, when the
// rule knows what it is about and the card has it. The facts go in as they
// are: the card was checked already, and a model asked again has been seen
// answering «увеличены» where the card says «не увеличены». Empty when the
// model is to look.
func (r *slotRule) fromFacts(facts []fact) (text string, cited []int) {
	if r == nil || r.rest || r.ask {
		return "", nil
	}
	var out []string
	title := ""
	about := r.stems()
	for i, f := range facts {
		t := ""
		switch {
		case r.key != "":
			if f.key == r.key {
				t = f.text
			}
		case !slices.Contains(r.fields, f.key):
		case r.whole:
			t = f.text
			if f.title != title {
				t = f.title + ": " + t
				title = f.title
			}
		case len(about) > 0:
			t = segments(f.text, about, r.not)
		}
		if t != "" && !slices.Contains(out, t) {
			out, cited = append(out, t), append(cited, i)
		}
	}
	return strings.Join(out, "; "), cited
}

// hasStem reports a word of text that begins with one of the stems: "нос" is in
// "носовые ходы", not in "понос".
func hasStem(text string, stems []string) bool {
	text = strings.ReplaceAll(strings.ToLower(text), "ё", "е")
	for _, stem := range stems {
		stem = strings.ReplaceAll(stem, "ё", "е")
		for from := 0; ; {
			at := strings.Index(text[from:], stem)
			if at < 0 {
				break
			}
			at += from
			before, _ := utf8.DecodeLastRuneInString(text[:at])
			if at == 0 || !unicode.IsLetter(before) {
				return true
			}
			from = at + len(stem)
		}
	}
	return false
}
