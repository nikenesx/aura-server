package appointments

import (
	"encoding/json"
	"time"

	"github.com/nikenesx/aura-server/internal/store"
)

// summaryView is one row of the history list.
type summaryView struct {
	ID          string       `json:"id"`
	CreatedAt   time.Time    `json:"created_at"`
	Filename    string       `json:"filename"`
	DurationSec float64      `json:"duration_sec"`
	Status      store.Status `json:"status"`
	Progress    int          `json:"progress"`
	Error       string       `json:"error,omitempty"`
	CardError   string       `json:"card_error,omitempty"`
	PetName     string       `json:"pet_name,omitempty"`
	Species     string       `json:"species,omitempty"`
	OwnerName   string       `json:"owner_name,omitempty"`
	Diagnosis   string       `json:"diagnosis,omitempty"`
	// The patient the recording is about, when one was chosen.
	PatientID *string `json:"patient_id,omitempty"`
}

// detailView is everything the appointment screen shows. JSON documents pass
// through as stored.
type detailView struct {
	ID           string          `json:"id"`
	CreatedAt    time.Time       `json:"created_at"`
	UpdatedAt    time.Time       `json:"updated_at"`
	Filename     string          `json:"filename"`
	AudioBytes   int64           `json:"audio_bytes"`
	DurationSec  float64         `json:"duration_sec"`
	Status       store.Status    `json:"status"`
	Progress     int             `json:"progress"`
	Error        string          `json:"error,omitempty"`
	Transcript   json.RawMessage `json:"transcript"`
	Roles        json.RawMessage `json:"roles"`
	Waveform     json.RawMessage `json:"waveform"`
	Card         json.RawMessage `json:"card"`
	CardEditedAt *time.Time      `json:"card_edited_at"`
	CardError    string          `json:"card_error,omitempty"`
	// The patient, the header taken from their record, whether their earlier
	// appointments are shown to the model, and the ones that were.
	PatientID  *string         `json:"patient_id"`
	Patient    json.RawMessage `json:"patient"`
	UseHistory bool            `json:"use_history"`
	// HistoryKeys are the earlier appointments the doctor ticked; null when they were never asked.
	HistoryKeys []string        `json:"history_keys"`
	History     json.RawMessage `json:"history"`
	// CardTemplateID is the clinic's card template chosen for the final card;
	// null: the default one.
	CardTemplateID *string `json:"card_template_id"`
	// Review is the state of the card review, null when none was asked for.
	Review *reviewBadge `json:"review"`
}

func detail(a store.Appointment) detailView {
	return detailView{
		ID:           a.ID,
		CreatedAt:    a.CreatedAt,
		UpdatedAt:    a.UpdatedAt,
		Filename:     a.Filename,
		AudioBytes:   a.AudioBytes,
		DurationSec:  a.DurationSec,
		Status:       a.Status,
		Progress:     a.Progress,
		Error:        a.Error,
		Transcript:   orNull(a.Transcript),
		Roles:        orNull(a.Roles),
		Waveform:     orNull(a.Waveform),
		Card:         orNull(a.Card),
		CardEditedAt: a.CardEditedAt,
		CardError:    a.CardError,

		PatientID:   a.PatientID,
		Patient:     orNull(a.Patient),
		UseHistory:  !a.HistoryOff,
		HistoryKeys: a.HistoryKeys,
		History:     orNull(a.History),

		CardTemplateID: a.CardTemplateID,
	}
}

func summary(a store.Appointment) summaryView {
	v := summaryView{
		ID:          a.ID,
		CreatedAt:   a.CreatedAt,
		Filename:    a.Filename,
		DurationSec: a.DurationSec,
		Status:      a.Status,
		Progress:    a.Progress,
		Error:       a.Error,
		CardError:   a.CardError,
	}
	v.PetName, v.Species, v.OwnerName, v.Diagnosis = a.PetName, a.Species, a.OwnerName, a.Diagnosis
	v.PatientID = a.PatientID
	return v
}

func orNull(v json.RawMessage) json.RawMessage {
	if len(v) == 0 {
		return json.RawMessage("null")
	}
	return v
}
