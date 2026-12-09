package review

import "encoding/json"

// responseSchema is what vLLM constrains the reply to. vLLM writes properties
// in the order the schema lists them, which a Go map would not keep, so it is
// spelled out. The model gets no room for medical opinion: a missed question
// is a topic from a fixed list, and a prescription finding is a quotation of
// what was said beside what was written. Diagnoses are not asked for: a small
// model's hypotheses were more often noise than help.
//
// maxItems on sources stops a known failure of the card prompt: citing by
// counting until the token budget ran out.
var responseSchema = json.RawMessage(`{
  "type": "object",
  "properties": {
    "missed_topics": {
      "type": "array", "maxItems": 3,
      "items": {
        "type": "object",
        "properties": {
          "topic": {"type": "string", "enum": ` + topicEnum() + `},
          "why": {"type": "string"}
        },
        "required": ["topic", "why"],
        "additionalProperties": false
      }
    },
    "prescription_issues": {
      "type": "array", "maxItems": 6,
      "items": {
        "type": "object",
        "properties": {
          "said": {"type": "string"},
          "written": {"type": "string"},
          "title": {"type": "string"},
          "sources": {"type": "array", "items": {"type": "integer"}, "maxItems": 12}
        },
        "required": ["said", "written", "title", "sources"],
        "additionalProperties": false
      }
    }
  },
  "required": ["missed_topics", "prescription_issues"],
  "additionalProperties": false
}`)

// reply is the model's answer.
type reply struct {
	MissedTopics       []missedTopic `json:"missed_topics"`
	PrescriptionIssues []finding     `json:"prescription_issues"`
}

// missedTopic is a subject from the fixed list (topics.go) that the model
// thinks matters for this complaint; the code checks it was not discussed and
// writes the words the doctor sees.
type missedTopic struct {
	Topic string `json:"topic"`
	Why   string `json:"why"`
}

// finding is a prescription where what was said and what the card says differ.
type finding struct {
	Said    string `json:"said"`
	Written string `json:"written"`
	Title   string `json:"title"`
	Sources []int  `json:"sources"`
}
