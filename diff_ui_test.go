package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"gopkg.in/yaml.v3"
)

func TestResponseSchemaDrift(t *testing.T) {
	old := `{"items":[{"price":"4","meta":{"legacy":true}},{"price":"7"}],"a.b":{"units":{}}}`
	next := `{"items":[{"price":4,"meta":{}},{"price":7,"meta":{"currency":"INR"}}],"a.b":{"units":[]}}`
	want := []schemaDrift{
		{Path: `$["a.b"].units`, Kind: "type_changed", OldType: "object", NewType: "array", Breaking: true},
		{Path: "$.items[].meta.currency", Kind: "added_key", NewType: "string"},
		{Path: "$.items[].meta.legacy", Kind: "removed_key", OldType: "boolean", Breaking: true},
		{Path: "$.items[].price", Kind: "type_changed", OldType: "string", NewType: "number", Breaking: true},
	}
	if got := compareResponseSchema(old, next); !reflect.DeepEqual(got, want) {
		t.Fatalf("schema changes = %#v, want %#v", got, want)
	}
}

func TestResponseSchemaEdgeCases(t *testing.T) {
	tests := []struct {
		name, old, next string
		want            []schemaDrift
	}{
		{"values and key order", `{"a":1,"b":null}`, `{"b":null,"a":1e500}`, nil},
		{"empty array", `{"a":[]}`, `{"a":[{"b":2}]}`, nil},
		{"reordered mixed array", `[{"x":1},null,"a"]`, `["b",{"x":3},null]`, nil},
		{"mixed array type", `[{"x":1},null]`, `[{"x":2},false]`, []schemaDrift{
			{Path: "$[]", Kind: "type_changed", OldType: "null | object", NewType: "boolean | object", Breaking: true},
		}},
		{"nested array type", `[[1]]`, `[[null]]`, []schemaDrift{
			{Path: "$[][]", Kind: "type_changed", OldType: "number", NewType: "null", Breaking: true},
		}},
		{"non-json bodies", `<html>old</html>`, `{} {}`, nil},
		{"JSON lost", `{}`, `{} {}`, []schemaDrift{
			{Path: "$", Kind: "type_changed", OldType: "object", NewType: "non-json", Breaking: true},
		}},
		{"empty response", `null`, " ", []schemaDrift{
			{Path: "$", Kind: "type_changed", OldType: "null", NewType: "empty", Breaking: true},
		}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := compareResponseSchema(tt.old, tt.next); !reflect.DeepEqual(got, tt.want) {
				t.Fatalf("schema changes = %#v, want %#v", got, tt.want)
			}
		})
	}
}

func TestCompareRouteOccurrencesAndLatency(t *testing.T) {
	route := Exchange{Method: "GET", Path: "/items", Query: "page=1", StatusCode: 200, LatencyMs: 100}
	second, otherQuery, otherMethod := route, route, route
	second.StatusCode, second.LatencyMs = 202, 60
	otherQuery.Query, otherMethod.Method = "page=2", "POST"
	changed := second
	changed.StatusCode, changed.LatencyMs = 503, 90
	old := &Cassette{Exchanges: []Exchange{route, otherQuery, second}}
	next := &Cassette{Exchanges: []Exchange{otherMethod, route, changed, route}}
	got := compareCassettes(old, next)

	pct := 50.0
	want := diffReport{Breaking: true, Changes: []routeDrift{
		{routeKey: exchangeRoute(otherQuery), Occurrence: 1, Kind: "removed"},
		{routeKey: exchangeRoute(route), Occurrence: 2, Kind: "changed",
			Status: &statusDrift{Old: 202, New: 503}, Latency: &latencyDrift{OldMs: 60, NewMs: 90, DeltaPct: &pct}},
		{routeKey: exchangeRoute(otherMethod), Occurrence: 1, Kind: "added"},
		{routeKey: exchangeRoute(route), Occurrence: 3, Kind: "added"},
	}}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("report = %#v, want %#v", got, want)
	}
}

