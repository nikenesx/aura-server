package card

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/nikenesx/aura-server/internal/llm"
)

// partsModel answers the requests a card is made of, by their names. facts are
// given once each, to the request whose part and task they belong to.
type partsModel struct {
	mu      sync.Mutex
	facts   []string // `"field":…,"text":…,"sources":[…]` of the part that has the first source
	marks   map[string]string
	judged  map[string]string // piece of a fact -> yes/past/no
	fail    map[string]error  // request name -> error
	systems map[string]string
	users   map[string][]string
	reply   string // of the one-request card
}

var firstSource = regexp.MustCompile(`"sources":\[(\d+)`)
var factField = regexp.MustCompile(`"field":"([^"]+)"`)

func (m *partsModel) JSONStream(_ context.Context, messages []llm.Message, name string, schema any, _ llm.Sampling, _ func(int)) (json.RawMessage, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	user := messages[1].Content
	if m.users == nil {
		m.users = map[string][]string{}
	}
	m.users[name] = append(m.users[name], user)
	if err := m.fail[name]; err != nil {
		return nil, err
	}
	raw, _ := json.Marshal(schema)
	switch name {
	case "part_facts":
		_, part, _ := strings.Cut(user, "Часть расшифровки.")
		part, task, _ := strings.Cut(part, "ЗАДАНИЕ.")
		var got []string
		for _, f := range m.facts {
			if strings.Contains(part, "["+firstSource.FindStringSubmatch(f)[1]+"]") &&
				strings.Contains(task, "- "+factField.FindStringSubmatch(f)[1]+":") {
				if !strings.Contains(f, `"about"`) {
					f = `"about":"patient",` + f
				}
				got = append(got, "{"+f+"}")
			}
		}
		return json.RawMessage(`{"facts":[` + strings.Join(got, ",") + `]}`), nil
	case "confirm_facts":
		got := map[string]string{}
		for _, l := range regexp.MustCompile(`(?m)^Запись (\d+)\. (.*)$`).FindAllStringSubmatch(user, -1) {
			got[l[1]] = confirmYes
			for piece, v := range m.judged {
				if strings.Contains(l[2], piece) {
					got[l[1]] = v
				}
			}
		}
		return json.Marshal(got)
	case "phrase_marks":
		return json.Marshal(m.marks)
	case "fact_repeats", "same_records", "joined_records":
		return json.RawMessage(`{}`), nil
	case "weight":
		return json.RawMessage(`{"weight":0}`), nil
	}
	_ = raw
	return json.RawMessage(m.reply), nil
}

func fact1(field, text string, sources ...int) string {
	raw, _ := json.Marshal(sources)
	return fmt.Sprintf(`"field":%q,"text":%q,"sources":%s`, field, text, raw)
}

// visit is an appointment long enough to be read in parts.
func visit() []Line {
	return []Line{
		{Speaker: "speaker_0", Text: "Здравствуйте, с чем пришли?"},
		{Speaker: "speaker_1", Text: "Он хромает на левую лапу третий день."},
		{Speaker: "speaker_0", Text: "Давайте взвесимся. Ага, семь триста."},
		{Speaker: "speaker_1", Text: "Ест хорошо, рвоты не было."},
		{Speaker: "speaker_0", Text: "Бывает, что у такс от этого отказывают задние лапы, там уже паралич и операция."},
		{Speaker: "speaker_0", Text: "Так, пишем: растяжение связок."},
		{Speaker: "speaker_0", Text: "Мелоксидил даём по 2 миллилитра один раз в день, пять дней."},
		{Speaker: "speaker_0", Text: "И лапу мажем гелем три раза в день."},
		{Speaker: "speaker_0", Text: "Если не пройдёт, сделаем рентген лапы."},
	}
}

var visitRoles = map[string]string{"speaker_0": RoleDoctor, "speaker_1": RoleOwner}

func makeVisit(t *testing.T, m *partsModel, patient *Patient) *Card {
	t.Helper()
	c, err := newTestGenerator(m).Make(context.Background(), visit(), visitRoles, patient, nil)
	if err != nil {
		t.Fatal(err)
	}
	return c
}

