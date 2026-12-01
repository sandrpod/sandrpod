// Copyright 2026 SandrPod Contributors
// The AppleScript literal builder. No tests existed for this package before.

//go:build darwin

package notify

import "testing"

// A backslash has to be escaped before the quote: the sandbox supplies the
// path and the reason, and `\"` in the input used to end the AppleScript
// string, letting the rest run as code.
func TestQuoteAS_EscapesBackslashBeforeQuote(t *testing.T) {
	in := `a\" & (do shell script "id")`
	want := `"a\\\" & (do shell script \"id\")"`
	if got := quoteAS(in); got != want {
		t.Fatalf("quoteAS(%q) = %s, want %s", in, got, want)
	}
}

// A plain quote is escaped exactly once, not doubled into a literal backslash.
func TestQuoteAS_QuoteAlone(t *testing.T) {
	if got, want := quoteAS(`say "hi"`), `"say \"hi\""`; got != want {
		t.Fatalf("quoteAS = %s, want %s", got, want)
	}
}

// Every line break becomes one AppleScript newline, whatever the input used.
func TestQuoteAS_NormalisesLineBreaks(t *testing.T) {
	want := `"a" & return & "b" & return & "c"`
	if got := quoteAS("a\r\nb\rc"); got != want {
		t.Fatalf("quoteAS = %s, want %s", got, want)
	}
	if got := quoteAS("one line"); got != `"one line"` {
		t.Fatalf("single line = %s", got)
	}
}
