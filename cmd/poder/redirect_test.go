// Copyright 2026 SandrPod Contributors

package main

import (
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
)

// A sandbox controls the Location it answers with; the poder must relay the
// 3xx, not re-issue the request to wherever it points.
func TestStreamProxyClient_DoesNotFollowRedirects(t *testing.T) {
	var followed atomic.Bool
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/elsewhere" {
			followed.Store(true)
			return
		}
		http.Redirect(w, r, "/elsewhere", http.StatusMovedPermanently)
	}))
	defer srv.Close()

	resp, err := streamProxyClient.Get(srv.URL + "/start")
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusMovedPermanently || followed.Load() {
		t.Fatalf("status = %d, followed = %v; want 301 relayed and not followed", resp.StatusCode, followed.Load())
	}
}