func TestCompareLatency(t *testing.T) {
	decrease, zero := -25.0, 0.0
	for _, tt := range []struct {
		old, next float64
		pct       *float64
	}{
		{80, 60, &decrease},
		{0, 0, &zero},
		{0, 12, nil},
		{1e-300, 1e300, nil},
	} {
		want := &latencyDrift{OldMs: tt.old, NewMs: tt.next, DeltaPct: tt.pct}
		if got := compareLatency(tt.old, tt.next); !reflect.DeepEqual(got, want) {
			t.Errorf("compareLatency(%g, %g) = %#v, want %#v", tt.old, tt.next, got, want)
		}
	}
}

func writeTapelineTestCassette(t *testing.T, path string, exchanges ...Exchange) {
	t.Helper()
	data, err := yaml.Marshal(&Cassette{Version: "1", Target: "https://example.test", Exchanges: exchanges})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, data, 0600); err != nil {
		t.Fatal(err)
	}
}

func TestRunDiffGate(t *testing.T) {
	dir := t.TempDir()
	oldPath, nextPath := filepath.Join(dir, "old.yaml"), filepath.Join(dir, "new.yaml")
	old := Exchange{Method: "GET", Path: "/items", StatusCode: 200, ResponseBody: `{"price":"4"}`, LatencyMs: 20}
	writeTapelineTestCassette(t, oldPath, old)

	for _, tt := range []struct {
		name, body string
		status     int
		newRoute   bool
		fail, want bool
	}{
		{name: "status", body: old.ResponseBody, status: 204, fail: true, want: true},
		{name: "removed key", body: `{}`, status: 200, fail: true, want: true},
		{name: "type change", body: `{"price":4}`, status: 200, fail: true, want: true},
		{name: "gate off", body: `{}`, status: 200},
		{name: "added key", body: `{"price":"4","currency":"INR"}`, status: 200, fail: true},
		{name: "route changes", body: old.ResponseBody, status: 200, newRoute: true, fail: true},
		{name: "latency only", body: old.ResponseBody, status: 200, fail: true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			next := old
			next.ResponseBody, next.StatusCode, next.LatencyMs = tt.body, tt.status, 25
			if tt.newRoute {
				next.Path = "/other"
			}
			writeTapelineTestCassette(t, nextPath, next)
			args := []string{oldPath, nextPath, "--json"}
			if tt.fail {
				args = append(args, "--fail-on-drift")
			}
			var output bytes.Buffer
			err := runDiffTo(args, &output)
			if (tt.want && !errors.Is(err, errBreakingDrift)) || (!tt.want && err != nil) {
				t.Fatalf("runDiffTo error = %v, want breaking error: %v", err, tt.want)
			}
			var report diffReport
			if err := json.Unmarshal(output.Bytes(), &report); err != nil {
				t.Fatalf("report must be printed even on drift: %v", err)
			}
			breaking := tt.want || tt.name == "gate off"
			if report.Breaking != breaking || len(report.Changes) == 0 {
				t.Fatalf("unexpected diff report: %s", output.String())
			}
		})
	}

	var table bytes.Buffer
	if err := runDiffTo([]string{oldPath, nextPath}, &table); err != nil {
		t.Fatal(err)
	}
	for _, value := range []string{"ROUTE", "GET /items", "+25.00%"} {
		if !strings.Contains(table.String(), value) {
			t.Errorf("text report is missing %q: %s", value, table.String())
		}
	}
}

func TestDiffAndUIHelpAndDiffOutput(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "empty.yaml")
	writeTapelineTestCassette(t, path)
	var out, stderr bytes.Buffer
	if code := run([]string{"diff", path, path, "--json"}, &out, &stderr); code != 0 || !json.Valid(out.Bytes()) {
		t.Fatalf("diff returned %d with stdout %q and stderr %q", code, &out, &stderr)
	}
	for _, command := range []string{"diff", "ui"} {
		out.Reset()
		if code := run([]string{command, "--help"}, &out, &stderr); code != 0 || !strings.Contains(out.String(), "Usage: tapeline "+command) {
			t.Errorf("%s --help returned %d with stdout %q and stderr %q", command, code, &out, &stderr)
		}
	}
}

