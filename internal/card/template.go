package card

// Template describes the fields of an appointment card. Templates will live in
// the database; until then VetAppointment is the only one.
type Template struct {
	ID       string
	Sections []Section
}

type Section struct {
	// Title is printed above the section in the text card; empty prints none.
	Title  string
	Fields []Field
}

type Field struct {
	// Key names the field in the JSON the model writes and the API returns.
	Key   string
	Title string
	// Hint tells the model what belongs in the field.
	Hint string
	// List fields hold numbered items, like prescriptions.
	List bool
	// Verbatim fields are names: every word must have been said in the cited
	// phrases. Other fields may be the model's summary of what was said.
	Verbatim bool
}

// VetAppointment follows the clinic's printed card: patient header,
// complaints and exam, then "Рекомендации и назначения".
var VetAppointment = Template{
	ID: "vet_appointment_v1",
	Sections: []Section{
		{
			Fields: []Field{
				{Key: "owner_name", Title: "Ф.И.О. владельца", Hint: "Фамилия, имя и отчество владельца животного, если их назвали.", Verbatim: true},
				{Key: "pet_name", Title: "Питомец", Hint: "Кличка животного.", Verbatim: true},
				{Key: "species", Title: "Вид животного", Hint: "Кошка, собака, кролик и т. п."},
				{Key: "age", Title: "Возраст", Hint: "Как назван: «9 мес.», «5 лет»."},
				{Key: "sex", Title: "Пол", Hint: "«Ж» или «М»; кастрация или стерилизация, если сказано."},
				{Key: "breed", Title: "Порода", Hint: "Порода, если её назвали. «б/п», только если прямо сказали, что без породы."},
				{Key: "weight", Title: "Вес животного", Hint: "С единицами, как назван: «2,4 кг»."},
				{Key: "temperature", Title: "Температура животного", Hint: "Измеренная на приёме, в °C."},
			},
		},
		{
			Fields: []Field{
				{Key: "complaints", Title: "Жалобы", Hint: "С чем обратился владелец, по его словам."},
				{Key: "anamnesis", Title: "Анамнез", Hint: "Длительность и развитие симптомов, питание, содержание, вакцинация, обработки от паразитов, перенесённые болезни, лечение до этого приёма, препараты, которые животное уже получает. Со слов владельца и врача, без выводов."},
				{Key: "examination", Title: "Данные осмотра", Hint: "Только то, что врач сказал, осматривая животное: состояние, слизистые, кожа, уши, лимфоузлы, пальпация, аускультация, ЧСС, ЧДД, результаты сделанных на приёме исследований. Каждый показатель с тем, к чему он относится («дыхание 84 в минуту», а не просто «84»)."},
			},
		},
		{
			Title: "Рекомендации и назначения",
			Fields: []Field{
				{Key: "diagnosis", Title: "Диагноз", Hint: "Диагноз или предварительный диагноз словами врача, только если врач его произнёс."},
				{Key: "differential_diagnosis", Title: "Дифференциальный диагноз", Hint: "Только заболевания, которые врач вслух назвал как возможные или для исключения. От себя не добавляй ничего."},
				{Key: "prognosis", Title: "Прогноз", Hint: "Прогноз, только если врач его прямо произнёс, его словами."},
				{Key: "tests", Title: "Рекомендованные исследования", Hint: "Анализы и диагностика, которые врач назначил или рекомендовал сделать; сделанное на приёме — с пометкой «сделано»."},
				{
					Key:   "recommendations",
					Title: "Рекомендации",
					Hint:  "Каждое назначение отдельным пунктом: препарат с дозой, способом, кратностью и длительностью; обработка помещения; обработки от паразитов; уход; кормление; повторный приём.",
					List:  true,
				},
			},
		},
	},
}
