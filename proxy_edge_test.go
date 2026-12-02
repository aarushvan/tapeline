package main

import (
	"bytes"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"
)

func TestRecordResponseStreaming(t *testing.T) {
	release := make(chan struct{})
	var finish sync.Once
	unblock := func() { finish.Do(func() { close(release) }) }
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, "data: first\n\n")
		w.(http.Flusher).Flush()
		<-release
		_, _ = io.WriteString(w, "data: last\n\n")
	}))
	defer upstream.Close()

	rec, err := NewRecorder(upstream.URL, false, nil)
	if err != nil {
		t.Fatal(err)
	}
	proxy := httptest.NewServer(rec)
	defer proxy.Close()
	defer unblock()

	client := proxy.Client()
	client.Timeout = 3 * time.Second
	resp, err := client.Get(proxy.URL)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	first := make([]byte, len("data: first\n\n"))
	if _, err := io.ReadFull(resp.Body, first); err != nil || string(first) != "data: first\n\n" {
		t.Fatalf("first event = %q, error = %v", first, err)
	}
	if ex := rec.Cassette().Exchanges; len(ex) != 0 {
		t.Fatalf("recorded unfinished response: %v", ex)
	}
	unblock()
	rest, err := io.ReadAll(resp.Body)
	if err != nil || string(rest) != "data: last\n\n" {
		t.Fatalf("final event = %q, error = %v", rest, err)
	}
	proxy.Close()
	ex := rec.Cassette().Exchanges
	if len(ex) != 1 || ex[0].ResponseBody != string(first)+string(rest) {
		t.Fatalf("recorded exchanges = %v", ex)
	}
}

func TestRecordForwardsRequestTrailers(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, err := io.ReadAll(r.Body)
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		fmt.Fprintf(w, "%s %s", body, r.Trailer.Get("X-Checksum"))
	}))
	defer upstream.Close()
	rec, err := NewRecorder(upstream.URL, false, nil)
	if err != nil {
		t.Fatal(err)
	}
	w := httptest.NewRecorder()
	req := httptest.NewRequest("POST", "/", strings.NewReader("payload"))
	req.ContentLength = -1
	req.Trailer = http.Header{"X-Checksum": {"abc"}}
	rec.ServeHTTP(w, req)
	if w.Code != 200 || w.Body.String() != "payload abc" {
		t.Fatalf("upstream response = %d %q", w.Code, w.Body.String())
	}
}

func TestRecordSkipsTruncatedResponse(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Length", "10")
		_, _ = io.WriteString(w, "short")
	}))
	defer upstream.Close()
	rec, err := NewRecorder(upstream.URL, false, nil)
	if err != nil {
		t.Fatal(err)
	}
	proxy := httptest.NewServer(rec)
	defer proxy.Close()
	client := proxy.Client()
	client.Timeout = 3 * time.Second
	if resp, err := client.Get(proxy.URL); err == nil {
		_, err = io.ReadAll(resp.Body)
		resp.Body.Close()
		if err == nil {
			t.Fatal("client accepted truncated response")
		}
	}
	proxy.Close()
	if ex := rec.Cassette().Exchanges; len(ex) != 0 {
		t.Fatalf("recorded truncated response: %v", ex)
	}
}

func TestReplayKeepsEscapedRoutesDistinct(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.WriteString(w, r.URL.EscapedPath())
	}))
	defer upstream.Close()
	rec, err := NewRecorder(upstream.URL, false, nil)
	if err != nil {
		t.Fatal(err)
	}
	paths := []string{"/files/a/b", "/files/a%2Fb", "/files/a%252Fb"}
	for _, path := range paths {
		rec.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest("GET", path, nil))
	}
	data, err := MarshalCassette(rec.Cassette())
	if err != nil {
		t.Fatal(err)
	}
	cassette, err := UnmarshalCassette(data)
	if err != nil {
		t.Fatal(err)
	}
	rep, err := NewReplayer(cassette, "", nil)
	if err != nil {
		t.Fatal(err)
	}
	for i := len(paths) - 1; i >= 0; i-- {
		for j := 0; j < 2; j++ {
			w := httptest.NewRecorder()
			rep.ServeHTTP(w, httptest.NewRequest("GET", paths[i], nil))
			if w.Code != 200 || w.Body.String() != paths[i] {
				t.Errorf("replay %s = %d %q", paths[i], w.Code, w.Body.String())
			}
		}
	}
}

func TestCassetteRoundTripsHeaderStrings(t *testing.T) {
	headers := Headers{"X-Values": {"null", "true", "123", "", "a: b # c", "\xff"}, "Null": {"~"}, "123": {"007"}}
	c := &Cassette{Exchanges: []Exchange{{ResponseHeaders: headers, ResponseBody: "\x00\xff"}}}
	data, err := MarshalCassette(c)
	if err != nil {
		t.Fatal(err)
	}
	got, err := UnmarshalCassette(data)
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(got.Exchanges, c.Exchanges) {
		t.Fatalf("round-trip got %#v, want %#v; YAML:\n%s", got.Exchanges, c.Exchanges, data)
	}
}

