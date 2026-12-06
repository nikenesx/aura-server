package vetmanager

import (
	"encoding/json"
	"strconv"
	"strings"
	"time"
)

// The types below are what aura-server uses of VetManager's answers. Fields the
// server has no use for (phones, addresses, balances) are never decoded, so
// they cannot leak into logs, caches or responses.

// User is a VetManager employee.
type User struct {
	ID         int64
	LastName   string
	FirstName  string
	MiddleName string
	Login      string
	Nickname   string
	Active     bool
	Position   string
}

// FullName is "Last First Middle".
func (u User) FullName() string { return joinName(u.LastName, u.FirstName, u.MiddleName) }

// Pet is a patient.
type Pet struct {
	ID        int64
	Name      string
	Species   string
	Breed     string
	Sex       string
	Birthday  *time.Time
	WeightKg  float64 // 0 when unknown
	Note      string
	Status    string
	OwnerID   int64
	OwnerName string
}

// Admission is a scheduled visit.
type Admission struct {
	ID          int64
	At          time.Time
	Length      time.Duration
	Status      string
	TypeID      int64
	Description string
	UserID      int64 // the doctor
	PatientID   int64
	ClientID    int64
	Pet         Pet
	OwnerName   string
}

// SearchResult is an owner found by a search, with their pets.
type SearchResult struct {
	ClientID  int64
	OwnerName string
	Pets      []Pet
}

func joinName(parts ...string) string {
	var out []string
	for _, p := range parts {
		if p = strings.TrimSpace(p); p != "" {
			out = append(out, p)
		}
	}
	return strings.Join(out, " ")
}

// flexInt reads a JSON number or a numeric string; anything else is 0.
type flexInt int64

func (f *flexInt) UnmarshalJSON(b []byte) error {
	s := strings.Trim(strings.TrimSpace(string(b)), `"`)
	if n, err := strconv.ParseInt(s, 10, 64); err == nil {
		*f = flexInt(n)
	} else if x, err := strconv.ParseFloat(s, 64); err == nil {
		*f = flexInt(x)
	} else {
		*f = 0
	}
	return nil
}

// flexFloat reads a JSON number or a numeric string such as "4.5000000000".
type flexFloat float64

func (f *flexFloat) UnmarshalJSON(b []byte) error {
	s := strings.Trim(strings.TrimSpace(string(b)), `"`)
	if x, err := strconv.ParseFloat(s, 64); err == nil {
		*f = flexFloat(x)
	} else {
		*f = 0
	}
	return nil
}

type rawTitle struct {
	Title string `json:"title"`
}

type rawClient struct {
	ID         flexInt `json:"id"`
	LastName   string  `json:"last_name"`
	FirstName  string  `json:"first_name"`
	MiddleName string  `json:"middle_name"`
}

func (c *rawClient) name() string {
	if c == nil {
		return ""
	}
	return joinName(c.LastName, c.FirstName, c.MiddleName)
}

type rawPet struct {
	ID       flexInt   `json:"id"`
	Alias    string    `json:"alias"`
	Birthday string    `json:"birthday"`
	Sex      string    `json:"sex"`
	Weight   flexFloat `json:"weight"`
	Note     string    `json:"note"`
	Status   string    `json:"status"`
	OwnerID  flexInt   `json:"owner_id"`
	// An admission nests the pet with breed_data and pet_type_data; the pet
	// endpoint itself says breed and type.
	BreedData   *rawTitle  `json:"breed_data"`
	PetTypeData *rawTitle  `json:"pet_type_data"`
	Breed       *rawTitle  `json:"breed"`
	Type        *rawTitle  `json:"type"`
	Owner       *rawClient `json:"owner"`
}

func (p rawPet) pet(loc *time.Location) Pet {
	out := Pet{
		ID: int64(p.ID), Name: strings.TrimSpace(p.Alias), Sex: p.Sex, WeightKg: float64(p.Weight),
		Note: p.Note, Status: p.Status, OwnerID: int64(p.OwnerID), Birthday: parseDate(p.Birthday, loc),
		OwnerName: p.Owner.name(),
	}
	for _, t := range []*rawTitle{p.Breed, p.BreedData} {
		if t != nil && out.Breed == "" {
			out.Breed = strings.TrimSpace(t.Title)
		}
	}
	for _, t := range []*rawTitle{p.Type, p.PetTypeData} {
		if t != nil && out.Species == "" {
			out.Species = strings.TrimSpace(t.Title)
		}
	}
	if out.OwnerID == 0 && p.Owner != nil {
		out.OwnerID = int64(p.Owner.ID)
	}
	return out
}

