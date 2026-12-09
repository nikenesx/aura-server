// Package review looks over a finished appointment card and points out what the
// doctor may have missed or got wrong: questions that were not asked, doubtful
// prescriptions, diagnoses worth ruling out.
//
// Three things make the findings. Plain rules (rules.go) check what needs no
// judgement: an empty weight, a prescription without a frequency. The card is
// checked against the conversation (Discrepancies): a dose or a drug in the
// card nobody said. The model (review.go) only picks which of a fixed list of
// questions matter for the complaint and quotes where a prescription differs
// from what was said; guards (guards.go) check each against the transcript. It
// gives no diagnoses and no opinion on the treatment: a small model's were
// more often noise than help.
package review

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"strconv"
)

// PromptVersion names the prompt and guards that make a review. Change it with
// them, so the doctors' verdicts can be compared across versions.
const PromptVersion = "review_v4"

// Disclaimer goes with every review.
const Disclaimer = "Подсказки сформированы ИИ и не заменяют решение врача."

// Categories of an item.
const (
	CategoryMissedQuestion = "missed_question" // something the doctor did not ask or record
	CategoryPrescription   = "prescription"    // a prescription worth a second look
	CategoryInconsistency  = "inconsistency"   // the card and the conversation disagree, or the card is incomplete
	CategoryDiagnosis      = "diagnosis"       // a diagnosis to rule out
)

// Severities of an item.
const (
	SeverityInfo     = "info"
	SeverityWarning  = "warning"
	SeverityCritical = "critical"
)

// Where an item came from.
const (
	OriginRule = "rule"
	OriginLLM  = "llm"
)

// Modes say what a review was made from.
const (
	ModeFull      = "full"       // the transcript and the card
	ModeCardOnly  = "card_only"  // the transcript was too long for the model: the card alone
	ModeRulesOnly = "rules_only" // the model was unavailable: only the built-in checks
)

// Item is one finding.
type Item struct {
	// ID is "r1", "r2", ...: made when the review is assembled, it is what the
	// doctor's verdict refers to.
	ID       string `json:"id"`
	Category string `json:"category"`
	Severity string `json:"severity"`
	Origin   string `json:"origin"`
	Title    string `json:"title"`
	Detail   string `json:"detail"`
	// CardField is the card field the finding is about, when it is about one.
	CardField string `json:"card_field,omitempty"`
	// Sources are the transcript phrases the finding rests on.
	Sources []int `json:"sources"`
	// NextSteps are questions and tests that would confirm or rule out a diagnosis.
	NextSteps []string `json:"next_steps,omitempty"`
}

// Result is what a finished review stores.
type Result struct {
	Items []Item `json:"items"`
}

// Output is what making a review gives back.
type Output struct {
	Items []Item
	Mode  string
	// Note tells the doctor what is missing from the review, when something is.
	Note string
	// Dropped counts the model's findings the guards threw out.
	Dropped int
}

// CardHash identifies a card as stored. A review with another hash than the
// card has now is out of date.
func CardHash(card []byte) string {
	sum := sha256.Sum256(card)
	return hex.EncodeToString(sum[:])
}

// Marshal is the stored form of a review's items.
func (o Output) Marshal() (json.RawMessage, error) {
	items := o.Items
	if items == nil {
		items = []Item{}
	}
	return json.Marshal(Result{Items: items})
}

// number gives the items their IDs in the order they stand in.
func number(items []Item) []Item {
	for i := range items {
		items[i].ID = "r" + strconv.Itoa(i+1)
		if items[i].Sources == nil {
			items[i].Sources = []int{}
		}
	}
	return items
}
