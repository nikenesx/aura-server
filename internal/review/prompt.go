package review

import (
	"fmt"
	"strings"

	"github.com/nikenesx/aura-server/internal/card"
	"github.com/nikenesx/aura-server/internal/llm"
)

// The card prompt forbids the model to add anything of its own, and this one
// asks it to: so it is a prompt of its own, not a change to the card's.
const systemPrompt = `Ты — опытный ветеринарный врач, который по просьбе коллеги просматривает его приём: расшифровку разговора и составленную по ней карту. Твоя задача — коротко подсказать, что врач мог упустить или записать неточно. Решает всегда врач.

Правила:
1. Опирайся только на расшифровку и карту. Не придумывай то, чего в них нет.
2. В sources укажи номера фраз расшифровки (числа в квадратных скобках), на которые опирается замечание. Для замечаний о том, что врач чего-то не спросил, sources может быть пустым.
3. Не называй собственных доз и цифр. Если доза вызывает сомнение, напиши, что именно проверить, и приведи слова из расшифровки или карты.
4. Не повторяй то, что врач уже выяснил или записал в карте.
5. Пиши кратко и по-русски, без лишних слов. Тон — доброжелательный, как у коллеги, а не у проверяющего.

Что составить:
- missed_questions — чего врач не спросил, не измерил или не записал и что здесь важно. Не больше 4, только самые важные именно для этой жалобы; общие вопросы «для галочки» не нужны. Если важного нет, верни пустой список. Обычно проверяют: давность и развитие симптомов; аппетит и питьё; рвоту, стул, мочеиспускание; вакцинацию и обработки от паразитов; что животное уже получало и чем лечили; хронические болезни и аллергии на препараты; кормление; контакты с другими животными; кастрацию или беременность, если это влияет на лечение. Берись только за то, что относится к жалобам этого пациента.
- prescription_issues — назначения, которые стоит перепроверить: дозу, сказанную не так, как записана в карте; препарат, который не подходит этому виду животных или его состоянию; сочетание препаратов; противоречие между расшифровкой и картой. Не больше 6. Если сомнений нет, верни пустой список.
- differential — 2–5 диагнозов, которые стоит иметь в виду с учётом жалоб и осмотра, с обоснованием (в detail — почему подходит, ссылки на фразы в sources) и next_steps — что спросить или назначить, чтобы подтвердить или исключить. Диагнозы — гипотезы, а не заключение. Предлагай только то, на что есть признаки в расшифровке или карте, и только то, что реально бывает у этого вида животных; не заполняй список ради количества. Не вставляй номера фраз в текст: они только в sources.

severity: info — просто подсказка; warning — стоит проверить до того, как закрыть карту. Для вопросов и диагнозов всегда info; warning только для назначений, где есть реальное сомнение.`

// historyPrompt tells the model what the patient's earlier appointments say.
// It is there so the model does not ask the doctor again for what is already on
// record: at a repeat visit much goes unsaid because both sides know it.
func historyPrompt(h *card.History) string {
	if h.Empty() {
		return ""
	}
	return "Прошлые приёмы этого пациента (справка, это не часть сегодняшнего разговора). " +
		"На повторном приёме врач и владелец не повторяют то, что выяснили раньше. " +
		"Не предлагай спросить, измерить или записать то, что уже известно из этих приёмов и не могло измениться " +
		"(вес за последний месяц, хронические болезни, аллергии, вакцинация, обработки, прошлое лечение). " +
		"Не ссылайся на эти приёмы в sources: sources — только фразы расшифровки.\n" +
		card.HistoryLines(h) + "\n"
}

// speakerTitles is how the review prompt names who speaks.
var speakerTitles = map[string]string{card.RoleDoctor: "врач", card.RoleOwner: "владелец", card.RoleOther: "другой участник"}

// messages builds the request. lines is empty in card_only mode.
func messages(in Input, withTranscript bool) []llm.Message {
	var b strings.Builder
	b.WriteString(card.PatientHeader(in.Patient))
	if in.Patient != nil {
		b.WriteString(historyPrompt(in.Patient.History))
	}

	b.WriteString("Карта приёма, как она записана сейчас:\n")
	if in.Card != nil {
		for _, s := range in.Card.Sections {
			for _, f := range s.Fields {
				switch {
				case f.List && len(f.Items) > 0:
					fmt.Fprintf(&b, "- %s:\n", f.Title)
					for i, it := range f.Items {
						fmt.Fprintf(&b, "  %d) %s\n", i+1, it.Text)
					}
				case f.List || f.Value == nil:
					fmt.Fprintf(&b, "- %s: не записано\n", f.Title)
				default:
					fmt.Fprintf(&b, "- %s: %s\n", f.Title, *f.Value)
				}
			}
		}
	}

	if withTranscript {
		b.WriteString("\nРасшифровка приёма. Формат строки: [номер фразы] кто говорит: текст.\n\n")
		for i, line := range in.Lines {
			who := line.Speaker
			if t, ok := speakerTitles[in.Roles[line.Speaker]]; ok {
				who = t
			}
			fmt.Fprintf(&b, "[%d] %s: %s\n", i, who, line.Text)
		}
	} else {
		b.WriteString("\nРасшифровка слишком длинная и не приложена: опирайся только на карту, sources оставляй пустыми.\n")
	}
	return []llm.Message{
		{Role: "system", Content: systemPrompt},
		{Role: "user", Content: b.String()},
	}
}

// estimateTokens is a rough size of a prompt. Russian text runs about three
// characters to a token for the models in use; an estimate is enough to decide
// whether the transcript fits.
func estimateTokens(msgs []llm.Message) int {
	n := 0
	for _, m := range msgs {
		n += len([]rune(m.Content))
	}
	return n / 3
}