type rawAdmission struct {
	ID          flexInt    `json:"id"`
	Date        string     `json:"admission_date"`
	Length      string     `json:"admission_length"`
	Description string     `json:"description"`
	Status      string     `json:"status"`
	TypeID      flexInt    `json:"type_id"`
	UserID      flexInt    `json:"user_id"`
	PatientID   flexInt    `json:"patient_id"`
	ClientID    flexInt    `json:"client_id"`
	Pet         *rawPet    `json:"pet"`
	Client      *rawClient `json:"client"`
}

func (a rawAdmission) admission(loc *time.Location) Admission {
	out := Admission{
		ID: int64(a.ID), Length: parseClock(a.Length), Status: a.Status, TypeID: int64(a.TypeID),
		Description: a.Description, UserID: int64(a.UserID), PatientID: int64(a.PatientID),
		ClientID: int64(a.ClientID), OwnerName: a.Client.name(),
	}
	if t, err := time.ParseInLocation(timeLayout, a.Date, loc); err == nil {
		out.At = t
	}
	if a.Pet != nil {
		out.Pet = a.Pet.pet(loc)
		if out.Pet.ID == 0 {
			out.Pet.ID = out.PatientID
		}
		if out.Pet.OwnerName == "" {
			out.Pet.OwnerName = out.OwnerName
		}
	}
	return out
}

type rawUser struct {
	ID         flexInt   `json:"id"`
	LastName   string    `json:"last_name"`
	FirstName  string    `json:"first_name"`
	MiddleName string    `json:"middle_name"`
	Login      string    `json:"login"`
	Nickname   string    `json:"nickname"`
	IsActive   flexInt   `json:"is_active"`
	Position   *rawTitle `json:"position"`
}

func (u rawUser) user() User {
	out := User{
		ID: int64(u.ID), LastName: u.LastName, FirstName: u.FirstName, MiddleName: u.MiddleName,
		Login: u.Login, Nickname: u.Nickname, Active: u.IsActive != 0,
	}
	if u.Position != nil {
		out.Position = u.Position.Title
	}
	return out
}

type rawSearchPet struct {
	PetID    flexInt `json:"pet_id"`
	Alias    string  `json:"alias"`
	Birthday string  `json:"birthday"`
	Sex      string  `json:"sex"`
	Breed    string  `json:"breed"`
	PetType  string  `json:"pet_type_title"`
	OwnerID  flexInt `json:"owner_id"`
}

type rawSearchClient struct {
	ClientID   flexInt        `json:"client_id"`
	LastName   string         `json:"last_name"`
	FirstName  string         `json:"first_name"`
	MiddleName string         `json:"middle_name"`
	Pets       []rawSearchPet `json:"pets"`
}

func (c rawSearchClient) result(loc *time.Location) SearchResult {
	out := SearchResult{ClientID: int64(c.ClientID), OwnerName: joinName(c.LastName, c.FirstName, c.MiddleName)}
	for _, p := range c.Pets {
		out.Pets = append(out.Pets, Pet{
			ID: int64(p.PetID), Name: strings.TrimSpace(p.Alias), Species: p.PetType, Breed: p.Breed, Sex: p.Sex,
			Birthday: parseDate(p.Birthday, loc), OwnerID: out.ClientID, OwnerName: out.OwnerName,
		})
	}
	return out
}

const (
	timeLayout = "2006-01-02 15:04:05"
	dateLayout = "2006-01-02"
)

// parseDate reads "2006-01-02"; empty and "0000-00-00" mean no date.
func parseDate(s string, loc *time.Location) *time.Time {
	if len(s) >= 10 {
		s = s[:10]
	}
	t, err := time.ParseInLocation(dateLayout, s, loc)
	if err != nil {
		return nil
	}
	return &t
}

// parseClock reads "HH:MM:SS" as a duration.
func parseClock(s string) time.Duration {
	var h, m, sec int
	parts := strings.Split(s, ":")
	if len(parts) < 2 {
		return 0
	}
	h, _ = strconv.Atoi(parts[0])
	m, _ = strconv.Atoi(parts[1])
	if len(parts) > 2 {
		sec, _ = strconv.Atoi(parts[2])
	}
	return time.Duration(h)*time.Hour + time.Duration(m)*time.Minute + time.Duration(sec)*time.Second
}

// envelope is the shape of every answer: {"success", "message", "data"}.
type envelope struct {
	Success bool            `json:"success"`
	Message string          `json:"message"`
	Data    json.RawMessage `json:"data"`
}
