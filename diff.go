package main

import (
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"math"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"text/tabwriter"
)

var errBreakingDrift = errors.New("breaking status or response schema drift detected")

type routeKey struct {
	Method string `json:"method"`
	Path   string `json:"path"`
	Query  string `json:"query,omitempty"`
}

func exchangeRoute(e Exchange) routeKey {
	return routeKey{Method: e.Method, Path: e.endpointPath(), Query: e.Query}
}

func (r routeKey) label() string {
	if r.Query != "" {
		return r.Method + " " + r.Path + "?" + r.Query
	}
	return r.Method + " " + r.Path
}

type diffReport struct {
	Breaking bool         `json:"breaking"`
	Changes  []routeDrift `json:"changes"`
}

type routeDrift struct {
	routeKey
	Occurrence int           `json:"occurrence"`
	Kind       string        `json:"kind"`
	Status     *statusDrift  `json:"status,omitempty"`
	Schema     []schemaDrift `json:"schema,omitempty"`
	Latency    *latencyDrift `json:"latency,omitempty"`
}

type statusDrift struct {
	Old int `json:"old"`
	New int `json:"new"`
}

type schemaDrift struct {
	Path     string `json:"path"`
	Kind     string `json:"kind"`
	OldType  string `json:"oldType,omitempty"`
	NewType  string `json:"newType,omitempty"`
	Breaking bool   `json:"breaking"`
}

type latencyDrift struct {
	OldMs    float64  `json:"oldMs"`
	NewMs    float64  `json:"newMs"`
	DeltaPct *float64 `json:"deltaPct"`
}

func compareCassettes(old, next *Cassette) diffReport {
	report := diffReport{Changes: make([]routeDrift, 0)}
	newRoutes := make(map[routeKey][]*Exchange)
	for i := range next.Exchanges {
		e := &next.Exchanges[i]
		key := exchangeRoute(*e)
		newRoutes[key] = append(newRoutes[key], e)
	}

	oldCounts := make(map[routeKey]int)
	for _, previous := range old.Exchanges {
		key := exchangeRoute(previous)
		oldCounts[key]++
		n := oldCounts[key]
		change := routeDrift{routeKey: key, Occurrence: n, Kind: "removed"}
		if n <= len(newRoutes[key]) {
			current := newRoutes[key][n-1]
			change.Kind = "changed"
			if previous.StatusCode != current.StatusCode {
				change.Status = &statusDrift{Old: previous.StatusCode, New: current.StatusCode}
				report.Breaking = true
			}
			change.Schema = compareResponseSchema(previous.ResponseBody, current.ResponseBody)
			for _, drift := range change.Schema {
				report.Breaking = report.Breaking || drift.Breaking
			}
			if change.Status == nil && len(change.Schema) == 0 && previous.LatencyMs == current.LatencyMs {
				continue
			}
			change.Latency = compareLatency(previous.LatencyMs, current.LatencyMs)
		}
		report.Changes = append(report.Changes, change)
	}

	newCounts := make(map[routeKey]int)
	for _, current := range next.Exchanges {
		key := exchangeRoute(current)
		newCounts[key]++
		if n := newCounts[key]; n > oldCounts[key] {
			report.Changes = append(report.Changes, routeDrift{routeKey: key, Occurrence: n, Kind: "added"})
		}
	}
	return report
}

func compareLatency(oldMs, newMs float64) *latencyDrift {
	change := &latencyDrift{OldMs: oldMs, NewMs: newMs}
	switch {
	case oldMs == newMs:
		zero := 0.0
		change.DeltaPct = &zero
	case oldMs > 0:
		pct := (newMs - oldMs) / oldMs * 100
		if !math.IsInf(pct, 0) {
			change.DeltaPct = &pct
		}
	}
	return change
}

type jsonShape struct {
	types  map[string]struct{}
	fields map[string]*jsonShape
	items  *jsonShape
}

