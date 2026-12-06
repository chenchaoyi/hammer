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
	c.quiet = true
	ctx := context.Background()

	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		c.hammer(ctx)
	}
}
