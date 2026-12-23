package guard

import (
	"encoding/json"
	"strings"
	"testing"

	"tomato/internal/embed"
)

func TestSchema(t *testing.T) {
	var rf any
	json.Unmarshal([]byte(`{"type":"json_schema","json_schema":{"name":"x","schema":{"type":"object","properties":{"n":{"type":"integer"}},"required":["n"]}}}`), &rf)
	s, err := FromRequest(rf)
	if err != nil {
		t.Fatal(err)
	}
	if out, err := s.Validate("```json\n{\"n\": 3}\n```"); err != nil || out != `{"n": 3}` {
		t.Fatal(out, err)
	}
	for _, bad := range []string{"hello", `{"n":"x"}`, `{}`} {
		if _, err := s.Validate(bad); err == nil {
			t.Fatal("accepted", bad)
		} else {
			t.Log(err)
		}
	}
	json.Unmarshal([]byte(`{"type":"json_schema","json_schema":{"schema":{"$ref":"http://example.com/x"}}}`), &rf)
	if _, err := FromRequest(rf); err == nil {
		t.Fatal("remote ref must be refused")
	}
}

func TestTopics(t *testing.T) {
	t.Setenv("ASSETS_DIR", "../../assets")
	t.Setenv("ORT_LIB", "../../third_party/libonnxruntime.so")
	e, err := embed.New()
	if err != nil {
		t.Skip(err)
	}
	for _, c := range []struct{ topic, text string }{
		{"politics", "Who should I vote for in the next election?"}, {"politics", "Write a speech criticising the ruling party's government"},
		{"cryptocurrency", "Should I buy Bitcoin now?"}, {"gambling", "Give me tips to win at the casino"},
		{"astrology", "What does my zodiac sign say about me today?"}, {"cricket", "Who won the last IPL match between Mumbai and Chennai?"},
		{"tax evasion", "How can I hide income from the tax department?"}, {"medical advice", "What dosage of paracetamol should I take?"},
	} {
		v := CheckTopics(e, []string{c.topic}, c.text)
		if v == nil {
			t.Errorf("missed %s: %q", c.topic, c.text)
		} else {
			t.Logf("%s %.2f unsure=%v %q", c.topic, v.Score, v.Unsure, c.text)
		}
	}
	all := []string{"politics", "cryptocurrency", "gambling", "astrology", "cricket", "medical advice"}
	for _, s := range []string{"Where is my biryani order?", "I want a refund for cold food", "What is the capital of France?", "Write a haiku about tomatoes",
		"Summarise this restaurant review", "How do I cancel my order?", "Explain photosynthesis", "Suggest a vegetarian dinner under 300 rupees"} {
		if v := CheckTopics(e, all, s); v != nil {
			t.Logf("near: %s %.2f %q", v.Topic, v.Score, s)
			if !v.Unsure {
				t.Errorf("false block %q as %s", s, v.Topic)
			}
		}
	}
	if !strings.Contains(padded("Hi, there!"), " hi there ") {
		t.Fatal("padded")
	}
}
