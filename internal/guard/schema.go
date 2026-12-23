package guard

import (
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"github.com/santhosh-tekuri/jsonschema/v6"
)

// Schema validates model output against the caller's response_format.
type Schema struct {
	s   *jsonschema.Schema
	Raw json.RawMessage
}

// FromRequest returns nil when the request does not ask for JSON.
func FromRequest(rf any) (*Schema, error) {
	m, ok := rf.(map[string]any)
	if !ok {
		return nil, nil
	}
	switch m["type"] {
	case "json_object":
		return &Schema{}, nil
	case "json_schema":
		js, _ := m["json_schema"].(map[string]any)
		sch, ok := js["schema"]
		if !ok {
			return nil, errors.New("response_format.json_schema.schema is required")
		}
		c := jsonschema.NewCompiler()
		c.UseLoader(noLoad{}) // never fetch remote $refs
		if err := c.AddResource("mem://schema.json", sch); err != nil {
			return nil, err
		}
		s, err := c.Compile("mem://schema.json")
		if err != nil {
			return nil, err
		}
		raw, _ := json.Marshal(sch)
		return &Schema{s: s, Raw: raw}, nil
	}
	return nil, nil
}

type noLoad struct{}

func (noLoad) Load(url string) (any, error) { return nil, errors.New("remote schemas are not allowed") }

// Validate returns the cleaned JSON text, or an error that is written so it can
// be sent back to the model as repair instructions.
func (s *Schema) Validate(text string) (string, error) {
	clean := StripFence(text)
	v, err := jsonschema.UnmarshalJSON(strings.NewReader(clean))
	if err != nil {
		return "", fmt.Errorf("not valid JSON: %w", err)
	}
	if s.s == nil {
		if _, ok := v.(map[string]any); !ok {
			return "", errors.New("must be a JSON object")
		}
		return clean, nil
	}
	if err := s.s.Validate(v); err != nil {
		var ve *jsonschema.ValidationError
		if errors.As(err, &ve) {
			var out []string
			flatten(ve.BasicOutput(), &out)
			if len(out) > 0 {
				return "", errors.New(strings.Join(out, "; "))
			}
		}
		return "", err
	}
	return clean, nil
}

func flatten(o *jsonschema.OutputUnit, out *[]string) {
	if o.Error != nil && len(o.Errors) == 0 && len(*out) < 8 {
		loc := o.InstanceLocation
		if loc == "" {
			loc = "(root)"
		}
		*out = append(*out, fmt.Sprintf("at %s: %s", loc, o.Error))
	}
	for i := range o.Errors {
		flatten(&o.Errors[i], out)
	}
}

// StripFence unwraps ```json fences, the most common reason valid JSON fails to
// parse.
func StripFence(s string) string {
	s = strings.TrimSpace(s)
	if strings.HasPrefix(s, "```") {
		if i := strings.IndexByte(s, '\n'); i >= 0 {
			s = strings.TrimSuffix(strings.TrimSpace(s[i+1:]), "```")
		}
	}
	return strings.TrimSpace(s)
}
