package sms

import (
	"strings"
	"testing"
	"unicode/utf8"
)

func TestNormalizeKenyanMSISDN(t *testing.T) {
	good := map[string]string{
		"0712345678":       "+254712345678",
		"0110 123 456":     "+254110123456",
		"254712345678":     "+254712345678",
		"+254 712-345-678": "+254712345678",
		"712345678":        "+254712345678",
	}
	for in, want := range good {
		got, err := NormalizeKenyanMSISDN(in)
		if err != nil || got != want {
			t.Errorf("%q: got %q, %v; want %q", in, got, err, want)
		}
	}
	for _, in := range []string{"", "0212345678", "+1 555 0100", "07123456789", "07x2345678", "2+54712345678"} {
		if _, err := NormalizeKenyanMSISDN(in); err == nil {
			t.Errorf("%q should be rejected", in)
		}
	}
}

func TestNormalizeSender(t *testing.T) {
	cases := map[string]string{
		" mpesa ":      "MPESA",
		"Bank OTP":     "BANKOTP",
		"0722000000":   "+254722000000",
		"+44 7700 900": "447700900",
		"22141":        "22141",
	}
	for in, want := range cases {
		if got := NormalizeSender(in); got != want {
			t.Errorf("%q: got %q, want %q", in, got, want)
		}
	}
	if !SenderMatches("mpesa", "MPESA") || SenderMatches("BANK", "MPESA") || !SenderMatches("", "ANY") {
		t.Fatal("SenderMatches wrong")
	}
}

func TestFindCode(t *testing.T) {
	def, _ := CompilePattern("")
	cases := map[string]string{
		"Your code is 482913. Do not share.": "482913",
		"1234 is your login code":            "1234",
		"Call 0712345678 for help":           "",
		"No code here":                       "",
	}
	for body, want := range cases {
		if got := FindCode(def, body); got != want {
			t.Errorf("%q: got %q, want %q", body, got, want)
		}
	}
	custom, err := CompilePattern(`code:\s*([A-Z0-9]{6})`)
	if err != nil {
		t.Fatal(err)
	}
	if got := FindCode(custom, "Your code: AB12CD"); got != "AB12CD" {
		t.Errorf("custom pattern: got %q", got)
	}
	if _, err := CompilePattern("("); err == nil {
		t.Error("invalid pattern accepted")
	}
}

func TestExpectedText(t *testing.T) {
	if CompileExpectedText("  ") != nil || !TextMatches(nil, "anything") {
		t.Fatal("an empty expected text must switch the check off")
	}
	re := CompileExpectedText("Your YourBank code is {code}. Do not share it.")
	match := []string{
		"Your YourBank code is 482913. Do not share it.",
		"Your YourBank code is 482 913. Do not share it.",
		"  Your YourBank code is  482913.\nDo not share it. ",
		"Your YourBank code is AB-12. Do not share it.",
	}
	for _, b := range match {
		if !TextMatches(re, b) {
			t.Errorf("%q should match", b)
		}
	}
	differ := []string{
		"Your YourBank code is 482913.",                                // cut short
		"Your YourBank code is 482913. Do not share it. Win KES 1000!", // text added
		"your yourbank code is 482913. do not share it.",               // case changed
		"Your code is 482913. Do not share it.",                        // word removed
		"Your YourBank code is 482 913 77. Do not share it.",           // more than two words in the code slot
		"Your YourBank code is . Do not share it.",                     // no code
	}
	for _, b := range differ {
		if TextMatches(re, b) {
			t.Errorf("%q should not match", b)
		}
	}
	// Characters with a meaning in regular expressions are taken literally.
	re = CompileExpectedText("Code (KE): {code} [valid 5 min] *")
	if !TextMatches(re, "Code (KE): 1234 [valid 5 min] *") || TextMatches(re, "Code KE: 1234 valid 5 min ") {
		t.Error("special characters must match literally")
	}
}

func TestLongSenderIsCutOnACharacter(t *testing.T) {
	if s := NormalizeSender(strings.Repeat("A", 63) + "é"); !utf8.ValidString(s) || s != strings.Repeat("A", 63) {
		t.Fatalf("got %q", s)
	}
}
