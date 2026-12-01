package main

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func TestRecordReplayInspectEndToEnd(t *testing.T) {
	var orderCalls atomic.Int32

	// 1. Real loopback upstream HTTP server.
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/v2/health":
			time.Sleep(2 * time.Millisecond)
			w.Header().Set("Content-Type", "application/json")
			w.Header().Set("X-Upstream-Service", "orders-api")
			w.WriteHeader(http.StatusOK)
			_, _ = io.WriteString(w, `{"status":"ok"}`)

		case r.Method == http.MethodPost && r.URL.Path == "/v2/orders":
			time.Sleep(5 * time.Millisecond)
			body, err := io.ReadAll(r.Body)
			if err != nil {
				http.Error(w, err.Error(), http.StatusInternalServerError)
				return
			}
			w.Header().Set("Content-Type", "application/json")
			w.Header().Set("X-Custom-Resp", "created")
			w.Header().Add("Set-Cookie", "session_id=top-secret-cookie-1; HttpOnly")
			w.Header().Add("Set-Cookie", "csrf_token=top-secret-cookie-2; Secure")
			w.WriteHeader(http.StatusCreated)
			_, _ = w.Write([]byte(`{"echo":` + string(body) + `,"env":"` + r.URL.Query().Get("env") + `"}`))

		case r.Method == http.MethodGet && r.URL.Path == "/v2/orders":
			n := orderCalls.Add(1)
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusOK)
			if n == 1 {
				_, _ = io.WriteString(w, `{"sequence":1,"items":[]}`)
			} else {
				_, _ = io.WriteString(w, `{"sequence":2,"items":[{"id":"ord_1"}]}`)
			}

		case r.Method == http.MethodGet && r.URL.Path == "/v2/fail":
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusInternalServerError)
			_, _ = io.WriteString(w, `{"error":"boom"}`)

		default:
			http.NotFound(w, r)
		}
	}))

	// 2. Launch Recorder proxy with default redaction enabled.
	var recordLogs bytes.Buffer
	rec, err := NewRecorder(upstream.URL, false, &recordLogs)
	if err != nil {
		t.Fatalf("NewRecorder failed: %v", err)
	}
	proxySrv := httptest.NewServer(rec)
	defer proxySrv.Close()

	client := proxySrv.Client()

	// Request 1: GET /v2/health
	req1, _ := http.NewRequest(http.MethodGet, proxySrv.URL+"/v2/health", nil)
	req1.Header.Set("Authorization", "Bearer super-secret-jwt")
	req1.Header.Set("X-Request-Id", "req-001")
	resp1, err := client.Do(req1)
	if err != nil {
		t.Fatalf("GET /v2/health failed: %v", err)
	}
	body1, _ := io.ReadAll(resp1.Body)
	resp1.Body.Close()
	if resp1.StatusCode != http.StatusOK || string(body1) != `{"status":"ok"}` {
		t.Fatalf("unexpected GET /v2/health response: %d %q", resp1.StatusCode, string(body1))
	}

	// Request 2: POST /v2/orders?env=prod with sensitive headers
	req2, _ := http.NewRequest(http.MethodPost, proxySrv.URL+"/v2/orders?env=prod", strings.NewReader(`{"sku":"tape-1","qty":3}`))
	req2.Header.Set("Content-Type", "application/json")
	req2.Header.Set("Authorization", "Bearer top-secret-token")
	req2.Header.Set("X-Api-Key", "sk_live_secret_999")
	req2.Header.Set("Cookie", "sid=client-secret-cookie")
	req2.Header.Set("X-Trace-Id", "trace-abc")
	resp2, err := client.Do(req2)
	if err != nil {
		t.Fatalf("POST /v2/orders failed: %v", err)
	}
	body2, _ := io.ReadAll(resp2.Body)
	resp2.Body.Close()
	expectedPostBody := `{"echo":{"sku":"tape-1","qty":3},"env":"prod"}`
	if resp2.StatusCode != http.StatusCreated || string(body2) != expectedPostBody {
		t.Fatalf("unexpected POST /v2/orders response: %d %q", resp2.StatusCode, string(body2))
	}

	// Requests 3 & 4: Sequential GET /v2/orders returning distinct responses
	for i, want := range []string{`{"sequence":1,"items":[]}`, `{"sequence":2,"items":[{"id":"ord_1"}]}`} {
		resp, err := client.Get(proxySrv.URL + "/v2/orders")
		if err != nil {
			t.Fatalf("GET /v2/orders #%d failed: %v", i+1, err)
		}
		b, _ := io.ReadAll(resp.Body)
		resp.Body.Close()
		if resp.StatusCode != http.StatusOK || string(b) != want {
			t.Fatalf("GET /v2/orders #%d got %d %q, want 200 %q", i+1, resp.StatusCode, string(b), want)
		}
	}

	// Request 5: GET /v2/fail returning 500
	resp5, err := client.Get(proxySrv.URL + "/v2/fail")
	if err != nil {
		t.Fatalf("GET /v2/fail failed: %v", err)
	}
	_, _ = io.ReadAll(resp5.Body)
	resp5.Body.Close()
	if resp5.StatusCode != http.StatusInternalServerError {
		t.Fatalf("GET /v2/fail status = %d, want 500", resp5.StatusCode)
	}

	// Verify live 1-line recording logs.
	proxySrv.Close()
	logText := recordLogs.String()
	for _, snippet := range []string{"GET /v2/health -> 200", "POST /v2/orders?env=prod -> 201", "GET /v2/fail -> 500"} {
		if !strings.Contains(logText, snippet) {
			t.Errorf("record logs missing %q:\n%s", snippet, logText)
		}
	}

	// 3. Save YAML cassette and verify determinism + redaction on disk.
	cassettePath := filepath.Join(t.TempDir(), "orders.yaml")
	if err := rec.Save(cassettePath); err != nil {
		t.Fatalf("Save cassette failed: %v", err)
	}

	loaded, err := ReadCassette(cassettePath)
	if err != nil {
		t.Fatalf("ReadCassette failed: %v", err)
	}
	if loaded.Version != CassetteSchemaVersion {
		t.Errorf("cassette version = %q, want %q", loaded.Version, CassetteSchemaVersion)
	}
	if len(loaded.Exchanges) != 5 {
		t.Fatalf("cassette exchanges = %d, want 5", len(loaded.Exchanges))
	}

	raw1, err := MarshalCassette(loaded)
	if err != nil {
		t.Fatalf("MarshalCassette #1 failed: %v", err)
	}
	raw2, err := MarshalCassette(loaded)
	if err != nil {
		t.Fatalf("MarshalCassette #2 failed: %v", err)
	}
	if !bytes.Equal(raw1, raw2) {
		t.Fatalf("YAML marshaling is not deterministic across repeated calls")
	}

	rawYAML := string(raw1)
	// Confirm secrets never appear on disk.
	for _, secret := range []string{
		"super-secret-jwt",
		"top-secret-token",
		"sk_live_secret_999",
		"client-secret-cookie",
		"top-secret-cookie-1",
		"top-secret-cookie-2",
	} {
		if strings.Contains(rawYAML, secret) {
			t.Errorf("sensitive value %q leaked into YAML cassette:\n%s", secret, rawYAML)
		}
	}

	// Confirm redacted placeholders and normal headers on POST exchange.
	postEx := loaded.Exchanges[1]
	for _, hName := range []string{"Authorization", "X-Api-Key", "Cookie"} {
		got := postEx.RequestHeaders[hName]
		if len(got) != 1 || got[0] != RedactedValue {
			t.Errorf("request header %s = %v, want [%s]", hName, got, RedactedValue)
		}
	}
	if got := postEx.RequestHeaders["X-Trace-Id"]; len(got) != 1 || got[0] != "trace-abc" {
		t.Errorf("normal request header X-Trace-Id = %v, want [trace-abc]", got)
	}
	if got := postEx.ResponseHeaders["Set-Cookie"]; len(got) != 2 || got[0] != RedactedValue || got[1] != RedactedValue {
		t.Errorf("response header Set-Cookie = %v, want [%s %s]", got, RedactedValue, RedactedValue)
	}
	if got := postEx.ResponseHeaders["X-Custom-Resp"]; len(got) != 1 || got[0] != "created" {
		t.Errorf("normal response header X-Custom-Resp = %v, want [created]", got)
	}

	// Verify sorted header key ordering in serialized YAML for POST exchange.
	authIdx := strings.Index(rawYAML, "Authorization:")
	contentTypeIdx := strings.Index(rawYAML, "Content-Type:")
	cookieIdx := strings.Index(rawYAML, "Cookie:")
	if !(authIdx > 0 && contentTypeIdx > authIdx && cookieIdx > contentTypeIdx) {
		t.Errorf("expected sorted request_headers keys (Authorization < Content-Type < Cookie) in YAML:\n%s", rawYAML)
	}

	// 4. Shut down upstream completely and verify strict offline replay.
	upstream.Close()

	var replayLogs bytes.Buffer
	replayer, err := NewReplayer(loaded, cassettePath, &replayLogs)
	if err != nil {
		t.Fatalf("NewReplayer failed: %v", err)
	}
	replaySrv := httptest.NewServer(replayer)
	defer replaySrv.Close()

	rClient := replaySrv.Client()

	// Replay GET /v2/health
	rResp1, err := rClient.Get(replaySrv.URL + "/v2/health")
	if err != nil {
		t.Fatalf("offline replay GET /v2/health failed: %v", err)
	}
	rBody1, _ := io.ReadAll(rResp1.Body)
	rResp1.Body.Close()
	if rResp1.StatusCode != http.StatusOK || string(rBody1) != `{"status":"ok"}` {
		t.Fatalf("offline GET /v2/health got %d %q", rResp1.StatusCode, string(rBody1))
	}
	if got := rResp1.Header.Get("X-Tapeline-Replay"); got != "hit" {
		t.Errorf("X-Tapeline-Replay = %q, want hit", got)
	}
	if got := rResp1.Header.Get("X-Upstream-Service"); got != "orders-api" {
		t.Errorf("X-Upstream-Service = %q, want orders-api", got)
	}

	// Replay POST /v2/orders?env=prod
	rResp2, err := rClient.Post(replaySrv.URL+"/v2/orders?env=prod", "application/json", strings.NewReader(`{"sku":"tape-1","qty":3}`))
	if err != nil {
		t.Fatalf("offline replay POST /v2/orders failed: %v", err)
	}
	rBody2, _ := io.ReadAll(rResp2.Body)
	rResp2.Body.Close()
	if rResp2.StatusCode != http.StatusCreated || string(rBody2) != expectedPostBody {
		t.Fatalf("offline POST /v2/orders got %d %q, want 201 %q", rResp2.StatusCode, string(rBody2), expectedPostBody)
	}
	if got := rResp2.Header.Get("X-Tapeline-Replay"); got != "hit" {
		t.Errorf("X-Tapeline-Replay = %q, want hit", got)
	}

	// Replay sequential GET /v2/orders (call 1, call 2, and deterministic wrap to call 1)
	wantSeq := []string{
		`{"sequence":1,"items":[]}`,
		`{"sequence":2,"items":[{"id":"ord_1"}]}`,
		`{"sequence":1,"items":[]}`,
	}
	for i, want := range wantSeq {
		rResp, err := rClient.Get(replaySrv.URL + "/v2/orders")
		if err != nil {
			t.Fatalf("offline replay GET /v2/orders #%d failed: %v", i+1, err)
		}
		b, _ := io.ReadAll(rResp.Body)
		rResp.Body.Close()
		if rResp.StatusCode != http.StatusOK || string(b) != want {
			t.Fatalf("offline GET /v2/orders #%d got %d %q, want 200 %q", i+1, rResp.StatusCode, string(b), want)
		}
		if got := rResp.Header.Get("X-Tapeline-Replay"); got != "hit" {
			t.Errorf("call #%d X-Tapeline-Replay = %q, want hit", i+1, got)
		}
	}

	// Replay MISS: unrecorded route returns 404 JSON diagnostic.
	missResp, err := rClient.Get(replaySrv.URL + "/v2/unrecorded?x=1")
	if err != nil {
		t.Fatalf("offline replay miss request failed: %v", err)
	}
	missBody, _ := io.ReadAll(missResp.Body)
	missResp.Body.Close()
	if missResp.StatusCode != http.StatusNotFound {
		t.Fatalf("miss status = %d, want 404", missResp.StatusCode)
	}
	if got := missResp.Header.Get("X-Tapeline-Replay"); got != "miss" {
		t.Errorf("miss X-Tapeline-Replay = %q, want miss", got)
	}
	var diag replayMissPayload
	if err := json.Unmarshal(missBody, &diag); err != nil {
		t.Fatalf("miss body is not valid JSON: %v (%q)", err, string(missBody))
	}
	if diag.Error != "tapeline_replay_miss" || diag.Method != "GET" || diag.Path != "/v2/unrecorded" || diag.Query != "x=1" {
		t.Errorf("unexpected miss diagnostic payload: %+v", diag)
	}

	replaySrv.Close()
	replayLogText := replayLogs.String()
	if !strings.Contains(replayLogText, "HIT  GET /v2/health -> 200") || !strings.Contains(replayLogText, "MISS GET /v2/unrecorded?x=1 -> 404") {
		t.Errorf("unexpected replay logs:\n%s", replayLogText)
	}

	// 5. Verify inspect waterfall formatting via CLI (both positional and --file).
	var inspectOut bytes.Buffer
	var inspectErr bytes.Buffer
	if code := run([]string{"inspect", cassettePath}, &inspectOut, &inspectErr); code != 0 {
		t.Fatalf("tapeline inspect exited %d: %s", code, inspectErr.String())
	}
	table := inspectOut.String()
	for _, want := range []string{
		"METHOD",
		"PATH",
		"LATENCY (ms)",
		"SIZE (bytes)",
		"WATERFALL",
		"/v2/health",
		"/v2/orders?env=prod",
		"/v2/fail",
		"[#",
		"Summary: 5 exchanges | 1 errors | avg:",
		"p50:",
		"p95:",
		"max:",
	} {
		if !strings.Contains(table, want) {
			t.Errorf("inspect output missing %q:\n%s", want, table)
		}
	}

	var inspectFlagOut bytes.Buffer
	if code := run([]string{"inspect", "--file", cassettePath}, &inspectFlagOut, &inspectErr); code != 0 {
		t.Fatalf("tapeline inspect --file exited %d: %s", code, inspectErr.String())
	}
	if inspectFlagOut.String() != table {
		t.Errorf("inspect --file output differed from positional inspect output")
	}
}

