package review

import (
	"encoding/json"
	"regexp"
)

// missedTopicDef is a subject a doctor is expected to ask about. The model only
// picks which of them matter for this complaint; the doctor reads the words
// written here, and said decides whether the conversation already covered it.
type missedTopicDef struct {
	key    string
	title  string
	detail string
	said   *regexp.Regexp
}

func rx(s string) *regexp.Regexp { return regexp.MustCompile(`(?i)` + s) }

var missedTopics = []missedTopicDef{
	{"onset", "Не уточнили, как давно это началось",
		"В разговоре нет давности симптомов: когда началось и как менялось.",
		rx(`давно|началось|начал[аи]сь|появил|с\s+утра|со\s+вчера|вчера|сегодня|\d+\s*(?:дн|нед|мес)|недел|месяц`)},
	{"appetite", "Не спросили про аппетит",
		"Про аппетит в разговоре ничего нет.",
		rx(`аппетит|не\s+ест|(?:^|[^\p{L}])ест(?:$|[^\p{L}])|кушает|кушать|поедает|отказ\p{L}*\s+от\s+(?:еды|корма)`)},
	{"drinking_urine", "Не спросили про питьё и мочеиспускание",
		"Про жажду и мочу в разговоре ничего нет.",
		rx(`пьёт|пьет|питьё|питье|жажд|моч|писа|писает|диурез`)},
	{"vomit_stool", "Не спросили про рвоту и стул",
		"Про рвоту и стул в разговоре ничего нет.",
		rx(`рвот|рвёт|рвет|рвало|стул|понос|диаре|тошн|какаш|(?:^|[^\p{L}])кал(?:$|[^\p{L}])|помёт|помет|дефекац`)},
	{"vaccination", "Не спросили про вакцинацию",
		"Про прививки в разговоре ничего нет.",
		rx(`вакцин|прививк|привит`)},
	{"parasites", "Не спросили про обработки от паразитов",
		"Про обработки от глистов, блох и клещей в разговоре ничего нет.",
		rx(`паразит|глист|дегельминт|блох|клещ|обработ`)},
	{"previous_treatment", "Не спросили, чем лечили до приёма",
		"В разговоре нет того, что животное уже получало.",
		rx(`давали|давал|лечил|получал|принима|кололи|колол|терапи|пропил|курс`)},
	{"allergy", "Не спросили про аллергию на препараты",
		"Про аллергии и непереносимость в разговоре ничего нет.",
		rx(`аллерг|непереносим|реакци`)},
	{"chronic", "Не спросили про хронические болезни",
		"Про перенесённые и хронические болезни в разговоре ничего нет.",
		rx(`хроническ|болел|болеет|операци|перенес|раньше\s+(?:было|не\s+было)`)},
	{"neutering", "Не уточнили кастрацию или беременность",
		"Кастрация, стерилизация или беременность в разговоре не упомянуты.",
		rx(`кастр|стерил|беремен|течк|вязк`)},
	{"feeding", "Не спросили про кормление",
		"Про корм и рацион в разговоре ничего нет.",
		rx(`корм|рацион|диет|ест\s|еда|питани`)},
	{"contacts", "Не спросили про контакты с другими животными",
		"Про другие животные и прогулки в разговоре ничего нет.",
		rx(`контакт|других\s+животн|друг\p{L}*\s+(?:кош|соб|крыс|живот)|гуля|улиц|прогулк|один\s+живёт|одна\s+живёт`)},
}

func topicByKey(key string) (missedTopicDef, bool) {
	for _, t := range missedTopics {
		if t.key == key {
			return t, true
		}
	}
	return missedTopicDef{}, false
}

// topicEnum is the topics' keys as a JSON array, for the schema.
func topicEnum() string {
	keys := make([]string, len(missedTopics))
	for i, t := range missedTopics {
		keys[i] = t.key
	}
	b, _ := json.Marshal(keys)
	return string(b)
}

// topicList is the topics for the prompt: "key — what it is".
func topicList() string {
	out := ""
	for _, t := range missedTopics {
		out += "- " + t.key + " — " + t.title + "\n"
	}
	return out
}