func (s *jsonShape) observe(value any) {
	if s.types == nil {
		s.types = make(map[string]struct{})
	}
	switch v := value.(type) {
	case map[string]any:
		s.types["object"] = struct{}{}
		if s.fields == nil {
			s.fields = make(map[string]*jsonShape)
		}
		for key, item := range v {
			if s.fields[key] == nil {
				s.fields[key] = &jsonShape{}
			}
			s.fields[key].observe(item)
		}
	case []any:
		s.types["array"] = struct{}{}
		if len(v) > 0 && s.items == nil {
			s.items = &jsonShape{}
		}
		for _, item := range v {
			s.items.observe(item)
		}
	case json.Number:
		s.types["number"] = struct{}{}
	case string:
		s.types["string"] = struct{}{}
	case bool:
		s.types["boolean"] = struct{}{}
	case nil:
		s.types["null"] = struct{}{}
	}
}

func (s *jsonShape) typeLabel() string {
	types := make([]string, 0, len(s.types))
	for name := range s.types {
		types = append(types, name)
	}
	sort.Strings(types)
	return strings.Join(types, " | ")
}

func decodeResponseShape(body string) (*jsonShape, string) {
	if strings.TrimSpace(body) == "" {
		return nil, "empty"
	}
	decoder := json.NewDecoder(strings.NewReader(body))
	decoder.UseNumber()
	var value, extra any
	if decoder.Decode(&value) != nil || decoder.Decode(&extra) != io.EOF {
		return nil, "non-json"
	}
	shape := &jsonShape{}
	shape.observe(value)
	return shape, shape.typeLabel()
}

func compareResponseSchema(oldBody, newBody string) []schemaDrift {
	if oldBody == newBody {
		return nil
	}
	old, oldType := decodeResponseShape(oldBody)
	next, newType := decodeResponseShape(newBody)
	switch {
	case old == nil && next == nil:
		return nil
	case old == nil || next == nil:
		return []schemaDrift{{Path: "$", Kind: "type_changed", OldType: oldType, NewType: newType, Breaking: true}}
	default:
		var changes []schemaDrift
		compareShapes("$", old, next, &changes)
		return changes
	}
}

