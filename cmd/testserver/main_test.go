package main

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestHelloEndpoint(t *testing.T) {
	rec := httptest.NewRecorder()
	hello(rec, httptest.NewRequest(http.MethodGet, "/hello", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("status=%d, want 200", rec.Code)
	}
	if ct := rec.Header().Get("Content-Type"); !strings.Contains(ct, "text/html") {
		t.Errorf("Content-Type=%q, want text/html", ct)
	}
	if !strings.Contains(rec.Body.String(), "Hello World!") {
		t.Errorf("body=%q", rec.Body.String())
	}
}

func TestHelloJSONEndpoint(t *testing.T) {
	rec := httptest.NewRecorder()
	helloJSON(rec, httptest.NewRequest(http.MethodGet, "/hello_in_json", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("status=%d, want 200", rec.Code)
	}
	if ct := rec.Header().Get("Content-Type"); ct != "application/json" {
		t.Errorf("Content-Type=%q", ct)
	}
	if rec.Body.String() != `{"msg":"hello world"}` {
		t.Errorf("body=%q", rec.Body.String())
	}
}

func TestBenchEndpoint(t *testing.T) {
	mux := newMux()

	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/bench?status=201&size=64", nil))
	if rec.Code != http.StatusCreated || rec.Body.Len() != 64 {
		t.Errorf("status=%d len=%d; want 201, 64", rec.Code, rec.Body.Len())
	}

	recErr := httptest.NewRecorder()
	mux.ServeHTTP(recErr, httptest.NewRequest(http.MethodGet, "/bench?error_rate=1.0", nil))
	if recErr.Code != http.StatusInternalServerError {
		t.Errorf("error_rate=1.0 status=%d; want 500", recErr.Code)
	}
}
