package proxy

import (
	"encoding/json"
	"strings"
)

// prompt finds the text a backend will have to read, from a completion or chat
// request. It only steers routing: nothing is returned for bodies it does not
// understand, and the request is forwarded untouched either way.
func prompt(body []byte) []byte {
	var m struct {
		Prompt   any `json:"prompt"`
		Messages []struct {
			Role    string `json:"role"`
			Content any    `json:"content"`
		} `json:"messages"`
	}
	if len(body) == 0 || json.Unmarshal(body, &m) != nil {
		return nil
	}
	if p, ok := m.Prompt.(string); ok {
		return []byte(p)
	}
	var b strings.Builder
	for _, msg := range m.Messages {
		b.WriteString(msg.Role)
		b.WriteByte('\n')
		switch c := msg.Content.(type) {
		case string:
			b.WriteString(c)
		case []any: // content parts; only the text ones count
			for _, part := range c {
				if p, ok := part.(map[string]any); ok {
					if t, ok := p["text"].(string); ok {
						b.WriteString(t)
					}
				}
			}
		}
		b.WriteByte('\n')
	}
	return []byte(b.String())
}
