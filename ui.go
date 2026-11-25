package main

import (
	"context"
	_ "embed"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"os/signal"
	"strconv"
	"strings"
	"syscall"
	"time"
)

//go:embed ui.html
var tapelineHTML []byte

type uiCassetteView struct {
	*Cassette
	Compare bool `json:"compare"`
}

type uiAPIError struct {
	Error string `json:"error"`
}

func runUI(args []string) error {
	flags := flag.NewFlagSet("ui", flag.ContinueOnError)
	flags.SetOutput(io.Discard)
	compare := flags.String("compare", "", "comparison cassette")
	port := flags.Int("port", 8788, "loopback HTTP port")
	paths, err := parseTapelineFlags(flags, args)
	if err != nil {
		return err
	}
	if len(paths) != 1 {
		return errors.New("usage: tapeline ui <file.yaml> [--compare <other.yaml>] [--port 8788]")
	}
	if *port < 1 || *port > 65535 {
		return errors.New("ui: port must be between 1 and 65535")
	}
	if _, err := loadTapelineCassette(paths[0]); err != nil {
		return err
	}
	if *compare != "" {
		if _, err := loadTapelineCassette(*compare); err != nil {
			return err
		}
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	listener, err := net.Listen("tcp4", net.JoinHostPort("127.0.0.1", strconv.Itoa(*port)))
	if err != nil {
		return fmt.Errorf("start tapeline UI: %w", err)
	}
	defer listener.Close()

	server := &http.Server{
		Handler:           newUIHandler(paths[0], *compare),
		ReadHeaderTimeout: 5 * time.Second,
		ReadTimeout:       10 * time.Second,
		WriteTimeout:      30 * time.Second,
		IdleTimeout:       30 * time.Second,
	}
	fmt.Fprintln(os.Stdout, "Tapeline UI: http://"+listener.Addr().String())

	served := make(chan error, 1)
	go func() { served <- server.Serve(listener) }()
	select {
	case err := <-served:
		if !errors.Is(err, http.ErrServerClosed) {
			return fmt.Errorf("serve tapeline UI: %w", err)
		}
		return nil
	case <-ctx.Done():
		stop()
		deadline, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		if err := server.Shutdown(deadline); err != nil {
			_ = server.Close()
			return fmt.Errorf("shut down tapeline UI: %w", err)
		}
		return nil
	}
}

func newUIHandler(path, comparePath string) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		w.Header().Set("X-Content-Type-Options", "nosniff")
		w.Header().Set("Content-Security-Policy", "default-src 'none'; script-src 'unsafe-inline'; style-src 'unsafe-inline'; connect-src 'self'; base-uri 'none'; frame-ancestors 'none'; form-action 'none'")

		// Reject requests addressed to arbitrary domains, even on loopback.
		host := r.Host
		if name, _, err := net.SplitHostPort(host); err == nil {
			host = name
		}
		if host != "127.0.0.1" && !strings.EqualFold(host, "localhost") {
			writeUIJSON(w, r, http.StatusForbidden, uiAPIError{Error: "use the loopback UI address"})
			return
		}
		if r.Method != http.MethodGet && r.Method != http.MethodHead {
			w.Header().Set("Allow", "GET, HEAD")
			writeUIJSON(w, r, http.StatusMethodNotAllowed, uiAPIError{Error: "method not allowed"})
			return
		}

		switch r.URL.Path {
		case "/":
			w.Header().Set("Content-Type", "text/html; charset=utf-8")
			if r.Method == http.MethodGet {
				_, _ = w.Write(tapelineHTML)
			}
		case "/api/cassette":
			cassette, err := loadTapelineCassette(path)
			if err != nil {
				writeUIJSON(w, r, http.StatusInternalServerError, uiAPIError{Error: err.Error()})
				return
			}
			writeUIJSON(w, r, http.StatusOK, uiCassetteView{Cassette: cassette, Compare: comparePath != ""})
		case "/api/diff":
			if comparePath == "" {
				writeUIJSON(w, r, http.StatusNotFound, uiAPIError{Error: "no comparison cassette configured"})
				return
			}
			old, err := loadTapelineCassette(path)
			if err != nil {
				writeUIJSON(w, r, http.StatusInternalServerError, uiAPIError{Error: err.Error()})
				return
			}
			next, err := loadTapelineCassette(comparePath)
			if err != nil {
				writeUIJSON(w, r, http.StatusInternalServerError, uiAPIError{Error: err.Error()})
				return
			}
			writeUIJSON(w, r, http.StatusOK, compareCassettes(old, next))
		default:
			writeUIJSON(w, r, http.StatusNotFound, uiAPIError{Error: "not found"})
		}
	})
}

func writeUIJSON(w http.ResponseWriter, r *http.Request, status int, data any) {
	payload, err := json.Marshal(data)
	if err != nil {
		status = http.StatusInternalServerError
		payload = []byte(`{"error":"cannot encode response"}`)
	}
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(status)
	if r.Method != http.MethodHead {
		_, _ = w.Write(append(payload, '\n'))
	}
}
