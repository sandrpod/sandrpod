// Copyright 2026 SandrPod Contributors
// Regression tests for wire-decoding gaps: protobuf envs, type-checked network
// policies, body-size handling and error mapping.

package e2bcompat

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"google.golang.org/protobuf/encoding/protowire"
)

// envs is ProcessConfig field 3, a map<string,string>. It was missing from the
// decoder, so a binary protobuf client (the SDK's streaming calls) ran commands
// without the environment it asked for.
func TestDecodeProcessConfig_Envs(t *testing.T) {
	entry := func(k, v string) []byte {
		var e []byte
		e = protowire.AppendTag(e, 1, protowire.BytesType)
		e = protowire.AppendString(e, k)
		e = protowire.AppendTag(e, 2, protowire.BytesType)
		e = protowire.AppendString(e, v)
		return e
	}
	var b []byte
	b = protowire.AppendTag(b, 1, protowire.BytesType)
	b = protowire.AppendString(b, "bash")
	b = protowire.AppendTag(b, 3, protowire.BytesType)
	b = protowire.AppendBytes(b, entry("FOO", "bar"))
	b = protowire.AppendTag(b, 3, protowire.BytesType)
	b = protowire.AppendBytes(b, entry("EMPTY", ""))

	cfg := decodeProcessConfig(b)
	if cfg.Cmd != "bash" {
		t.Fatalf("cmd = %q", cfg.Cmd)
	}
	if cfg.Envs["FOO"] != "bar" {
		t.Errorf("envs = %v, want FOO=bar", cfg.Envs)
	}
	if v, ok := cfg.Envs["EMPTY"]; !ok || v != "" {
		t.Errorf("an empty value must still be present: %v", cfg.Envs)
	}
}

// The routers fold the Host to lowercase before matching, so the configured
// domain's case must not matter and an upper-case Host must still route.
func TestEnvdHostPattern_CaseInsensitive(t *testing.T) {
	re := EnvdHostPattern("Sandbox.Example.COM")
	if !re.MatchString(hostOnly("49983-sb-1.sandbox.example.com")) {
		t.Fatal("a lowercase host did not match an upper-case configured domain")
	}
	if !re.MatchString(hostOnly("49983-SB-1.SANDBOX.EXAMPLE.COM:443")) {
		t.Fatal("an upper-case Host did not route: hostOnly must fold case")
	}
	if got := hostOnly("49983-SB-1.SANDBOX.EXAMPLE.COM:443"); got != "49983-sb-1.sandbox.example.com" {
		t.Fatalf("hostOnly = %q", got)
	}
	if re.MatchString(hostOnly("49983-sb-1.other.example.com")) {
		t.Fatal("matched a host outside the domain")
	}
}

// An allow-list sent with the wrong JSON type must fail the request. Dropped
// silently, it is an empty list, which downstream means "no restriction".
func TestE2BNetwork_RejectsWrongTypes(t *testing.T) {
	cases := map[string]string{
		"allowOut as a string":  `{"allowOut":"1.2.3.4"}`,
		"denyOut as a number":   `{"denyOut":42}`,
		"allowOut as an object": `{"allowOut":{"a":1}}`,
		"public flag as string": `{"allowPublicTraffic":"yes"}`,
		"mask host as a list":   `{"mask_request_host":["a"]}`,
	}
	for name, body := range cases {
		var n E2BNetwork
		if err := json.Unmarshal([]byte(body), &n); err == nil {
			t.Errorf("%s: accepted silently (allowOut=%v denyOut=%v)", name, n.AllowOut, n.DenyOut)
		}
	}
	// The two spellings still parse, and both survive.
	var n E2BNetwork
	if err := json.Unmarshal([]byte(`{"allowOut":["a.example"],"deny_out":["b.example"],"allow_public_traffic":true}`), &n); err != nil {
		t.Fatalf("valid network rejected: %v", err)
	}
	if len(n.AllowOut) != 1 || len(n.DenyOut) != 1 || n.AllowPublicTraffic == nil || !*n.AllowPublicTraffic {
		t.Fatalf("parsed %+v", n)
	}
}

// A body over the unary limit is resource_exhausted, not a silently truncated
// message that decodes to zero values.
func TestReadUnary_OversizeBody(t *testing.T) {
	big := strings.Repeat("x", 17<<20)
	r := httptest.NewRequest(http.MethodPost, "/filesystem.Filesystem/Stat", strings.NewReader(big))
	rec := httptest.NewRecorder()
	if _, _, ok := readUnary(rec, r); ok {
		t.Fatal("an over-limit body was accepted")
	}
	if rec.Code != http.StatusRequestEntityTooLarge {
		t.Fatalf("status = %d, want 413", rec.Code)
	}
	if !strings.Contains(rec.Body.String(), "resource_exhausted") {
		t.Fatalf("body = %q, want resource_exhausted", rec.Body.String())
	}
}

// A wrapped NotFoundError is still a 404: backends may add context with %w.
func TestWriteConnectErr_WrappedNotFound(t *testing.T) {
	rec := httptest.NewRecorder()
	writeConnectErr(rec, fmt.Errorf("stat /x: %w", NotFoundError{Msg: "no such file"}))
	if rec.Code != http.StatusNotFound {
		t.Fatalf("status = %d, want 404 (body %q)", rec.Code, rec.Body.String())
	}
}

// A malformed unary body is invalid_argument, not an empty request.
func TestUnaryPath_RejectsMalformedJSON(t *testing.T) {
	rec := httptest.NewRecorder()
	if _, err := unaryPath[statReq]([]byte(`{"path":`), false,
		func(b []byte) string { return decodeStringField(b, 1) },
		func(v *statReq) string { return v.Path }); err == nil {
		t.Fatal("malformed JSON decoded without an error")
	}
	_ = rec
	// An empty body is still "no fields", not an error.
	if p, err := unaryPath[statReq](nil, false,
		func(b []byte) string { return decodeStringField(b, 1) },
		func(v *statReq) string { return v.Path }); err != nil || p != "" {
		t.Fatalf("empty body: path=%q err=%v", p, err)
	}
}

// A body is only stripped when it really is a connect frame. A bare JSON
// message that happens to start with frame-looking bytes must pass through.
func TestStripEnvelope(t *testing.T) {
	msg := []byte(`{"process":{"cmd":"echo"}}`)
	env := append([]byte{0, 0, 0, 0, byte(len(msg))}, msg...)
	if got := stripEnvelope(env); string(got) != string(msg) {
		t.Fatalf("an enveloped body was not unwrapped: %q", got)
	}
	// '{"pro' is a plausible 4-byte length, so this is the corruption case.
	if got := stripEnvelope(msg); string(got) != string(msg) {
		t.Fatalf("a bare JSON body was stripped: %q", got)
	}
	// A frame whose length does not consume the body exactly is not a frame.
	short := append([]byte{0, 0, 0, 0, 5}, msg...)
	if got := stripEnvelope(short); string(got) != string(short) {
		t.Fatalf("a mismatched frame was accepted: %q", got)
	}
	if got := stripEnvelope([]byte(`{}`)); string(got) != `{}` {
		t.Fatalf("short body changed: %q", got)
	}
}