func TestReplayFiltersConnectionHeadersAndPreservesHeadLength(t *testing.T) {
	c := &Cassette{Exchanges: []Exchange{{
		Method: "HEAD", Path: "/", StatusCode: 200,
		ResponseHeaders: Headers{
			"connection": {"Keep-Alive, X-Private"}, "x-private": {"connection metadata"},
			"Proxy-Connection": {"close"}, "Upgrade": {"websocket"}, "Trailer": {"X-End"},
			"Content-Length": {"42"}, "Set-Cookie": {"a=1", "b=2"},
		},
	}}}
	rep, err := NewReplayer(c, "", nil)
	if err != nil {
		t.Fatal(err)
	}
	w := httptest.NewRecorder()
	rep.ServeHTTP(w, httptest.NewRequest("HEAD", "/", nil))
	for _, key := range []string{"Connection", "X-Private", "Proxy-Connection", "Upgrade", "Trailer"} {
		if value := w.Header().Get(key); value != "" {
			t.Errorf("replayed %s: %q", key, value)
		}
	}
	if w.Header().Get("Content-Length") != "42" || len(w.Header().Values("Set-Cookie")) != 2 {
		t.Errorf("replayed headers = %v", w.Header())
	}
}

func TestConcurrentRecordingAndReplay(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("X-Example", "value")
		_, _ = io.WriteString(w, "body")
	}))
	defer upstream.Close()
	var logs bytes.Buffer
	rec, err := NewRecorder(upstream.URL, false, &logs)
	if err != nil {
		t.Fatal(err)
	}

	const calls = 24
	runConcurrent := func(handler http.Handler) {
		t.Helper()
		var wg sync.WaitGroup
		for range calls {
			wg.Add(1)
			go func() {
				defer wg.Done()
				w := httptest.NewRecorder()
				handler.ServeHTTP(w, httptest.NewRequest("GET", "/", nil))
				if w.Code != 200 || w.Body.String() != "body" {
					t.Errorf("response = %d %q", w.Code, w.Body.String())
				}
			}()
		}
		wg.Wait()
		if got := strings.Count(logs.String(), "\n"); got != calls {
			t.Errorf("logged %d requests, want %d", got, calls)
		}
		logs.Reset()
	}
	runConcurrent(rec)
	c := rec.Cassette()
	if len(c.Exchanges) != calls {
		t.Fatalf("recorded %d exchanges, want %d", len(c.Exchanges), calls)
	}
	c.Exchanges[0].ResponseHeaders["X-Example"][0] = "modified"
	c = rec.Cassette()
	if got := c.Exchanges[0].ResponseHeaders["X-Example"][0]; got != "value" {
		t.Errorf("snapshot exposed recorder headers: %q", got)
	}
	rep, err := NewReplayer(c, "", &logs)
	if err != nil {
		t.Fatal(err)
	}
	runConcurrent(rep)
}

func BenchmarkReplay(b *testing.B) {
	rep, err := NewReplayer(&Cassette{Exchanges: []Exchange{{
		Method: "GET", Path: "/items", Query: "page=2&limit=10", ResponseBody: strings.Repeat("x", 1024),
	}}}, "", nil)
	if err != nil {
		b.Fatal(err)
	}
	req := httptest.NewRequest("GET", "/items?limit=10&page=2", nil)
	b.ReportAllocs()
	for b.Loop() {
		rep.ServeHTTP(httptest.NewRecorder(), req)
	}
}

func TestReplayPreservesRepeatedQueryValueOrder(t *testing.T) {
	rep, err := NewReplayer(&Cassette{Exchanges: []Exchange{
		{Method: "GET", Path: "/items", Query: "tag=a&tag=b&page=2", ResponseBody: "first"},
		{Method: "GET", Path: "/items", Query: "tag=b&tag=a&page=2", ResponseBody: "reversed"},
		{Method: "GET", Path: "/items", Query: "page=2&tag=a&tag=b", ResponseBody: "second"},
	}}, "query.yaml", nil)
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct{ query, want string }{
		{"page=2&tag=a&tag=b", "first"},
		{"tag=b&page=2&tag=a", "reversed"},
		{"tag=a&page=2&tag=b", "second"},
		{"tag=a&tag=b&page=2", "first"},
	} {
		w := httptest.NewRecorder()
		rep.ServeHTTP(w, httptest.NewRequest("GET", "/items?"+tc.query, nil))
		if w.Code != http.StatusOK || w.Body.String() != tc.want {
			t.Fatalf("query %q: got %d %q, want 200 %q", tc.query, w.Code, w.Body.String(), tc.want)
		}
	}
}

func TestInvalidReplayStatus(t *testing.T) {
	for _, status := range []int{-1, 101, 999, 1000} {
		t.Run(fmt.Sprint(status), func(t *testing.T) {
			_, err := NewReplayer(&Cassette{Exchanges: []Exchange{{StatusCode: status}}}, "", nil)
			if err == nil {
				t.Errorf("accepted invalid replay status %d", status)
			}
		})
	}
}
