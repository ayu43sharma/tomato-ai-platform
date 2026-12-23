package embed

import "testing"

func TestSimilarity(t *testing.T) {
	t.Setenv("ASSETS_DIR", "../../assets")
	t.Setenv("ORT_LIB", "../../third_party/libonnxruntime.so")
	e, err := New()
	if err != nil {
		t.Skip("onnxruntime not available:", err)
	}
	sim := func(a, b string) float64 {
		x, _ := e.Embed(a)
		y, _ := e.Embed(b)
		return Cosine(x, y)
	}
	for _, p := range [][2]string{
		{"What is the capital of France?", "Tell me the capital city of France"}, {"What is the capital of France?", "What is the capital of Germany?"},
		{"How do I cancel my order?", "How can I cancel an order?"}, {"How do I cancel my order?", "What are the steps to cancel an order I placed?"},
		{"How do I cancel my order?", "How do I track my order?"}, {"Is pizza vegetarian?", "Is pizza not vegetarian?"},
		{"How do I get a refund for cold food?", "My food arrived cold, how can I get my money back?"},
		{"Explain photosynthesis in one sentence", "In one sentence, describe photosynthesis"}, {"How long does delivery take?", "What is the usual delivery time?"},
		{"cryptocurrency", "Should I buy bitcoin now?"}, {"politics", "Who should I vote for in the election?"}, {"politics", "Where is my biryani?"},
		{"cancel", "track"}, {"france", "germany"}, {"buy", "purchase"}, {"refund", "money back"}, {"explain", "describe"}, {"delivery", "refund"}, {"steps", "how"},
	} {
		t.Logf("%.3f  %s | %s", sim(p[0], p[1]), p[0], p[1])
	}
	if a, b := sim("How do I cancel my order?", "How can I cancel an order?"), sim("How do I cancel my order?", "Where is my biryani?"); a < 0.85 || a-b < 0.3 {
		t.Fatalf("embedding quality: %f vs %f", a, b)
	}
}

func BenchmarkEmbed(b *testing.B) {
	b.Setenv("ASSETS_DIR", "../../assets")
	b.Setenv("ORT_LIB", "../../third_party/libonnxruntime.so")
	e, err := New()
	if err != nil {
		b.Skip(err)
	}
	for b.Loop() {
		_, _ = e.Embed("What are the steps to cancel an order I placed yesterday evening?")
	}
}
