package card

import "encoding/json"

// SummaryFields pulls the plain field values out of a stored card by key. The
// store keeps pet_name, species, owner_name and diagnosis in their own columns
// so the history list never has to parse a card.
func SummaryFields(raw json.RawMessage) map[string]string {
	var c struct {
		Sections []struct {
			Fields []struct {
				Key   string  `json:"key"`
				Value *string `json:"value"`
			} `json:"fields"`
		} `json:"sections"`
	}
	out := map[string]string{}
	if json.Unmarshal(raw, &c) != nil {
		return out
	}
	for _, s := range c.Sections {
		for _, f := range s.Fields {
			if f.Value != nil {
				out[f.Key] = *f.Value
			}
		}
	}
	// What the doctor wrote in the laid-out texts wins over the draft's fields.
	if full, err := Decode(raw); err == nil {
		for _, s := range full.Effective().Sections {
			for _, f := range s.Fields {
				if f.List {
					continue
				}
				delete(out, f.Key)
				if f.Value != nil {
					out[f.Key] = *f.Value
				}
			}
		}
	}
	return out
}
