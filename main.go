package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/signal"
	"syscall"
)

var version = "v0.2.0"

func main() {
	os.Exit(run(os.Args[1:], os.Stdout, os.Stderr))
}

func run(args []string, stdout, stderr io.Writer) int {
	if len(args) == 0 {
		printUsage(stdout)
		return 0
	}

	switch args[0] {
	case "record":
		return runRecordCLI(args[1:], stdout, stderr)
	case "replay":
		return runReplayCLI(args[1:], stdout, stderr)
	case "inspect":
		return runInspectCLI(args[1:], stdout, stderr)
	case "diff":
		if err := runDiffTo(args[1:], stdout); err != nil {
			if errors.Is(err, flag.ErrHelp) {
				fmt.Fprintln(stdout, "Usage: tapeline diff <old.yaml> <new.yaml> [--json] [--fail-on-drift]")
				return 0
			}
			fmt.Fprintf(stderr, "tapeline diff: %v\n", err)
			return 1
		}
		return 0
	case "ui":
		if err := runUI(args[1:]); err != nil {
			if errors.Is(err, flag.ErrHelp) {
				fmt.Fprintln(stdout, "Usage: tapeline ui <file.yaml> [--compare <other.yaml>] [--port 8788]")
				return 0
			}
			fmt.Fprintf(stderr, "tapeline ui: %v\n", err)
			return 1
		}
		return 0
	case "version", "--version", "-v":
		fmt.Fprintf(stdout, "tapeline %s\n", version)
		return 0
	case "help", "--help", "-h":
		printUsage(stdout)
		return 0
	default:
		fmt.Fprintf(stderr, "tapeline: unknown command %q\n\n", args[0])
		printUsage(stderr)
		return 2
	}
}

func printUsage(w io.Writer) {
	fmt.Fprintf(w, `tapeline %s: deterministic HTTP record, replay, diff, and waterfall inspect CLI

Usage:
  tapeline <command> [flags]

Commands:
  record    Proxy HTTP traffic to a target and save a deterministic YAML cassette
  replay    Serve recorded HTTP exchanges offline from a YAML cassette
  inspect   Render a terminal latency waterfall and summary stats for a cassette
  diff      Compare two cassettes for status, JSON schema, and latency drift
  ui        Launch a local loopback web UI for inspecting and diffing cassettes
  version   Print the tapeline version

Examples:
  tapeline record --target http://localhost:3000 --port 8080 --out api.yaml
  tapeline replay --cassette api.yaml --port 8080
  tapeline inspect api.yaml
  tapeline diff old.yaml new.yaml --fail-on-drift
  tapeline ui api.yaml --compare new.yaml --port 8788

Run "tapeline <command> --help" for command-specific flags.
`, version)
}

func runRecordCLI(args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("record", flag.ContinueOnError)
	fs.SetOutput(stderr)

	target := fs.String("target", "", "Upstream target URL to proxy (required, e.g. http://localhost:3000)")
	port := fs.Int("port", 8080, "Local port to listen on")
	out := fs.String("out", "cassette.yaml", "Output YAML cassette file path")
	noRedact := fs.Bool("no-redact", false, "Disable default redaction of Authorization, Cookie, Set-Cookie, and X-Api-Key headers")

	fs.Usage = func() {
		fmt.Fprintf(stderr, "Usage: tapeline record --target <url> [--port 8080] [--out cassette.yaml] [--no-redact]\n\nFlags:\n")
		fs.PrintDefaults()
	}

	if err := fs.Parse(args); err != nil {
		if err == flag.ErrHelp {
			return 0
		}
		return 2
	}

	if *target == "" {
		fmt.Fprintln(stderr, "tapeline record: --target is required")
		fs.Usage()
		return 2
	}
	if *port < 0 || *port > 65535 {
		fmt.Fprintf(stderr, "tapeline record: invalid port %d\n", *port)
		return 2
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	if err := RunRecord(ctx, RecordConfig{
		Target:   *target,
		Port:     *port,
		OutPath:  *out,
		NoRedact: *noRedact,
		Out:      stdout,
	}); err != nil {
		fmt.Fprintf(stderr, "tapeline record: %v\n", err)
		return 1
	}
	return 0
}

func runReplayCLI(args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("replay", flag.ContinueOnError)
	fs.SetOutput(stderr)

	cassettePath := fs.String("cassette", "", "Path to YAML cassette file (required)")
	port := fs.Int("port", 8080, "Local port to listen on")

	fs.Usage = func() {
		fmt.Fprintf(stderr, "Usage: tapeline replay --cassette <file.yaml> [--port 8080]\n\nFlags:\n")
		fs.PrintDefaults()
	}

	if err := fs.Parse(args); err != nil {
		if err == flag.ErrHelp {
			return 0
		}
		return 2
	}

	if *cassettePath == "" {
		fmt.Fprintln(stderr, "tapeline replay: --cassette is required")
		fs.Usage()
		return 2
	}
	if *port < 0 || *port > 65535 {
		fmt.Fprintf(stderr, "tapeline replay: invalid port %d\n", *port)
		return 2
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	if err := RunReplay(ctx, ReplayConfig{
		CassettePath: *cassettePath,
		Port:         *port,
		Out:          stdout,
	}); err != nil {
		fmt.Fprintf(stderr, "tapeline replay: %v\n", err)
		return 1
	}
	return 0
}

func runInspectCLI(args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("inspect", flag.ContinueOnError)
	fs.SetOutput(stderr)

	fileFlag := fs.String("file", "", "Path to YAML cassette file")

	fs.Usage = func() {
		fmt.Fprintf(stderr, "Usage: tapeline inspect <file.yaml>\n       tapeline inspect --file <file.yaml>\n\nFlags:\n")
		fs.PrintDefaults()
	}

	if err := fs.Parse(args); err != nil {
		if err == flag.ErrHelp {
			return 0
		}
		return 2
	}

	path := *fileFlag
	if path == "" && fs.NArg() > 0 {
		path = fs.Arg(0)
	}
	if path == "" {
		fmt.Fprintln(stderr, "tapeline inspect: cassette file path is required")
		fs.Usage()
		return 2
	}

	cassette, err := ReadCassette(path)
	if err != nil {
		fmt.Fprintf(stderr, "tapeline inspect: %v\n", err)
		return 1
	}

	if err := Inspect(stdout, cassette, path); err != nil {
		fmt.Fprintf(stderr, "tapeline inspect: %v\n", err)
		return 1
	}
	return 0
}