func TestRecordNoRedactFlag(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Set-Cookie", "sid=raw-cookie-val")
		w.WriteHeader(http.StatusOK)
		_, _ = io.WriteString(w, "ok")
	}))
	defer upstream.Close()

	rec, err := NewRecorder(upstream.URL, true, io.Discard)
	if err != nil {
		t.Fatalf("NewRecorder failed: %v", err)
	}
	proxySrv := httptest.NewServer(rec)
	defer proxySrv.Close()

	req, _ := http.NewRequest(http.MethodGet, proxySrv.URL+"/secret-check", nil)
	req.Header.Set("Authorization", "Bearer visible-token")
	req.Header.Set("X-Api-Key", "key-visible")
	req.Header.Set("Cookie", "c=visible")

	resp, err := proxySrv.Client().Do(req)
	if err != nil {
		t.Fatalf("request failed: %v", err)
	}
	_, _ = io.ReadAll(resp.Body)
	resp.Body.Close()

	proxySrv.Close()
	c := rec.Cassette()
	if len(c.Exchanges) != 1 {
		t.Fatalf("got %d exchanges, want 1", len(c.Exchanges))
	}
	ex := c.Exchanges[0]
	if got := ex.RequestHeaders["Authorization"]; len(got) != 1 || got[0] != "Bearer visible-token" {
		t.Errorf("Authorization = %v, want [Bearer visible-token]", got)
	}
	if got := ex.RequestHeaders["X-Api-Key"]; len(got) != 1 || got[0] != "key-visible" {
		t.Errorf("X-Api-Key = %v, want [key-visible]", got)
	}
	if got := ex.RequestHeaders["Cookie"]; len(got) != 1 || got[0] != "c=visible" {
		t.Errorf("Cookie = %v, want [c=visible]", got)
	}
	if got := ex.ResponseHeaders["Set-Cookie"]; len(got) != 1 || got[0] != "sid=raw-cookie-val" {
		t.Errorf("Set-Cookie = %v, want [sid=raw-cookie-val]", got)
	}
}

