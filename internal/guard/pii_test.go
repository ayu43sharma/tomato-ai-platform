package guard

import (
	"strings"
	"testing"
)

func TestRedact(t *testing.T) {
	for in, want := range map[string]string{
		"call me on 9876543210 please":   "call me on [PHONE_1] please",
		"call +91 98765 43210":           "call [PHONE_1]",
		"+91-9876543210 or 09876543210":  "[PHONE_1] or [PHONE_1]",
		"98765-43210, 8765432109":        "[PHONE_1], [PHONE_2]",
		"(phone:9876543210)":             "(phone:[PHONE_1])",
		"US +1 (415) 555-2671":           "US [PHONE_1]",
		"mail riya.s+x@tomato.co.in now": "mail [EMAIL_1] now",
		"pay riya@okaxis":                "pay [UPI_1]",
		"aadhaar 1234 5678 9012":         "aadhaar [AADHAAR_1]",
		"aadhaar 234567890123":           "aadhaar [AADHAAR_1]",
		"aadhaar 9876-5432-1098":         "aadhaar [AADHAAR_1]",
		"PAN ABCDE1234F, pan abcde1234f": "PAN [PAN_1], pan [PAN_1]",
		"card 4111 1111 1111 1111":       "card [CARD_1]",
		"मेरा नंबर ९८७६५४३२१० है":                 "मेरा नंबर [PHONE_1] है",
		"आधार १२३४ ५६७८ ९०१२":                     "आधार [AADHAAR_1]",
		"मेरा नाम राहुल शर्मा है और खाना ठंडा था": "मेरा नाम [NAME_1] है और खाना ठंडा था",
		"mera naam Rahul Sharma hai": "mera naam [NAME_1] hai",
		"नौ आठ सात छह पांच चार तीन दो एक शून्य":          "[PHONE_1]",
		"nau aath saat chhe paanch char teen do ek zero": "[PHONE_1]",
	} {
		if got := Scrub(in); got != want {
			t.Errorf("%q\n got %q\nwant %q", in, got, want)
		}
	}
}

func TestLeavesOrdinaryTextAlone(t *testing.T) {
	for _, s := range []string{
		"order TMT-10234 for ₹450 at 19:30 on 2026-12-24", "order id 1234567890123456", "ref 2026122417301234",
		"the year 2026, 40 teams, 5 providers", "ORD9876543210", "ticket #10023", "price 1,20,000 INR", "ek do teen",
		"mera order kahan hai", "50 streams at 12.5 ms", "v1.2.3 build 20261224",
	} {
		if got := Scrub(s); got != s {
			t.Errorf("%q became %q", s, got)
		}
	}
}

func TestStreamRestore(t *testing.T) {
	r := NewRedactor()
	r.Redact("9876543210 and a@b.co")
	for size := 1; size < 9; size++ {
		sr := StreamRestorer{R: r}
		in, out := "Call [PHONE_1] or [EMAIL_1] [not one] ok [", ""
		for i := 0; i < len(in); i += size {
			out += sr.Push(in[i:min(len(in), i+size)])
		}
		out += sr.Flush()
		if want := "Call 9876543210 or a@b.co [not one] ok ["; out != want {
			t.Fatalf("size %d: %q", size, out)
		}
	}
}

func TestSameValueSameToken(t *testing.T) {
	r := NewRedactor()
	if a, b := r.Redact("9876543210"), r.Redact("+91 98765 43210"); a != b || strings.Contains(a, "98765") {
		t.Fatal(a, b)
	}
}
