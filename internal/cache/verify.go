package cache

import (
	"regexp"
	"slices"
	"strconv"
	"strings"

	"tomato/internal/embed"
)

// Embeddings score "capital of France" and "capital of Germany", or "is it
// vegetarian" and "is it not vegetarian", as near-identical. These checks catch
// the differences that change the answer.

var tokenRe = regexp.MustCompile(`[\p{L}\p{M}\p{N}_]+(?:['’.\-][\p{L}\p{M}\p{N}_]+)*`)

var stop = set(`a an the is are am was were be been being do does did can could would will shall should may might must have has had
to of for in on at by with from about as and or so me my i you your we our us it its this that these those there here
please pls kindly tell give get want need know let just some any also then than hey hi hello thanks thank
how what which who whom whose when where why
ka ki ke ko se mein hai hain kya aur ya mujhe mera meri aap please batao bataiye
का की के को से में है हैं क्या और या मुझे मेरा मेरी आप कृपया बताओ बताइए
s t m re ll ve d`)

var negations = set(`not no never without cannot cant won't wont don't dont doesn't doesnt isn't isnt aren't arent wasn't didn't didnt can't shouldn't
except excluding exclude nor none neither nahi nahin mat bina नहीं मत बिना`)

var questions = set(`who when where why how which whose kaun kab kahan kyun kaise कौन कब कहाँ कहां क्यों कैसे`)

// opposites flip the meaning while barely moving the embedding.
var opposites = [][2]string{
	{"before", "after"}, {"above", "below"}, {"minimum", "maximum"}, {"min", "max"}, {"increase", "decrease"}, {"enable", "disable"},
	{"add", "remove"}, {"start", "stop"}, {"open", "close"}, {"opening", "closing"}, {"buy", "sell"}, {"send", "receive"}, {"veg", "nonveg"},
	{"vegetarian", "non-vegetarian"}, {"cheapest", "costliest"}, {"cheapest", "expensive"}, {"best", "worst"}, {"first", "last"},
	{"highest", "lowest"}, {"more", "less"}, {"hot", "cold"}, {"early", "late"}, {"accept", "reject"}, {"approve", "deny"},
	{"allow", "block"}, {"can", "cannot"}, {"lunch", "dinner"}, {"today", "tomorrow"}, {"today", "yesterday"},
}

// exact holds words from closed sets. Embeddings place them very close to each
// other, yet swapping one always changes the answer, so they must match.
var exact = set(`monday tuesday wednesday thursday friday saturday sunday weekday weekend
january february march april june july august september october november december
today tomorrow yesterday tonight morning afternoon evening night breakfast lunch dinner
hindi english tamil telugu kannada malayalam marathi bengali gujarati punjabi urdu
km mile miles kg gram grams litre liter ml rupee rupees dollar dollars inr usd celsius fahrenheit
small medium large half full delivery pickup veg nonveg jain vegan online cash card upi`)

// directional words make word order matter: "km to miles" is not "miles to km".
var directional = set(`to from into than vs versus before after`)

func set(s string) map[string]bool {
	m := map[string]bool{}
	for _, w := range strings.Fields(s) {
		m[w] = true
	}
	return m
}

type shape struct {
	content, negs, quest, nums []string
	words                      map[string]bool
	closed, order              []string
	directed                   bool
}

func stem(w string) string {
	for _, suf := range []string{"ing", "ies", "es", "ed", "s"} {
		if len(w) > len(suf)+2 && strings.HasSuffix(w, suf) {
			w = strings.TrimSuffix(w, suf)
			if suf == "ies" {
				w += "y"
			}
			break
		}
	}
	return strings.TrimSuffix(w, "e")
}

func analyse(s string) shape {
	sh := shape{words: map[string]bool{}}
	for _, w := range tokenRe.FindAllString(strings.ToLower(s), -1) {
		w = strings.ReplaceAll(w, "’", "'")
		sh.words[w] = true
		if exact[w] {
			sh.closed = append(sh.closed, w)
		}
		sh.directed = sh.directed || directional[w]
		switch {
		case negations[w] || strings.HasSuffix(w, "n't"):
			sh.negs = append(sh.negs, "not")
		case strings.ContainsAny(w, "0123456789०१२३४५६७८९_"):
			sh.nums = append(sh.nums, w)
		}
		if questions[w] {
			sh.quest = append(sh.quest, w)
		}
		if !stop[w] && !negations[w] && !directional[w] {
			sh.order = append(sh.order, stem(w))
			if st := stem(w); !slices.Contains(sh.content, st) {
				sh.content = append(sh.content, st)
			}
		}
	}
	slices.Sort(sh.closed)
	slices.Sort(sh.nums)
	slices.Sort(sh.quest)
	return sh
}

// Disagree returns why two similar questions must not share an answer, or "".
func (c *Cache) Disagree(a, b string) string {
	x, y := analyse(a), analyse(b)
	if !slices.Equal(x.nums, y.nums) {
		return "different numbers or identifiers"
	}
	if !slices.Equal(slices.Compact(x.closed), slices.Compact(y.closed)) {
		return "different day, unit, language or option"
	}
	if x.directed && y.directed && !slices.Equal(x.order, y.order) && len(minus(x.order, y.order)) == 0 && len(minus(y.order, x.order)) == 0 {
		return "same words in a different direction"
	}
	if (len(x.negs) > 0) != (len(y.negs) > 0) {
		return "one is negated"
	}
	if len(x.quest) > 0 && len(y.quest) > 0 && !slices.Equal(x.quest, y.quest) {
		return "different question words"
	}
	for _, o := range opposites {
		if x.words[o[0]] && !x.words[o[1]] && y.words[o[1]] && !y.words[o[0]] || x.words[o[1]] && !x.words[o[0]] && y.words[o[0]] && !y.words[o[1]] {
			return "opposite terms: " + o[0] + "/" + o[1]
		}
	}
	onlyA, onlyB := minus(x.content, y.content), minus(y.content, x.content)
	if len(onlyA) == 0 || len(onlyB) == 0 {
		return "" // one only adds detail to the other; the threshold covers that
	}
	// Both sides have their own words. Each one needs a synonym on the other
	// side, otherwise it is a substitution (France/Germany, cancel/track).
	for _, pair := range [2][2][]string{{onlyA, onlyB}, {onlyB, onlyA}} {
		for _, w := range pair[0] {
			if !c.hasSynonym(w, pair[1]) {
				return "different subject: " + strconv.Quote(w)
			}
		}
	}
	return ""
}

const synonym = 0.75

func (c *Cache) hasSynonym(w string, others []string) bool {
	if c.Embed == nil {
		return false
	}
	v, err := c.Embed.EmbedMemo(w)
	if err != nil {
		return false
	}
	for _, o := range others {
		if ov, err := c.Embed.EmbedMemo(o); err == nil && embed.Cosine(v, ov) >= synonym {
			return true
		}
	}
	return false
}

func minus(a, b []string) []string {
	var out []string
	for _, w := range a {
		if !slices.Contains(b, w) {
			out = append(out, w)
		}
	}
	return out
}

func ftoa(f float64) string { return strconv.FormatFloat(f, 'f', 0, 64) }
