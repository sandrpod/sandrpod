// Copyright 2026 SandrPod Contributors
// A credential injected into cleartext is the riskiest thing the proxy does;
// it must appear in the audit event even when allowed events are otherwise
// quiet.

package egress

import (
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"testing"
)

func TestHTTP_PlaintextInjectionIsAudited(t *testing.T) {
	const real = "real-secret-value"
	var seen string
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		seen = r.Header.Get("X-Api-Key")
		_, _ = io.WriteString(w, "ok")
	}))
	defer upstream.Close()
	upURL, _ := url.Parse(upstream.URL)
	_, upPort, _ := net.SplitHostPort(upURL.Host)

	masker, err := NewMasker(map[string]string{"API_KEY": real})
	if err != nil {
		t.Fatal(err)
	}
	masker.SetAllowPlaintext(true)
	ca, err := LoadOrCreateCA(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	c, err := Parse(Policy{AllowedDomains: []string{"127.0.0.1:" + upPort}})
	if err != nil {
		t.Fatal(err)
	}
	sink := &recordingSink{}
	s, err := Start(Options{
		Policy: c, Sink: sink, Mask: masker, CA: ca,
		Terminate: &TerminateOptions{CADir: t.TempDir()},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()

	req, _ := http.NewRequest(http.MethodGet, upstream.URL, nil)
	req.Header.Set("X-Api-Key", masker.Sentinels()["API_KEY"])
	resp, err := proxyClient(t, s).Do(req)
	if err != nil {
		t.Fatalf("request: %v", err)
	}
	resp.Body.Close()
	if seen != real {
		t.Fatalf("upstream saw %q, want the real credential", seen)
	}

	// The allowed event must name the credential: the default record path drops
	// an allowed event with no credentials, which is exactly the one that put a
	// real value on the wire in the clear.
	var found bool
	for _, e := range sink.events {
		if e.Code != CodeAllowed || e.Kind != CodeHTTP {
			continue
		}
		for _, c := range e.Credentials {
			if c == "API_KEY" {
				found = true
			}
		}
	}
	if !found {
		t.Fatalf("no allowed event records the injected credential: %+v", sink.events)
	}
}
