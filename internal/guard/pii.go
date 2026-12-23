// Package guard holds the guardrails: PII redaction, blocked topics and
// JSON-schema validation.
package guard

import (
	"fmt"
	"regexp"
	"strings"
	"unicode/utf8"
)

// Redactor replaces PII with numbered placeholders such as [PHONE_1]. The same
// value always gets the same placeholder within a request, so the model can
// still tell two phone numbers apart.
type Redactor struct {
	byValue map[string]string
	byToken map[string]string
	Counts  map[string]int
}

func NewRedactor() *Redactor {
	return &Redactor{byValue: map[string]string{}, byToken: map[string]string{}, Counts: map[string]int{}}
}

func (r *Redactor) Found() bool { return len(r.byToken) > 0 }

type rule struct {
	kind string
	re   *regexp.Regexp
	ok   func(match string) bool
	// group is the submatch that holds the value; 0 is the whole match.
	group int
}

const (
	// d matches ASCII and Devanagari digits, sep the separators people type.
	d   = `[0-9०-९]`
	sep = `[\s.\-‐-–]{0,2}`
)

var hindiDigit = `(?:शून्य|ज़ीरो|जीरो|एक|दो|तीन|चार|पांच|पाँच|छह|छः|छ|सात|आठ|नौ)`
var romanDigit = `(?:shunya|zero|ek|do|teen|char|chaar|paanch|panch|chhe|chah|che|saat|aath|nau)`

// Order matters: the most specific pattern runs first, so that an Aadhaar
// number is not half-eaten by the phone rule.
var rules = []rule{
	{kind: "EMAIL", re: regexp.MustCompile(`(?i)[a-z0-9._%+\-]+@[a-z0-9\-]+(?:\.[a-z0-9\-]+)*\.[a-z]{2,}`)},
	{kind: "UPI", re: regexp.MustCompile(`(?i)\b[a-z0-9._\-]{2,}@(?:ok(?:axis|hdfcbank|icici|sbi)|ybl|ibl|axl|paytm|upi|apl|pt(?:yes|axis|hdfc|sbi)|[a-z]{2,}bank)\b`)},
	{kind: "PAN", re: regexp.MustCompile(`(?i)\b[a-z]{5}[ \-]?[0-9]{4}[ \-]?[a-z]\b`)},
	{kind: "CARD", re: regexp.MustCompile(`(?:` + d + `[ \-]?){12,18}` + d), ok: luhn},
	{kind: "AADHAAR", re: regexp.MustCompile(d + `{4}` + sep + d + `{4}` + sep + d + `{4}`), ok: exactDigits(12)},
	{kind: "PHONE", re: regexp.MustCompile(`(?:\+|\b00)[0-9०-९](?:[\s.\-()]{0,2}[0-9०-९]){7,13}`)},
	{kind: "PHONE", re: regexp.MustCompile(`(?:(?:91|९१|0|०)` + sep + `)?[6-9६-९](?:` + sep + d + `){9}`), ok: phoneDigits},
	{kind: "PHONE", re: regexp.MustCompile(`(?:` + hindiDigit + `[\s,\-]+){9,}` + hindiDigit)},
	{kind: "PHONE", re: regexp.MustCompile(`(?i)\b(?:` + romanDigit + `[\s,\-]+){9,}` + romanDigit + `\b`)},
	// Hindi and Hinglish self-introductions: "मेरा नाम राहुल शर्मा है".
	{kind: "NAME", group: 1, re: regexp.MustCompile(`(?:मेरा|मेरी|उसका|उनका|ग्राहक का)\s+(?:पूरा\s+)?नाम\s+([\p{Devanagari}A-Za-z.]+(?:\s+[\p{Devanagari}A-Za-z.]+){0,2}?)\s*(?:है|हैं|हूँ|हूं|[।,.\n]|$)`)},
	{kind: "NAME", group: 1, re: regexp.MustCompile(`(?i)\b(?:mera|meri|uska|unka)\s+(?:pura\s+|poora\s+)?(?:naam|nam)\s+([a-z]+(?:\s+[a-z]+){0,2}?)\s*(?:\bhai\b|\bhain\b|[,.\n]|$)`)},
	{kind: "ADDRESS", group: 1, re: regexp.MustCompile(`(?:मेरा|मेरे घर का|घर का)\s+पता\s+(?:है\s*[:\-]?\s*)?([^।\n]{6,120}?)\s*(?:है|[।\n]|$)`)},
}

