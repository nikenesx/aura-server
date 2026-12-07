package review

import "encoding/json"

// responseSchema is what vLLM constrains the reply to. vLLM writes properties
// in the order the schema lists them, which a Go map would not keep, so it is
// spelled out. In each item the text comes first and the sources after it:
// write first, then cite. The model cannot rate anything critical: only the
// guards and the rules, which can check, may.
//
// maxItems on sources stops a known failure of the card prompt: citing by
// counting until the token budget ran out.
var responseSchema = json.RawMessage(`{
  "type": "object",
  "properties": {
    "missed_questions": {
      "type": "array", "maxItems": 8,
      "items": {
        "type": "object",
        "properties": {
          "title": {"type": "string"},
          "detail": {"type": "string"},
          "severity": {"type": "string", "enum": ["info", "warning"]},
          "sources": {"type": "array", "items": {"type": "integer"}, "maxItems": 12}
        },
        "required": ["title", "detail", "severity", "sources"],
        "additionalProperties": false
      }
    },
    "prescription_issues": {
      "type": "array", "maxItems": 6,
      "items": {
        "type": "object",
        "properties": {
          "title": {"type": "string"},
          "detail": {"type": "string"},
          "severity": {"type": "string", "enum": ["info", "warning"]},
          "sources": {"type": "array", "items": {"type": "integer"}, "maxItems": 12}
        },
        "required": ["title", "detail", "severity", "sources"],
        "additionalProperties": false
      }
    },
    "differential": {
      "type": "array", "maxItems": 5,
      "items": {
        "type": "object",
        "properties": {
          "title": {"type": "string"},
          "detail": {"type": "string"},
          "next_steps": {"type": "array", "items": {"type": "string"}, "maxItems": 4},
          "sources": {"type": "array", "items": {"type": "integer"}, "maxItems": 12}
        },
        "required": ["title", "detail", "next_steps", "sources"],
        "additionalProperties": false
      }
    }
  },
  "required": ["missed_questions", "prescription_issues", "differential"],
  "additionalProperties": false
}`)

// reply is the model's answer.
type reply struct {
	MissedQuestions    []finding `json:"missed_questions"`
	PrescriptionIssues []finding `json:"prescription_issues"`
	Differential       []finding `json:"differential"`
}

type finding struct {
	Title     string   `json:"title"`
	Detail    string   `json:"detail"`
	Severity  string   `json:"severity"`
	NextSteps []string `json:"next_steps"`
	Sources   []int    `json:"sources"`
}