func TestUIEndpoints(t *testing.T) {
	dir := t.TempDir()
	oldPath, nextPath := filepath.Join(dir, "old.yaml"), filepath.Join(dir, "new.yaml")
	old := Exchange{Method: "GET", Path: "/items", StatusCode: 200, ResponseBody: `{"price":"4"}`, LatencyMs: 20}
	next := old
	next.ResponseBody, next.LatencyMs = `{"price":4}`, 30
	writeTapelineTestCassette(t, oldPath, old)
	writeTapelineTestCassette(t, nextPath, next)
	handler := newUIHandler(oldPath, nextPath)

	request := func(handler http.Handler, method, host, path string, status int) *httptest.ResponseRecorder {
		t.Helper()
		req := httptest.NewRequest(method, "http://"+host+path, nil)
		response := httptest.NewRecorder()
		handler.ServeHTTP(response, req)
		if response.Code != status {
			t.Fatalf("%s %s response = %d, want %d: %s", method, path, response.Code, status, response.Body)
		}
		if response.Header().Get("Cache-Control") != "no-store" {
			t.Errorf("%s response is cacheable", path)
		}
		return response
	}
	const local = "127.0.0.1:8788"
	page := request(handler, "GET", local, "/", http.StatusOK)
	if !strings.Contains(page.Body.String(), "Request waterfall") || !strings.Contains(page.Header().Get("Content-Type"), "text/html") {
		t.Fatal("root did not serve the embedded UI")
	}
	payload := request(handler, "GET", local, "/api/cassette", http.StatusOK)
	var cassette uiCassetteView
	if err := json.Unmarshal(payload.Body.Bytes(), &cassette); err != nil {
		t.Fatal(err)
	}
	if !cassette.Compare || cassette.Target != "https://example.test" || !reflect.DeepEqual(cassette.Exchanges, []Exchange{old}) {
		t.Fatalf("cassette response = %s", payload.Body)
	}
	readDiff := func() diffReport {
		t.Helper()
		response := request(handler, "GET", local, "/api/diff", http.StatusOK)
		if !strings.Contains(response.Header().Get("Content-Type"), "application/json") {
			t.Fatal("diff endpoint must return JSON")
		}
		var report diffReport
		if err := json.Unmarshal(response.Body.Bytes(), &report); err != nil {
			t.Fatal(err)
		}
		return report
	}
	report := readDiff()
	want := compareCassettes(&Cassette{Exchanges: []Exchange{old}}, &Cassette{Exchanges: []Exchange{next}})
	if !reflect.DeepEqual(report, want) || len(report.Changes) != 1 || report.Changes[0].Method != "GET" {
		t.Fatalf("diff endpoint = %#v, want %#v", report, want)
	}
	writeTapelineTestCassette(t, nextPath, old)
	if live := readDiff(); live.Breaking || live.Changes == nil || len(live.Changes) != 0 {
		t.Fatalf("diff did not reload the updated fixture: %#v", live)
	}

	standalone := newUIHandler(oldPath, "")
	request(standalone, "GET", local, "/api/diff", http.StatusNotFound)
	request(handler, "GET", "other.example", "/api/cassette", http.StatusForbidden)
	method := request(handler, "POST", local, "/api/cassette", http.StatusMethodNotAllowed)
	if method.Header().Get("Allow") != "GET, HEAD" {
		t.Error("method response omitted Allow")
	}
	if head := request(handler, "HEAD", local, "/api/cassette", http.StatusOK); head.Body.Len() != 0 {
		t.Error("HEAD response has a body")
	}
	if err := os.Remove(nextPath); err != nil {
		t.Fatal(err)
	}
	request(handler, "GET", local, "/api/diff", http.StatusInternalServerError)
	request(handler, "GET", local, "/api/cassette", http.StatusOK)
}