var jsonPathIdentifier = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*$`)

func jsonFieldPath(parent, key string) string {
	if jsonPathIdentifier.MatchString(key) {
		return parent + "." + key
	}
	quoted, _ := json.Marshal(key)
	return parent + "[" + string(quoted) + "]"
}

func compareShapes(path string, old, next *jsonShape, changes *[]schemaDrift) {
	oldType, newType := old.typeLabel(), next.typeLabel()
	if oldType != newType {
		*changes = append(*changes, schemaDrift{Path: path, Kind: "type_changed", OldType: oldType, NewType: newType, Breaking: true})
	}

	// A container can be compared only when both sides observed its type.
	if old.fields != nil && next.fields != nil {
		keys := make([]string, 0, len(old.fields)+len(next.fields))
		for key := range old.fields {
			keys = append(keys, key)
		}
		for key := range next.fields {
			if old.fields[key] == nil {
				keys = append(keys, key)
			}
		}
		sort.Strings(keys)
		for _, key := range keys {
			field := jsonFieldPath(path, key)
			before, after := old.fields[key], next.fields[key]
			switch {
			case before == nil:
				*changes = append(*changes, schemaDrift{Path: field, Kind: "added_key", NewType: after.typeLabel()})
			case after == nil:
				*changes = append(*changes, schemaDrift{Path: field, Kind: "removed_key", OldType: before.typeLabel(), Breaking: true})
			default:
				compareShapes(field, before, after, changes)
			}
		}
	}
	// An empty array gives no evidence about the element schema.
	if old.items != nil && next.items != nil {
		compareShapes(path+"[]", old.items, next.items, changes)
	}
}

func runDiffTo(args []string, out io.Writer) error {
	flags := flag.NewFlagSet("diff", flag.ContinueOnError)
	flags.SetOutput(io.Discard)
	asJSON := flags.Bool("json", false, "print JSON")
	fail := flags.Bool("fail-on-drift", false, "fail on breaking drift")
	paths, err := parseTapelineFlags(flags, args)
	if err != nil {
		return err
	}
	if len(paths) != 2 {
		return errors.New("usage: tapeline diff <old.yaml> <new.yaml> [--json] [--fail-on-drift]")
	}
	old, err := loadTapelineCassette(paths[0])
	if err != nil {
		return err
	}
	next, err := loadTapelineCassette(paths[1])
	if err != nil {
		return err
	}
	report := compareCassettes(old, next)
	if *asJSON {
		encoder := json.NewEncoder(out)
		encoder.SetIndent("", "  ")
		err = encoder.Encode(report)
	} else {
		err = writeDiffTable(out, report)
	}
	if err != nil {
		return fmt.Errorf("write diff report: %w", err)
	}
	if *fail && report.Breaking {
		return errBreakingDrift
	}
	return nil
}

func writeDiffTable(out io.Writer, report diffReport) error {
	if len(report.Changes) == 0 {
		_, err := fmt.Fprintln(out, "No drift detected.")
		return err
	}
	table := tabwriter.NewWriter(out, 0, 4, 2, ' ', 0)
	if _, err := fmt.Fprintln(table, "CHANGE\tROUTE\t#\tSTATUS\tOLD MS\tNEW MS\tDELTA\tSCHEMA"); err != nil {
		return err
	}
	for _, c := range report.Changes {
		status, oldMs, newMs, delta := "-", "-", "-", "-"
		if c.Status != nil {
			status = fmt.Sprintf("%d -> %d", c.Status.Old, c.Status.New)
		}
		if l := c.Latency; l != nil {
			oldMs, newMs = fmt.Sprintf("%.3f", l.OldMs), fmt.Sprintf("%.3f", l.NewMs)
			delta = "n/a"
			if l.DeltaPct != nil {
				delta = fmt.Sprintf("%+.2f%%", *l.DeltaPct)
			}
		}
		route := strconv.QuoteToGraphic(c.label())
		if _, err := fmt.Fprintf(table, "%s\t%s\t%d\t%s\t%s\t%s\t%s\t\n", c.Kind, route[1:len(route)-1], c.Occurrence, status, oldMs, newMs, delta); err != nil {
			return err
		}
		for _, s := range c.Schema {
			detail := s.OldType + " -> " + s.NewType
			switch s.Kind {
			case "added_key":
				detail = s.NewType
			case "removed_key":
				detail = s.OldType
			}
			if _, err := fmt.Fprintf(table, "\t\t\t\t\t\t\t%s %s (%s)\n", s.Kind, s.Path, detail); err != nil {
				return err
			}
		}
	}
	return table.Flush()
}

func loadTapelineCassette(path string) (*Cassette, error) {
	cassette, err := LoadCassette(path)
	if err != nil {
		return nil, fmt.Errorf("load cassette %q: %w", path, err)
	}
	for i, e := range cassette.Exchanges {
		if e.LatencyMs < 0 || math.IsNaN(e.LatencyMs) || math.IsInf(e.LatencyMs, 0) {
			return nil, fmt.Errorf("cassette %q exchange %d: latency_ms must be finite and nonnegative", path, i+1)
		}
	}
	return cassette, nil
}

// flag stops at the first positional argument. Gather options first so the
// documented path-first commands also accept interspersed flags.
func parseTapelineFlags(flags *flag.FlagSet, args []string) ([]string, error) {
	var options, paths []string
	for i := 0; i < len(args); i++ {
		arg := args[i]
		if arg == "--" {
			paths = append(paths, args[i+1:]...)
			break
		}
		if arg == "-" || !strings.HasPrefix(arg, "-") {
			paths = append(paths, arg)
			continue
		}
		name, _, explicit := strings.Cut(strings.TrimPrefix(strings.TrimPrefix(arg, "-"), "-"), "=")
		option := flags.Lookup(name)
		if option == nil && (name == "help" || name == "h") {
			return nil, flag.ErrHelp
		}
		if option == nil {
			return nil, fmt.Errorf("%s: unknown option %q", flags.Name(), arg)
		}
		options = append(options, arg)
		if b, ok := option.Value.(interface{ IsBoolFlag() bool }); explicit || (ok && b.IsBoolFlag()) {
			continue
		}
		i++
		if i == len(args) {
			return nil, fmt.Errorf("%s: %s requires a value", flags.Name(), arg)
		}
		options = append(options, args[i])
	}
	return paths, flags.Parse(options)
}