func TestCLIVersionAndHelp(t *testing.T) {
	var out, errBuf bytes.Buffer

	if code := run([]string{"version"}, &out, &errBuf); code != 0 {
		t.Fatalf("version exit = %d", code)
	}
	if strings.TrimSpace(out.String()) != "tapeline "+version {
		t.Errorf("version output = %q", out.String())
	}

	out.Reset()
	if code := run([]string{"--version"}, &out, &errBuf); code != 0 {
		t.Fatalf("--version exit = %d", code)
	}
	if strings.TrimSpace(out.String()) != "tapeline "+version {
		t.Errorf("--version output = %q", out.String())
	}

	out.Reset()
	if code := run([]string{"--help"}, &out, &errBuf); code != 0 {
		t.Fatalf("--help exit = %d", code)
	}
	if !strings.Contains(out.String(), "record") || !strings.Contains(out.String(), "replay") || !strings.Contains(out.String(), "inspect") || !strings.Contains(out.String(), "diff") || !strings.Contains(out.String(), "ui") {
		t.Errorf("--help missing subcommands:\n%s", out.String())
	}

	out.Reset()
	errBuf.Reset()
	if code := run([]string{"unknown-cmd"}, &out, &errBuf); code != 2 {
		t.Fatalf("unknown command exit = %d, want 2", code)
	}
}