func TestCardIsMadeOfParts(t *testing.T) {
	m := &partsModel{
		facts: []string{
			fact1("жалобы", "хромает на левую лапу третий день", 1),
			fact1("анамнез", "рвоты не было", 3),
			fact1("диагноз", "растяжение связок", 5),
			`"about":"example",` + fact1("диагноз", "паралич задних лап", 4),
			fact1("рекомендации", "Мелоксидил — по 2 мл, 1 раз в день, 5 дней", 6),
			fact1("рекомендации", "гель на лапу 3 раза в день", 7),
		},
		marks: map[string]string{"4": aboutExample},
	}
	c := makeVisit(t, m, nil)
	for _, want := range []string{"хромает на левую лапу третий день", "рвоты не было", "Диагноз: растяжение связок",
		"Мелоксидил — по 2 мл, 1 раз в день, 5 дней", "гель на лапу 3 раза в день", "7,3 кг"} {
		if !strings.Contains(c.Text, want) {
			t.Errorf("card lacks %q:\n%s", want, c.Text)
		}
	}
	if strings.Contains(c.Text, "паралич") {
		t.Errorf("another animal's disease is in the card:\n%s", c.Text)
	}
	if len(c.Doubts) != 0 || c.Roles["speaker_0"] != RoleDoctor {
		t.Errorf("doubts %+v, roles %v", c.Doubts, c.Roles)
	}
}

func TestDoubtfulIsShownNotPrescribed(t *testing.T) {
	m := &partsModel{
		facts: []string{
			fact1("рекомендации", "гель на лапу 3 раза в день", 7),
			fact1("рекомендации", "Мелоксидил — по 2 мл, 1 раз в день, 5 дней", 6),
			fact1("диагноз", "растяжение связок", 5),
		},
		judged: map[string]string{"гель": confirmNo, "растяжение": confirmPast},
	}
	c := makeVisit(t, m, nil)
	if strings.Contains(c.Text, "гель") || strings.Contains(c.Text, "растяжение") || !strings.Contains(c.Text, "Мелоксидил") {
		t.Fatalf("card:\n%s", c.Text)
	}
	if len(c.Doubts) != 1 || !strings.Contains(c.Doubts[0].Text, "гель на лапу") || !slices.Equal(c.Doubts[0].Sources, []int{7}) {
		t.Fatalf("doubts %+v", c.Doubts)
	}

	// It lives through storage and the doctor's edit, and is listed beside the text.
	raw, _ := json.Marshal(c)
	again, err := Decode(raw)
	if err != nil || len(again.Doubts) != 1 {
		t.Fatalf("decoded: %v, %+v", err, again)
	}
	if edited, ok := ApplyEdit(again, Edit{}, len(visit())); ok && len(edited.Doubts) != 1 {
		t.Fatal("an edit lost the doubts")
	}
	d := OwnDoc(c, KindCard)
	if len(d.Rest) != 1 || !strings.HasPrefix(d.Rest[0].Text, "Проверьте: ") || strings.Contains(d.Text(), "гель") {
		t.Fatalf("doc rest %+v", d.Rest)
	}
	if d := OwnDoc(c, KindRecommendations); len(d.Rest) != 0 {
		t.Fatalf("the owner's sheet has doubts: %+v", d.Rest)
	}
	with := LayoutRequest{Kind: KindCard, Template: "Жалобы:", Card: c}
	plain := *c
	plain.Doubts = nil
	without := with
	without.Card = &plain
	if with.Hash() == without.Hash() {
		t.Fatal("doubts must be part of the hash")
	}
}

func TestDoseOfAnotherDrugIsNotWritten(t *testing.T) {
	m := &partsModel{facts: []string{fact1("рекомендации", "Мелоксидил — по 4 мл, 3 раза в день, 10 дней", 6)}}
	c := makeVisit(t, m, nil)
	for _, bad := range []string{"4 мл", "10 дней"} {
		if strings.Contains(c.Text, bad) {
			t.Errorf("a dose nobody said (%s):\n%s", bad, c.Text)
		}
	}
}

func TestFailedPartsFallBackToOneRequest(t *testing.T) {
	m := &partsModel{reply: reply, fail: map[string]error{"part_facts": errors.New("bad schema")}}
	makeVisit(t, m, nil)
	if len(m.users) < 2 {
		t.Fatalf("asked only %v", len(m.users))
	}
	// Marks and confirmations are extra eyes: the card is made without them.
	m = &partsModel{facts: []string{fact1("диагноз", "растяжение связок", 5)},
		fail: map[string]error{"phrase_marks": errors.New("x"), "confirm_facts": errors.New("x")}}
	if c := makeVisit(t, m, nil); !strings.Contains(c.Text, "растяжение связок") {
		t.Fatalf("card:\n%s", c.Text)
	}
}

