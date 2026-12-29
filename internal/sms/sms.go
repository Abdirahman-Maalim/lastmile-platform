// Package sms holds the pure text rules for SMS: phone number and sender
// normalisation, and finding a one-time code in a message body.
package sms

import (
	"errors"
	"regexp"
	"strings"
	"unicode"
)

// ErrBadNumber is returned for numbers that are not valid Kenyan mobiles.
var ErrBadNumber = errors.New("not a valid Kenyan mobile number")

// NormalizeKenyanMSISDN turns 07XXXXXXXX, 01XXXXXXXX, 2547..., +2547... and
// the same with spaces or dashes into +2547XXXXXXXX / +2541XXXXXXXX.
func NormalizeKenyanMSISDN(raw string) (string, error) {
	var digits strings.Builder
	for i, r := range strings.TrimSpace(raw) {
		switch {
		case r >= '0' && r <= '9':
			digits.WriteRune(r)
		case r == '+' && i == 0:
		case r == ' ' || r == '-' || r == '(' || r == ')':
		default:
			return "", ErrBadNumber
		}
	}
	d := digits.String()
	switch {
	case len(d) == 10 && d[0] == '0':
		d = "254" + d[1:]
	case len(d) == 9 && (d[0] == '7' || d[0] == '1'):
		d = "254" + d
	}
	if len(d) != 12 || !strings.HasPrefix(d, "254") || (d[3] != '7' && d[3] != '1') {
		return "", ErrBadNumber
	}
	return "+" + d, nil
}

// NormalizeSender makes sender IDs comparable. Alphanumeric sender IDs
// ("MPESA", "Bank-OTP") are upper-cased with spaces removed; numeric senders
// are reduced to digits, with Kenyan numbers put into +254 form.
func NormalizeSender(raw string) string {
	s := strings.TrimSpace(raw)
	if s == "" {
		return ""
	}
	numeric := true
	for _, r := range s {
		if !unicode.IsDigit(r) && r != '+' && r != ' ' && r != '-' {
			numeric = false
			break
		}
	}
	if numeric {
		if n, err := NormalizeKenyanMSISDN(s); err == nil {
			return n
		}
		return strings.Map(func(r rune) rune {
			if unicode.IsDigit(r) {
				return r
			}
			return -1
		}, s)
	}
	s = strings.Map(func(r rune) rune {
		if unicode.IsSpace(r) {
			return -1
		}
		return unicode.ToUpper(r)
	}, s)
	if len(s) > 64 {
		s = strings.ToValidUTF8(s[:64], "") // never half a character
	}
	return s
}

// MaxPatternLength caps client-supplied patterns. Go's regexp engine runs in
// linear time, so patterns cannot cause catastrophic backtracking, but they
// are still kept short.
const MaxPatternLength = 200

// defaultCode finds a 4 to 8 digit code standing on its own.
var defaultCode = regexp.MustCompile(`(?:^|\D)(\d{4,8})(?:\D|$)`)

// CompilePattern compiles a client's code pattern. An empty pattern means
// "any 4 to 8 digit code". A pattern with a capture group uses the first
// group as the code.
func CompilePattern(p string) (*regexp.Regexp, error) {
	if p == "" {
		return defaultCode, nil
	}
	if len(p) > MaxPatternLength {
		return nil, errors.New("pattern too long")
	}
	return regexp.Compile(p)
}

// FindCode returns the code in body, or "" when there is none.
func FindCode(re *regexp.Regexp, body string) string {
	m := re.FindStringSubmatch(body)
	switch {
	case m == nil:
		return ""
	case len(m) > 1:
		return m[1]
	default:
		return m[0]
	}
}

// SenderMatches reports whether a normalised sender matches a plan's sender
// pattern. The pattern is compared after the same normalisation; an empty
// pattern matches any sender.
func SenderMatches(pattern, sender string) bool {
	if pattern == "" {
		return true
	}
	return NormalizeSender(pattern) == sender
}

// CodePlaceholder marks where the one-time code goes in a plan's expected text.
const CodePlaceholder = "{code}"

// MaxExpectedTextLength is the longest expected text a plan may give.
const MaxExpectedTextLength = 500

// CompileExpectedText turns a plan's expected text into a matcher for the
// whole message. {code} stands for the code: one word, or two words split by
// a single space (as in "482 913"). Runs of whitespace count as one space
// and leading or trailing whitespace is ignored, on both sides; everything
// else must match exactly, letter case included. An empty text returns nil:
// the check is off.
func CompileExpectedText(text string) *regexp.Regexp {
	text = collapseSpace(text)
	if text == "" {
		return nil
	}
	parts := strings.Split(text, CodePlaceholder)
	for i, p := range parts {
		parts[i] = regexp.QuoteMeta(p)
	}
	return regexp.MustCompile(`^` + strings.Join(parts, `\S+(?: \S+)?`) + `$`)
}

// TextMatches reports whether a message body matches a compiled expected
// text. A nil matcher matches anything.
func TextMatches(re *regexp.Regexp, body string) bool {
	return re == nil || re.MatchString(collapseSpace(body))
}

func collapseSpace(s string) string {
	return strings.Join(strings.Fields(s), " ")
}