// Redact returns text with every PII match replaced.
func (r *Redactor) Redact(text string) string {
	if text == "" {
		return text
	}
	for _, ru := range rules {
		text = r.apply(ru, text)
	}
	return text
}

func (r *Redactor) apply(ru rule, text string) string {
	locs := ru.re.FindAllStringSubmatchIndex(text, -1)
	if locs == nil {
		return text
	}
	var b strings.Builder
	last := 0
	for _, l := range locs {
		s, e := l[2*ru.group], l[2*ru.group+1]
		if s < last {
			continue
		}
		m := text[s:e]
		if ru.ok != nil && (touchesDigit(text, s, e) || !ru.ok(m)) {
			continue
		}
		b.WriteString(text[last:s])
		b.WriteString(r.token(ru.kind, m))
		last = e
	}
	b.WriteString(text[last:])
	return b.String()
}

// touchesDigit rejects matches cut out of a longer number, such as a 16-digit
// order id. Go's regexp has no lookaround, so it is checked here.
func touchesDigit(text string, s, e int) bool {
	p, _ := utf8.DecodeLastRuneInString(text[:s])
	n, _ := utf8.DecodeRuneInString(text[e:])
	return isDigit(p) || isDigit(n) || p == '_' || isASCIILetter(p)
}

func isDigit(r rune) bool       { return r >= '0' && r <= '9' || r >= '०' && r <= '९' }
func isASCIILetter(r rune) bool { return r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' }

func (r *Redactor) token(kind, value string) string {
	key := kind + ":" + normalise(value)
	if t, ok := r.byValue[key]; ok {
		return t
	}
	r.Counts[kind]++
	t := fmt.Sprintf("[%s_%d]", kind, r.Counts[kind])
	r.byValue[key], r.byToken[t] = t, value
	return t
}

func normalise(s string) string {
	if n := digits(s); len(n) >= 8 {
		if len(n) > 10 && !strings.Contains(s, "@") && len(n) <= 13 && len(n) != 12 || strings.HasPrefix(n, "91") && len(n) == 12 {
			return n[len(n)-10:]
		}
		return n
	}
	return strings.ToLower(s)
}

func digits(s string) string {
	var b strings.Builder
	for _, r := range s {
		switch {
		case r >= '0' && r <= '9':
			b.WriteRune(r)
		case r >= '०' && r <= '९':
			b.WriteRune('0' + r - '०')
		}
	}
	return b.String()
}

func exactDigits(n int) func(string) bool {
	return func(s string) bool { return len(digits(s)) == n }
}

func phoneDigits(s string) bool { n := len(digits(s)); return n >= 10 && n <= 12 }

func luhn(s string) bool {
	n := digits(s)
	if len(n) < 13 {
		return false
	}
	sum := 0
	for i := range len(n) {
		v := int(n[len(n)-1-i] - '0')
		if i%2 == 1 {
			if v *= 2; v > 9 {
				v -= 9
			}
		}
		sum += v
	}
	return sum%10 == 0
}

// Restore puts the original values back. It is only used for teams that opted
// in, and only on what goes back to the caller, never on logs.
func (r *Redactor) Restore(s string) string {
	if len(r.byToken) == 0 || !strings.Contains(s, "[") {
		return s
	}
	for t, v := range r.byToken {
		s = strings.ReplaceAll(s, t, v)
	}
	return s
}

// StreamRestorer restores placeholders that may be split across chunks by
// holding back text from a '[' until it is clearly not a placeholder.
type StreamRestorer struct {
	R    *Redactor
	hold string
}

const maxToken = 14 // len("[AADHAAR_999]") + 1

func (s *StreamRestorer) Push(chunk string) string {
	if s.R == nil || !s.R.Found() {
		return chunk
	}
	buf := s.hold + chunk
	s.hold = ""
	if i := strings.LastIndexByte(buf, '['); i >= 0 && !strings.Contains(buf[i:], "]") && len(buf)-i < maxToken {
		s.hold = buf[i:]
		buf = buf[:i]
	}
	return s.R.Restore(buf)
}

func (s *StreamRestorer) Flush() string {
	h := s.hold
	s.hold = ""
	return h
}

// Scrub is one-shot redaction for logs and trace previews.
func Scrub(s string) string { return NewRedactor().Redact(s) }
