package main

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/chenchaoyi/hammer/profile"
)

func BenchmarkProfile_RenderTemplates(b *testing.B) {
	prof, err := profile.SingleCall("POST",
		"https://api.example.com/v1/items/{{ randInt 100000 }}?seq={{ seq }}",
		`{"id":"{{ uuid }}","region":"{{ pickOne "us" "eu" "ap" }}"}`,
		"REST",
		map[string]string{"X-Request-Id": "{{ uuid }}"},
	)
	if err != nil {
		b.Fatal(err)
	}
	call := prof.NextCall()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if _, _, _, err := call.RenderRequest(nil); err != nil {
			b.Fatal(err)
		}
	}
}

func BenchmarkHammer_Localhost(b *testing.B) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()

	prof, err := profile.SingleCall("GET", srv.URL, "", "", nil)
	if err != nil {
		b.Fatal(err)
	}
	c, err := newCounter(prof, 5*time.Second, time.Second, "", false, false, nil)
	if err != nil {
		b.Fatal(err)
	}
	defer c.Close()
	c.quiet = true
	ctx := context.Background()

	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		c.hammer(ctx)
	}
}

func BenchmarkHammer_Localhost_NoTrace(b *testing.B) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()

	prof, err := profile.SingleCall("GET", srv.URL, "", "", nil)
	if err != nil {
		b.Fatal(err)
	}
	c, err := newCounterWithOptions(prof, 5*time.Second, time.Second, transportOptions{
		disableTrace:       true,
		disableCompression: true,
	}, false, nil)
	if err != nil {
		b.Fatal(err)
	}
	defer c.Close()
	c.quiet = true
	ctx := context.Background()

	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		c.hammer(ctx)
	}
}

func BenchmarkHammer_Localhost_WithJSONAssertion(b *testing.B) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"code":0,"data":{"status":"ok"}}`))
	}))
	defer srv.Close()

	prof, err := profile.SingleCall("GET", srv.URL, "", "", nil)
	if err != nil {
		b.Fatal(err)
	}
	prof.ApplyDefaultJSONAssertions(map[string]string{"code": "0", "data.status": "ok"})
	c, err := newCounter(prof, 5*time.Second, time.Second, "", false, false, nil)
	if err != nil {
		b.Fatal(err)
	}
	defer c.Close()
	c.quiet = true
	ctx := context.Background()

	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		c.hammer(ctx)
	}
}

func BenchmarkWorkerPool_Dispatch(b *testing.B) {
	wp := newWorkerPool(4, func(bool) {})
	defer wp.Close()
	ctx := context.Background()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		wp.Submit(ctx, true)
	}
	wp.WaitTasks()
}
