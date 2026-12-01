package main

import (
	"fmt"
	"io"
	"math"
	"sort"
	"strings"
	"text/tabwriter"
)

const waterfallBarWidth = 20

// Inspect writes a formatted ASCII latency waterfall table and summary metrics for a Cassette.
func Inspect(w io.Writer, c *Cassette, sourceName string) error {
	if c == nil {
		return fmt.Errorf("cassette is nil")
	}

	if sourceName != "" {
		fmt.Fprintf(w, "Cassette: %s\n", sourceName)
	}
	if c.Target != "" {
		fmt.Fprintf(w, "Target:   %s\n", c.Target)
	}
	if c.RecordedAt != "" {
		fmt.Fprintf(w, "Recorded: %s\n", c.RecordedAt)
	}
	fmt.Fprintln(w)

	if len(c.Exchanges) == 0 {
		fmt.Fprintln(w, "No recorded exchanges in cassette.")
		return nil
	}

	maxLatency := 0.0
	totalLatency := 0.0
	latencies := make([]float64, 0, len(c.Exchanges))
	errorCount := 0

	for _, ex := range c.Exchanges {
		if ex.LatencyMs > maxLatency {
			maxLatency = ex.LatencyMs
		}
		totalLatency += ex.LatencyMs
		latencies = append(latencies, ex.LatencyMs)
		if ex.StatusCode >= 400 {
			errorCount++
		}
	}

	tw := tabwriter.NewWriter(w, 0, 2, 2, ' ', 0)
	fmt.Fprintln(tw, "#\tMETHOD\tPATH\tSTATUS\tLATENCY (ms)\tSIZE (bytes)\tWATERFALL")

	for i, ex := range c.Exchanges {
		endpoint := formatEndpoint(ex.endpointPath(), ex.Query)
		sizeBytes := len(ex.ResponseBody)
		bar := renderLatencyBar(ex.LatencyMs, maxLatency, waterfallBarWidth)
		fmt.Fprintf(tw, "%d\t%s\t%s\t%d\t%.1f\t%d\t%s\n",
			i+1,
			ex.Method,
			endpoint,
			ex.StatusCode,
			ex.LatencyMs,
			sizeBytes,
			bar,
		)
	}
	if err := tw.Flush(); err != nil {
		return fmt.Errorf("flush waterfall table: %w", err)
	}

	sort.Float64s(latencies)
	avgLatency := totalLatency / float64(len(c.Exchanges))
	p50 := percentile(latencies, 50)
	p95 := percentile(latencies, 95)
	maxVal := latencies[len(latencies)-1]

	fmt.Fprintln(w)
	fmt.Fprintf(w, "Summary: %d exchanges | %d errors | avg: %.1fms | p50: %.1fms | p95: %.1fms | max: %.1fms\n",
		len(c.Exchanges), errorCount, avgLatency, p50, p95, maxVal)
	return nil
}

func renderLatencyBar(latencyMs, maxLatencyMs float64, width int) string {
	if width <= 0 {
		return ""
	}
	filled := 0
	if maxLatencyMs > 0 && latencyMs > 0 {
		ratio := latencyMs / maxLatencyMs
		filled = int(math.Round(ratio * float64(width)))
		if filled < 1 {
			filled = 1
		}
		if filled > width {
			filled = width
		}
	}
	return "[" + strings.Repeat("#", filled) + strings.Repeat(".", width-filled) + "]"
}

func percentile(sorted []float64, p float64) float64 {
	if len(sorted) == 0 {
		return 0
	}
	if len(sorted) == 1 {
		return sorted[0]
	}
	rank := (p / 100.0) * float64(len(sorted)-1)
	lower := int(math.Floor(rank))
	upper := int(math.Ceil(rank))
	if lower == upper {
		return sorted[lower]
	}
	weight := rank - float64(lower)
	return sorted[lower] + weight*(sorted[upper]-sorted[lower])
}
