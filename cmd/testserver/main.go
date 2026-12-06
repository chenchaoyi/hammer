// Tiny HTTP server used as a local benchmark & chaos target when developing/testing hammer.
package main

import (
	"bytes"
	"flag"
	"fmt"
	"io"
	"log"
	"math/rand/v2"
	"net/http"
	"strconv"
	"time"
)

func hello(w http.ResponseWriter, _ *http.Request) {
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	io.WriteString(w, `<!doctype html>
<html>
  <head><title>Hello World</title></head>
  <body>Hello World!</body>
</html>`)
}

func helloJSON(w http.ResponseWriter, _ *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	io.WriteString(w, `{"msg":"hello world"}`)
}

// bench simulates configurable latency, jitter, error injection, and response size:
//
//	/bench?delay=20ms&jitter=10ms&status=200&error_rate=0.05&size=512
func bench(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	var sleep time.Duration
	if raw := q.Get("delay"); raw != "" {
		if d, err := time.ParseDuration(raw); err == nil && d > 0 {
			sleep += d
		}
	}
	if raw := q.Get("jitter"); raw != "" {
		if j, err := time.ParseDuration(raw); err == nil && j > 0 {
			sleep += time.Duration(rand.Int64N(int64(j)))
		}
	}
	if sleep > 0 {
		t := time.NewTimer(sleep)
		select {
		case <-t.C:
		case <-r.Context().Done():
			t.Stop()
			return
		}
	}

	status := http.StatusOK
	if raw := q.Get("status"); raw != "" {
		if n, err := strconv.Atoi(raw); err == nil && n >= 100 && n < 600 {
			status = n
		}
	}
	if raw := q.Get("error_rate"); raw != "" {
		if rate, err := strconv.ParseFloat(raw, 64); err == nil && rate > 0 && rand.Float64() < rate {
			status = http.StatusInternalServerError
		}
	}

	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)

	if raw := q.Get("size"); raw != "" {
		if sz, err := strconv.Atoi(raw); err == nil && sz > 0 && sz <= 1<<20 {
			_, _ = w.Write(bytes.Repeat([]byte("x"), sz))
			return
		}
	}
	fmt.Fprintf(w, `{"status":%d,"ok":%t}`, status, status >= 200 && status < 400)
}

func newMux() *http.ServeMux {
	mux := http.NewServeMux()
	mux.HandleFunc("/hello", hello)
	mux.HandleFunc("/hello_in_json", helloJSON)
	mux.HandleFunc("/bench", bench)
	return mux
}

func main() {
	addr := flag.String("addr", ":9000", "listen address")
	flag.Parse()
	log.Printf("test server listening on %s (endpoints: /hello, /hello_in_json, /bench)", *addr)
	log.Fatal(http.ListenAndServe(*addr, newMux()))
}
