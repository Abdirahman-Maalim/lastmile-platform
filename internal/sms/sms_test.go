package sms

import "testing"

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
