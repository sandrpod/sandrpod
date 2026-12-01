// Copyright 2026 SandrPod Contributors
package poder

import (
	"context"
	"encoding/json"
	"testing"
)

// TestCreatePodRequestJSONTags locks in the snake_case wire format
// expected by sandpod-server when it forwards a CreateSandboxRequest to
// the Poder. Without these tags Go's case-insensitive default matcher
// silently drops snake_case keys like "image_id" because they don't
// match "ImageID" (underscore-handling failure), letting the caller's
// custom image fall through to the default — which is exactly the bug
// this commit fixes.
//
// Each round-trip case below also doubles as a contract guard: if a
// future refactor renames a field or drops a tag, the resulting JSON
// string changes and this test fails fast, before the change ships and
// breaks deployments.
func TestCreatePodRequestJSONTags(t *testing.T) {
	cases := []struct {
		name     string
		req      CreatePodRequest
		wantJSON string // marshal output (deterministic field order)
	}{
		{
			name: "image_id flows through verbatim",
			req: CreatePodRequest{
				Name:    "d-test-abcd",
				ImageID: "example/sandrpod-toolbox:latest",
			},
			wantJSON: `{"name":"d-test-abcd","image_id":"example/sandrpod-toolbox:latest"}`,
		},
		{
			name: "all known fields use snake_case",
			req: CreatePodRequest{
				Name:         "d-full-fxgh",
				Region:       "cn-north-1",
				InstanceType: "small",
				ImageID:      "alpine:3.19",
				EnvVars:      map[string]string{"E2E_ENV": "value"},
				Provider:     "local",
				Labels:       map[string]string{"k": "v"},
				APIURL:       "http://toolbox:8080",
				PoderVersion: "1.0.0",
				LogLevel:     "info",
				Runtime:      "gvisor",
			},
			wantJSON: `{"name":"d-full-fxgh","region":"cn-north-1","instance_type":"small","image_id":"alpine:3.19","env_vars":{"E2E_ENV":"value"},"provider":"local","labels":{"k":"v"},"runtime":"gvisor","api_url":"http://toolbox:8080","poder_version":"1.0.0","log_level":"info"}`,
		},
		{
			name:     "empty struct produces only required name",
			req:      CreatePodRequest{},
			wantJSON: `{"name":""}`,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, err := json.Marshal(tc.req)
			if err != nil {
				t.Fatalf("marshal: %v", err)
			}
			if string(got) != tc.wantJSON {
				t.Errorf(
					"marshal mismatch:\n  got:  %s\n  want: %s",
					string(got), tc.wantJSON,
				)
			}
		})
	}
}

// TestCreatePodRequestRoundTrip verifies the actual integration
// scenario: sandpod-server marshals upstream JSON (snake_case) and Poder
// unmarshals into CreatePodRequest. This is the path that was broken
// before the JSON tags were added — the upstream key "image_id" would
// not bind to the struct's ImageID field, leaving it as "".
func TestCreatePodRequestRoundTrip(t *testing.T) {
	// This payload simulates exactly what server forwards via the tunnel
	// after marshaling its own CreateSandboxRequest (which has json
	// tags). Poder must decode it without losing image_id.
	payload := []byte(`{
		"name":         "d-roundtrip-tcjz",
		"region":       "cn-north-1",
		"instance_type": "small",
		"image_id":     "example/sandrpod-toolbox:test",
		"env_vars":     {"E2E_ENV": "value-from-create"},
		"provider":     "local",
		"runtime":      "gvisor",
		"api_url":      "http://toolbox:8080",
		"poder_version": "1.2.3",
		"log_level":    "debug"
	}`)

	var req CreatePodRequest
	if err := json.Unmarshal(payload, &req); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}

	// The critical assertion — without json tags this would fail because
	// "image_id" doesn't match "ImageID" under Go's default rules.
	if got := req.ImageID; got != "example/sandrpod-toolbox:test" {
		t.Errorf(
			"ImageID lost in round-trip: got %q (this is the bug — "+
				"snake_case key didn't bind to ImageID field)",
			got,
		)
	}
	if got := req.EnvVars["E2E_ENV"]; got != "value-from-create" {
		t.Errorf("EnvVars lost in round-trip: got %q", got)
	}
	if got := req.Runtime; got != "gvisor" {
		t.Errorf("Runtime lost in round-trip: got %q", got)
	}

	// Sanity-check the rest of the fields too — broken tags on any one
	// of these would equally cause silent data loss.
	if req.Name != "d-roundtrip-tcjz" {
		t.Errorf("Name: got %q, want d-roundtrip-tcjz", req.Name)
	}
	if req.InstanceType != "small" {
		t.Errorf("InstanceType: got %q, want small", req.InstanceType)
	}
	if req.APIURL != "http://toolbox:8080" {
		t.Errorf("APIURL: got %q, want http://toolbox:8080", req.APIURL)
	}
	if req.PoderVersion != "1.2.3" {
		t.Errorf("PoderVersion: got %q, want 1.2.3", req.PoderVersion)
	}
	if req.LogLevel != "debug" {
		t.Errorf("LogLevel: got %q, want debug", req.LogLevel)
	}
}

// The registry is keyed by the generated pod ID, but every caller resolves a
// container and gets Docker's ID back. Lookups return copies (GetPod writes the
// live state into the value) and deletes must drop the entry by either name.
func TestBasePoder_RegistryCopiesAndNameUnregister(t *testing.T) {
	b := NewBasePoder("p", "p", "r")
	b.RegisterPod(&PodInfo{ID: "sp-1", Name: "my-box", State: PodStateStarting})

	p, ok := b.GetPodByID("sp-1")
	if !ok {
		t.Fatal("GetPodByID: not found")
	}
	p.State = PodStateRunning // must not reach storage
	if again, _ := b.GetPodByID("sp-1"); again.State != PodStateStarting {
		t.Fatalf("the registered record was mutated through the returned pointer: %s", again.State)
	}
	if list, _ := b.ListPods(context.Background()); len(list) != 1 || list[0].State != PodStateStarting {
		t.Fatalf("ListPods exposed the live record: %+v", list)
	}

	if err := b.UnregisterPod("deadbeef-container-id"); err == nil {
		t.Fatal("unregistering an unknown id must fail")
	}
	if err := b.UnregisterPodByName("my-box"); err != nil {
		t.Fatalf("UnregisterPodByName: %v", err)
	}
	if _, ok := b.GetPodByID("sp-1"); ok {
		t.Fatal("the entry survived UnregisterPodByName")
	}
}