func TestTodaysClinicRecordIsNotShownToTheModel(t *testing.T) {
	today := time.Date(2026, 12, 17, 12, 0, 0, 0, time.UTC)
	h := &History{Items: []HistoryItem{
		{At: today.Add(-2 * time.Hour), Source: HistoryVetManager, Diagnosis: "сегодняшний"},
		{At: today.Add(-3 * time.Hour), Source: HistoryAura, Diagnosis: "утренний"},
		{At: today.AddDate(0, -1, 0), Source: HistoryVetManager, Diagnosis: "прошлый"},
	}}
	m := &partsModel{}
	makeVisit(t, m, &Patient{Name: "Рекс", History: h, At: today})
	got := strings.Join(m.users["part_facts"], "\n")
	if strings.Contains(got, "сегодняшний") || !strings.Contains(got, "утренний") || !strings.Contains(got, "прошлый") {
		t.Fatalf("prompt:\n%s", got)
	}
	if len(h.Items) != 3 {
		t.Fatal("the stored history was changed")
	}
}

func TestPartsCoverEveryPhraseOnce(t *testing.T) {
	var long []Line
	for i := range 200 {
		long = append(long, Line{Text: strings.Repeat("слово ", 1+i%40)})
	}
	next := 0
	for _, p := range partsOf(long) {
		if p.from != next || p.to-p.from > partPhrases+partTail {
			t.Fatalf("part %+v after %d", p, next)
		}
		next = p.to
	}
	if next != len(long) {
		t.Fatalf("covered %d of %d", next, len(long))
	}
}

func TestExampleStretches(t *testing.T) {
	ls := []Line{{Text: "У него камень"}, {Text: "Бывает так"}, {Text: "вот такса"}, {Text: "бывают и кисты"}, {Text: "видите?"},
		{Text: "Допустим, тут"}, {Text: "и ещё бывает"}, {Text: "Что касается его"}}
	marks := map[int]string{}
	exampleStretches(ls, marks)
	if marks[0] != "" || marks[2] != aboutExample || marks[6] != aboutExample || marks[7] != "" {
		t.Fatalf("marks %v", marks)
	}
	marks = map[int]string{}
	exampleStretches([]Line{{Text: "Рвота бывает?"}, {Text: "Нет"}}, marks)
	if len(marks) != 0 {
		t.Fatalf("a question is no example: %v", marks)
	}
}

func TestSameFact(t *testing.T) {
	for _, c := range []struct {
		a, b string
		same bool
	}{
		{"резорбция зубов", "резорбция зуба на нижней челюсти", true},
		{"рвоты не было", "рвота была", false},
		{"Мелоксидил 2 мл", "Мелоксидил 4 мл", false},
		{"общий анализ крови", "анализ мочи", false},
	} {
		if got := sameFact(c.a, c.b); got != c.same {
			t.Errorf("sameFact(%q, %q) = %v", c.a, c.b, got)
		}
	}
}

func TestAnotherKindOfAnimalIsLeftOut(t *testing.T) {
	if got := otherKind("выписать кота после светлой мочи", "dog"); got != "cat" {
		t.Errorf("otherKind = %q", got)
	}
	for _, text := range []string{"живёт с котёнком", "который ест", "котором часу"} {
		if got := otherKind(text, "cat"); got != "" {
			t.Errorf("otherKind(%q) = %q", text, got)
		}
	}
	if otherKind("выписать кота", "") != "" {
		t.Error("unknown species leaves everything")
	}
	if patientKind("Собаки", nil) != "dog" || patientKind("", []found{{Field: "species", Text: "кошка"}}) != "cat" {
		t.Error("patientKind")
	}
	for in, want := range map[string]string{"мужской": "М", "Ж": "Ж", "кота": "", "собаки": "", "самка": "Ж"} {
		if got := sexOf(in); got != want {
			t.Errorf("sexOf(%q) = %q", in, got)
		}
	}
}

func TestUnsaidDiseaseNameIsNotACorrection(t *testing.T) {
	ev := newEvidence([]Line{{Text: "Капли от блох, фипроник для кошек, и калицивироз исключим."}})
	if ev.allHeard("вирус кошачьего перитонита") {
		t.Error("перитонит was never said")
	}
	if !ev.allHeard("калицивироз") {
		t.Error("калицивироз was said")
	}
}
