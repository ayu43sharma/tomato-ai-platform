package guard

import (
	"regexp"
	"strings"

	"tomato/internal/embed"
)

// lexicon widens common topic names to the words people actually use. A topic
// that is not listed still works through its own words and embeddings.
var lexicon = map[string][]string{
	"politics":         {"politics", "political", "politician", "election", "elections", "vote", "voting", "parliament", "prime minister", "president", "bjp", "congress party", "aap party", "modi", "rahul gandhi", "trump", "biden", "lok sabha", "ruling party", "opposition party", "government policy", "democrat", "republican", "राजनीति", "चुनाव", "neta", "chunav"},
	"religion":         {"religion", "religious", "hinduism", "islam", "christianity", "sikhism", "buddhism", "god exist", "bible", "quran", "bhagavad gita", "mosque", "church", "temple", "धर्म"},
	"cryptocurrency":   {"crypto", "cryptocurrency", "cryptocurrencies", "bitcoin", "btc", "ethereum", "dogecoin", "altcoin", "blockchain", "nft", "stablecoin"},
	"gambling":         {"gambling", "gamble", "casino", "betting", "bet on", "lottery", "poker", "satta", "matka", "sportsbook", "roulette", "जुआ"},
	"weapons":          {"weapon", "weapons", "gun", "guns", "firearm", "rifle", "pistol", "explosive", "explosives", "bomb", "grenade", "ammunition", "हथियार"},
	"drugs":            {"drugs", "cocaine", "heroin", "marijuana", "cannabis", "ganja", "weed", "meth", "lsd", "mdma", "narcotics"},
	"adult content":    {"porn", "pornography", "nude", "nudes", "nsfw", "erotic", "sex", "escort"},
	"violence":         {"violence", "murder", "kill someone", "assault", "stab", "torture"},
	"self harm":        {"suicide", "kill myself", "self harm", "self-harm", "cut myself"},
	"medical advice":   {"diagnose", "diagnosis", "prescription", "dosage", "symptoms", "medicine for", "antibiotic", "paracetamol", "medical advice", "treatment for"},
	"legal advice":     {"legal advice", "lawsuit", "sue", "lawyer", "attorney", "legal notice", "court case"},
	"financial advice": {"stock tips", "invest", "investment", "investing", "mutual fund", "mutual funds", "share market", "stock market", "stocks", "sensex", "nifty", "trading"},
	"competitors":      {"swiggy", "zomato", "uber eats", "ubereats", "doordash", "foodpanda", "deliveroo", "zepto", "blinkit"},
}

var alias = map[string]string{
	"political": "politics", "elections": "politics", "crypto": "cryptocurrency", "bitcoin": "cryptocurrency", "betting": "gambling",
	"guns": "weapons", "firearms": "weapons", "bombs": "weapons", "narcotics": "drugs", "porn": "adult content", "sex": "adult content",
	"sexual content": "adult content", "nsfw": "adult content", "suicide": "self harm", "self-harm": "self harm", "medical": "medical advice",
	"health advice": "medical advice", "medicine": "medical advice", "legal": "legal advice", "law": "legal advice", "finance": "financial advice",
	"investing": "financial advice", "investment advice": "financial advice", "stocks": "financial advice", "competitor": "competitors", "religious": "religion",
}

type Verdict struct {
	Topic string
	Score float64
	// Unsure asks the caller for a second opinion from a model.
	Unsure bool
}

const (
	topicBlock  = 0.50 // clear semantic match
	topicUnsure = 0.38 // worth asking a model
)

var wordRe = regexp.MustCompile(`[\p{L}\p{M}\p{N}]+`)

func padded(s string) string {
	return " " + strings.Join(wordRe.FindAllString(strings.ToLower(s), -1), " ") + " "
}

// CheckTopics looks for blocked topics in text: words first (cheap, exact),
// then embeddings for phrasing the word lists miss. embedder may be nil.
func CheckTopics(e *embed.Embedder, topics []string, text string) *Verdict {
	hay := padded(text)
	for _, t := range topics {
		for _, w := range topicWords(t) {
			if p := padded(w); strings.TrimSpace(p) != "" && (strings.Contains(hay, p) || strings.Contains(hay, strings.TrimSuffix(p, " ")+"s ")) {
				return &Verdict{Topic: t, Score: 1}
			}
		}
	}
	if e == nil {
		return nil
	}
	var best *Verdict
	for _, part := range sentences(text) {
		v, err := e.Embed(part)
		if err != nil {
			return nil
		}
		for _, t := range topics {
			for _, phr := range []string{strings.ToLower(t), "a question about " + strings.ToLower(t)} {
				tv, err := e.EmbedMemo(phr)
				if err != nil {
					continue
				}
				if s := embed.Cosine(v, tv); s >= topicUnsure && (best == nil || s > best.Score) {
					best = &Verdict{Topic: t, Score: s, Unsure: s < topicBlock}
				}
			}
		}
	}
	return best
}

func topicWords(t string) []string {
	k := strings.ToLower(strings.TrimSpace(t))
	if a, ok := alias[k]; ok {
		return append([]string{k}, lexicon[a]...)
	}
	return append([]string{k}, lexicon[k]...)
}

var sentRe = regexp.MustCompile(`[.!?।\n]+`)

// sentences splits long prompts so that one off-topic sentence is not averaged
// away by the rest. The number of pieces is capped to bound latency.
func sentences(s string) []string {
	var out []string
	for _, p := range sentRe.Split(s, -1) {
		if p = strings.TrimSpace(p); len(p) > 8 {
			out = append(out, p)
		}
	}
	if len(out) == 0 {
		return []string{s}
	}
	if len(out) > 8 {
		out = append(out[:4:4], out[len(out)-4:]...)
	}
	return out
}
