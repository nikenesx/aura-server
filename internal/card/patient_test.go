package card

import (
	"encoding/json"
	"strings"
	"testing"
	"time"
)

func day(s string) time.Time {
	t, err := time.Parse("2006-01-02", s)
	if err != nil {
		panic(err)
	}
	return t
}

func TestAgeAt(t *testing.T) {
	for _, c := range []struct{ born, at, want string }{
		{"2026-12-03", "2026-12-06", "3 дн."},
		{"2026-11-20", "2026-12-06", "2 нед."},
		{"2026-03-06", "2026-12-06", "9 мес."},
		{"2026-03-07", "2026-12-06", "8 мес."}, // the ninth month is not complete yet
		{"2025-12-06", "2026-12-06", "1 год"},
		{"2024-12-06", "2026-12-06", "2 года"},
		{"2021-12-06", "2026-12-06", "5 лет"},
		{"2015-12-06", "2026-12-06", "11 лет"},
		{"2005-12-06", "2026-12-06", "21 год"},
		{"2026-12-07", "2026-12-06", ""},
	} {
		if got := AgeAt(day(c.born), day(c.at)); got != c.want {
			t.Errorf("AgeAt(%s, %s) = %q, want %q", c.born, c.at, got, c.want)
		}
	}
}

func TestSexTitle(t *testing.T) {
	if SexTitle("male") != "М" || SexTitle(" Female ") != "Ж" || SexTitle("unknown") != "" || SexTitle("") != "" {
		t.Fatal("SexTitle")
	}
}

func headerCard() *Card {
	c := &Card{Template: VetAppointment.ID, Roles: map[string]string{}}
	for _, s := range VetAppointment.Sections {
		sv := SectionValue{Title: s.Title}
		for _, f := range s.Fields {
			sv.Fields = append(sv.Fields, FieldValue{Key: f.Key, Title: f.Title, List: f.List})
		}
		c.Sections = append(c.Sections, sv)
	}
	return c
}

func fieldOf(c *Card, key string) FieldValue {
	for _, s := range c.Sections {
		for _, f := range s.Fields {
			if f.Key == key {
				return f
			}
		}
	}
	return FieldValue{}
}

func str(s string) *string { return &s }

func editOf(key, value string) Edit {
	var e Edit
	raw, _ := json.Marshal(map[string]any{"sections": []any{map[string]any{"fields": []any{map[string]any{"key": key, "value": value}}}}})
	if err := json.Unmarshal(raw, &e); err != nil {
		panic(err)
	}
	return e
}

func TestApplyPatientOverwritesHeaderOnly(t *testing.T) {
	c := headerCard()
	for si, s := range c.Sections {
		for fi, f := range s.Fields {
			switch f.Key {
			case "pet_name":
				c.Sections[si].Fields[fi].Value, c.Sections[si].Fields[fi].Sources = str("Мусся"), []int{2}
			case "weight":
				c.Sections[si].Fields[fi].Value, c.Sections[si].Fields[fi].Sources = str("4,4 кг"), []int{5}
			case "breed":
				c.Sections[si].Fields[fi].Value, c.Sections[si].Fields[fi].Sources = str("сфинкс"), []int{1}
			}
		}
	}
	ApplyPatient(c, &Patient{
		VMPatientID: 55, Name: "Муся", Species: "Кошка", Sex: "female", OwnerName: "Иванова Анна Петровна",
		Birthday: "2020-05-01", At: day("2026-12-06"),
	})

	name := fieldOf(c, "pet_name")
	if *name.Value != "Муся" || name.Origin != OriginVetManager || len(name.Sources) != 0 {
		t.Fatalf("pet_name: %+v", name)
	}
	if v := fieldOf(c, "age"); v.Value == nil || *v.Value != "6 лет" {
		t.Fatalf("age: %+v", v)
	}
	if v := fieldOf(c, "sex"); *v.Value != "Ж" {
		t.Fatalf("sex: %+v", v)
	}
	if v := fieldOf(c, "owner_name"); *v.Value != "Иванова Анна Петровна" {
		t.Fatalf("owner: %+v", v)
	}
	// The record has no breed: what was said stays.
	if v := fieldOf(c, "breed"); *v.Value != "сфинкс" || v.Origin != "" || len(v.Sources) != 1 {
		t.Fatalf("breed must be left alone: %+v", v)
	}
	// Measured today, not in the record's header.
	if v := fieldOf(c, "weight"); *v.Value != "4,4 кг" || v.Origin != "" {
		t.Fatalf("weight: %+v", v)
	}
	if !strings.Contains(c.Text, "Муся") || strings.Contains(c.Text, "Мусся") {
		t.Fatalf("the text must be rendered again:\n%s", c.Text)
	}
}

func TestApplyPatientKeepsDoctorsOwnText(t *testing.T) {
	c := headerCard()
	c.Text, c.TextEdited = "мой текст", true
	ApplyPatient(c, &Patient{Name: "Муся"})
	if c.Text != "мой текст" {
		t.Fatalf("edited text was replaced: %q", c.Text)
	}
	ApplyPatient(nil, &Patient{})
	ApplyPatient(c, nil)
}

func TestOriginSurvivesStorageAndEditsClearIt(t *testing.T) {
	c := headerCard()
	ApplyPatient(c, &Patient{Name: "Муся", OwnerName: "Иванова Анна", At: day("2026-12-06")})
	raw, err := json.Marshal(c)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(raw), `"origin":"vetmanager"`) {
		t.Fatalf("origin missing: %s", raw)
	}
	back, err := Decode(raw)
	if err != nil {
		t.Fatal(err)
	}
	if fieldOf(back, "pet_name").Origin != OriginVetManager {
		t.Fatal("Decode lost the origin")
	}

	// The doctor saves the card untouched: the origin stays.
	same, ok := ApplyEdit(back, editOf("pet_name", "Муся"), 10)
	if !ok || fieldOf(same, "pet_name").Origin != OriginVetManager {
		t.Fatalf("an unchanged value keeps its origin: %+v", fieldOf(same, "pet_name"))
	}
	// The doctor changes the value: it is theirs now.
	edited, _ := ApplyEdit(back, editOf("pet_name", "Мурка"), 10)
	if f := fieldOf(edited, "pet_name"); *f.Value != "Мурка" || f.Origin != "" {
		t.Fatalf("an edited value loses the origin: %+v", f)
	}
}

func TestPatientPromptHasHeaderOnly(t *testing.T) {
	p := patientPrompt(&Patient{Name: "Муся", Species: "Кошка", OwnerName: "Иванова Анна", Birthday: "2020-05-01", Sex: "female"})
	for _, want := range []string{"кличка — Муся", "вид — Кошка", "владелец — Иванова Анна"} {
		if !strings.Contains(p, want) {
			t.Errorf("prompt lacks %q:\n%s", want, p)
		}
	}
	if patientPrompt(nil) != "" {
		t.Fatal("no patient, no block")
	}
}
