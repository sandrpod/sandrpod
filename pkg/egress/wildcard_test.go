// Copyright 2026 SandrPod Contributors
// Wildcard rules and their label boundary.

package egress

import "testing"

// `*.example.com` covers names *under* example.com. It must not cover a
// registered domain that merely ends with the same letters — that was the bug:
// the stored form is ".example.com" and the matcher stripped the dot again.
func TestWildcard_LabelBoundary(t *testing.T) {
	c := mustCompile(t, Policy{AllowedDomains: []string{"*.example.com"}})
	for _, host := range []string{"api.example.com", "a.b.example.com"} {
		if v := c.Decide(host, 443); !v.Allow {
			t.Errorf("%s should be covered by *.example.com: %+v", host, v)
		}
	}
	for _, host := range []string{
		"evilexample.com", // prefix bypass
		"notexample.com",  //
		"example.com",     // the apex is not under the wildcard
		"example.com.evil.io",
		"xexample.co",
	} {
		if v := c.Decide(host, 443); v.Allow {
			t.Errorf("%s must not be covered by *.example.com", host)
		}
	}
}

// Exclude lists use the same matcher, and their host arrives as the client
// spelled it.
func TestWildcard_ExcludeIsCanonicalAndLabelBound(t *testing.T) {
	if !matchDomain("*.example.com", "Api.Example.Com") {
		t.Error("a mixed-case host should match the wildcard exclude")
	}
	if matchDomain("*.example.com", "evilexample.com") {
		t.Error("the exclude matched a look-alike domain")
	}
}

// Only one leading `*.` label is meaningful; the others used to compile and
// then match nothing.
func TestWildcard_RejectsAmbiguousPatterns(t *testing.T) {
	for _, entry := range []string{"*.a*b.com", "*.*.example.com", "*.", "*.exa mple.com"} {
		if _, err := compileRule(entry); err == nil {
			t.Errorf("compileRule(%q) was accepted", entry)
		}
	}
}
