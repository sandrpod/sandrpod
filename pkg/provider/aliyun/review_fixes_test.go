// Copyright 2026 SandrPod Contributors
package aliyun

import (
	"errors"
	"fmt"
	"strings"
	"testing"
)

// The clients are bound to one region; a create naming another one produced an
// instance every other call (and the cloud sweep) could not see.
func TestCheckRegion(t *testing.T) {
	p := &AliyunProvider{region: "cn-hangzhou"}
	if err := p.checkRegion(""); err != nil {
		t.Fatalf("an empty region must mean the configured one: %v", err)
	}
	if err := p.checkRegion("cn-hangzhou"); err != nil {
		t.Fatalf("the configured region was refused: %v", err)
	}
	err := p.checkRegion("cn-hongkong")
	if err == nil {
		t.Fatal("a different region was accepted")
	}
	if !strings.Contains(err.Error(), "cn-hongkong") || !strings.Contains(err.Error(), "cn-hangzhou") {
		t.Fatalf("the error should name both regions: %v", err)
	}
}

type fakeAliyunError struct{ code string }

func (e fakeAliyunError) Error() string      { return e.code }
func (e fakeAliyunError) HttpStatus() int    { return 400 }
func (e fakeAliyunError) ErrorCode() string  { return e.code }
func (e fakeAliyunError) Message() string    { return e.code }
func (e fakeAliyunError) OriginError() error { return nil }

func TestErrorClassification(t *testing.T) {
	if !isNotFound(fmt.Errorf("wrapped: %w", fakeAliyunError{"InvalidInstanceId.NotFound"})) {
		t.Fatal("a wrapped not-found error was not recognised (errors.As)")
	}
	if isNotFound(fakeAliyunError{"InvalidInstanceStatus"}) {
		t.Fatal("a non-not-found error was treated as gone")
	}
	if !isInvocationNotReady(fakeAliyunError{"InvalidInvokeId.NotFound"}) {
		t.Fatal("a not-yet-visible invocation was treated as fatal")
	}
	if isInvocationNotReady(fakeAliyunError{"Forbidden.RAM"}) {
		t.Fatal("a permissions error would be polled through until the deadline")
	}
	if !isCloudAssistNotReady(fmt.Errorf("%w", fakeAliyunError{"InvalidInstance.NotActive"})) {
		t.Fatal("a wrapped CloudAssist-not-ready error was not recognised")
	}
	if isCloudAssistNotReady(errors.New("plain error")) {
		t.Fatal("a plain error was classified as CloudAssist-not-ready")
	}
}

func TestRunInstanceTags_ReserveProviderKey(t *testing.T) {
	tags := runInstanceTags(map[string]string{
		"sandrpod": "false",
		"Team":     "infra",
	})
	seen := map[string]string{}
	for _, tag := range tags {
		if _, dup := seen[tag.Key]; dup {
			t.Fatalf("duplicate tag key %q", tag.Key)
		}
		seen[tag.Key] = tag.Value
	}
	if seen["sandrpod"] != "true" || seen["Team"] != "infra" {
		t.Fatalf("tags = %+v", seen)
	}
}
