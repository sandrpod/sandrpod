// Copyright 2026 SandrPod Contributors
// SigV4 details that only show up outside S3: the payload hash, the query
// canonicalisation order, repeated headers and the session token.

package egress

import (
	"crypto/sha256"
	"encoding/hex"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func linkedMasker(t *testing.T) *Masker {
	t.Helper()
	m, err := NewMasker(map[string]string{
		"AWS_ACCESS_KEY_ID":     "AKIDEXAMPLE",
		"AWS_SECRET_ACCESS_KEY": "wJalrXUtnFEMI/K7MDENG+bPxRfiCYEXAMPLEKEY",
		"AWS_SESSION_TOKEN":     "session-token-real",
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := m.LinkAWS("AWS_ACCESS_KEY_ID", "AWS_SECRET_ACCESS_KEY", "AWS_SESSION_TOKEN"); err != nil {
		t.Fatal(err)
	}
	return m
}

func signedRequest(t *testing.T, m *Masker, body string, signedHeaders string) *http.Request {
	t.Helper()
	req := httptest.NewRequest(http.MethodPost, "https://dynamodb.us-east-1.amazonaws.com/", strings.NewReader(body))
	req.Host = "dynamodb.us-east-1.amazonaws.com"
	req.ContentLength = int64(len(body))
	req.Header.Set("Content-Type", "application/x-amz-json-1.0")
	req.Header.Set("X-Amz-Date", "20260101T000000Z")
	sentinel := m.Sentinels()["AWS_ACCESS_KEY_ID"]
	req.Header.Set("Authorization", "AWS4-HMAC-SHA256 Credential="+sentinel+
		"/20260101/us-east-1/dynamodb/aws4_request, SignedHeaders="+signedHeaders+", Signature=deadbeef")
	return req
}

// Non-S3 services send no X-Amz-Content-Sha256 and reject UNSIGNED-PAYLOAD:
// the proxy must hash the body it is about to send.
func TestResignAWS_HashesTheBody(t *testing.T) {
	m := linkedMasker(t)
	const body = `{"TableName":"t"}`
	req := signedRequest(t, m, body, "content-type;host;x-amz-date")

	resigned, err := m.ResignAWS(req)
	if err != nil || !resigned {
		t.Fatalf("ResignAWS: %v %v", resigned, err)
	}
	// The body is still readable (it has to go upstream) …
	got, err := io.ReadAll(req.Body)
	if err != nil || string(got) != body {
		t.Fatalf("body after signing = %q (%v)", got, err)
	}
	// … and the signature must cover sha256(body), not UNSIGNED-PAYLOAD. The
	// only way to see that from outside is to recompute the signature.
	if strings.Contains(req.Header.Get("Authorization"), "UNSIGNED-PAYLOAD") {
		t.Fatal("the header should never carry the payload hash")
	}
	sum := sha256.Sum256([]byte(body))
	if want := hex.EncodeToString(sum[:]); want == emptySHA256 {
		t.Fatal("test body hashed to the empty hash")
	}
	// Re-sign the same request with the hash supplied: the signatures must
	// match, which proves the implicit hash was the body's.
	req2 := signedRequest(t, m, body, "content-type;host;x-amz-date")
	req2.Header.Set("X-Amz-Content-Sha256", hex.EncodeToString(sum[:]))
	if _, err := m.ResignAWS(req2); err != nil {
		t.Fatal(err)
	}
	if req.Header.Get("Authorization") != req2.Header.Get("Authorization") {
		t.Fatalf("implicit body hash differs from the explicit one:\n%s\n%s",
			req.Header.Get("Authorization"), req2.Header.Get("Authorization"))
	}
}

// The session token is a signed header; it has to be in place before the
// canonical headers are read.
func TestResignAWS_SessionTokenIsSigned(t *testing.T) {
	m := linkedMasker(t)
	req := signedRequest(t, m, "", "host;x-amz-date;x-amz-security-token")
	req.Header.Set("X-Amz-Security-Token", m.Sentinels()["AWS_SESSION_TOKEN"])

	if _, err := m.ResignAWS(req); err != nil {
		t.Fatal(err)
	}
	if got := req.Header.Get("X-Amz-Security-Token"); got != "session-token-real" {
		t.Fatalf("token sent = %q, want the real one", got)
	}
}

// Percent escapes are normalised before sorting: the canonical request must
// order the bytes that go on the wire.
func TestCanonicalQuery_NormalisesBeforeSorting(t *testing.T) {
	mk := func(raw string) string {
		u := httptest.NewRequest(http.MethodGet, "https://x/?", nil).URL
		u.RawQuery = raw
		return canonicalQueryString(u)
	}
	// "%2f" and "%2F" normalise to the same bytes; the order of two normalised
	// pairs must not depend on how the client spelled the escapes.
	got := mk("b=%2f&a=%2F")
	if got != "a=%2F&b=%2F" {
		t.Fatalf("canonical query = %q", got)
	}
	if mk("q=a+b") != "q=a%20b" {
		t.Fatalf("a literal + must canonicalise to %%20: %q", mk("q=a+b"))
	}
}
