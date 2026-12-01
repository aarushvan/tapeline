package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"net/url"
	"os"
	"strings"
	"sync"
	"time"
)

// ReplayConfig configures the CLI offline replay server.
type ReplayConfig struct {
	CassettePath string
	Port         int
	Out          io.Writer
}

type replayKey struct {
	Method string
	Path   string
	Query  string
}

type replayMissPayload struct {
	Error    string `json:"error"`
	Message  string `json:"message"`
	Method   string `json:"method"`
	Path     string `json:"path"`
	Query    string `json:"query,omitempty"`
	Cassette string `json:"cassette,omitempty"`
}

// Replayer is a strict offline HTTP server that deterministically serves
// exchanges recorded in a Cassette.
type Replayer struct {
	cassetteName string
	logger       *log.Logger

	mu       sync.Mutex
	index    map[replayKey][]Exchange
	counters map[replayKey]int
}

// NewReplayer indexes a loaded Cassette for deterministic sequential replay.
func NewReplayer(c *Cassette, cassetteName string, out io.Writer) (*Replayer, error) {
	if c == nil {
		return nil, fmt.Errorf("cassette is nil")
	}
	if out == nil {
		out = io.Discard
	}

	idx := make(map[replayKey][]Exchange)
	for i, ex := range c.Exchanges {
		if ex.StatusCode != 0 && (ex.StatusCode < 200 || ex.StatusCode > 599) {
			return nil, fmt.Errorf("exchange %d: invalid replay status %d", i+1, ex.StatusCode)
		}
		path := ex.EscapedPath
		if path == "" {
			path = (&url.URL{Path: ex.Path}).EscapedPath()
		}
		key := replayKey{
			Method: strings.ToUpper(ex.Method),
			Path:   path,
			Query:  canonicalQuery(ex.Query),
		}
		ex.ResponseHeaders = replayHeaders(ex.ResponseHeaders, key.Method, ex.StatusCode)
		idx[key] = append(idx[key], ex)
	}

	return &Replayer{
		cassetteName: cassetteName,
		logger:       log.New(out, "", 0),
		index:        idx,
		counters:     make(map[replayKey]int),
	}, nil
}

// ServeHTTP matches incoming requests by method, path, and canonical query string.
// Multiple recordings for the same key are served in recorded sequence (cycling once exhausted).
// Unmatched requests receive a 404 JSON diagnostic response.
func (rep *Replayer) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	key := replayKey{
		Method: strings.ToUpper(r.Method),
		Path:   r.URL.EscapedPath(),
		Query:  canonicalQuery(r.URL.RawQuery),
	}

	rep.mu.Lock()
	matches := rep.index[key]
	var ex Exchange
	found := false
	if len(matches) > 0 {
		pos := rep.counters[key]
		ex = matches[pos]
		rep.counters[key] = (pos + 1) % len(matches)
		found = true
	}
	rep.mu.Unlock()

	endpoint := formatEndpoint(key.Path, r.URL.RawQuery)

	if !found {
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("X-Tapeline-Replay", "miss")
		w.WriteHeader(http.StatusNotFound)

		payload := replayMissPayload{
			Error:    "tapeline_replay_miss",
			Message:  "no recorded exchange matches this request",
			Method:   r.Method,
			Path:     r.URL.Path,
			Query:    r.URL.RawQuery,
			Cassette: rep.cassetteName,
		}
		_ = json.NewEncoder(w).Encode(payload)

		rep.logger.Printf("MISS %s %s -> 404", r.Method, endpoint)
		return
	}

	for k, vals := range ex.ResponseHeaders {
		for _, v := range vals {
			w.Header().Add(k, v)
		}
	}
	w.Header().Set("X-Tapeline-Replay", "hit")

	status := ex.StatusCode
	if status == 0 {
		status = http.StatusOK
	}
	w.WriteHeader(status)
	if r.Method != http.MethodHead && status != http.StatusNoContent &&
		status != http.StatusNotModified && ex.ResponseBody != "" {
		_, _ = io.WriteString(w, ex.ResponseBody)
	}

	rep.logger.Printf("HIT  %s %s -> %d (recorded %.1fms)", r.Method, endpoint, status, ex.LatencyMs)
}

func replayHeaders(headers Headers, method string, status int) Headers {
	connectionHeaders := make(map[string]bool)
	for name, values := range headers {
		if strings.EqualFold(name, "Connection") {
			for _, value := range values {
				for _, token := range strings.Split(value, ",") {
					connectionHeaders[strings.ToLower(strings.TrimSpace(token))] = true
				}
			}
		}
	}
	out := make(Headers, len(headers))
	for name, values := range headers {
		lower := strings.ToLower(name)
		if connectionHeaders[lower] {
			continue
		}
		switch lower {
		case "connection", "proxy-connection", "keep-alive", "proxy-authenticate",
			"proxy-authorization", "te", "trailer", "transfer-encoding", "upgrade":
			continue
		case "content-length":
			if method != http.MethodHead && status != http.StatusNotModified {
				continue
			}
		}
		out[name] = append([]string(nil), values...)
	}
	return out
}

func canonicalQuery(raw string) string {
	if raw == "" {
		return ""
	}
	vals, err := url.ParseQuery(raw)
	if err != nil {
		return raw
	}
	return vals.Encode()
}

// RunReplay loads a cassette from disk and runs the offline replay server until ctx is cancelled.
func RunReplay(ctx context.Context, cfg ReplayConfig) error {
	out := cfg.Out
	if out == nil {
		out = os.Stdout
	}

	c, err := ReadCassette(cfg.CassettePath)
	if err != nil {
		return err
	}

	rep, err := NewReplayer(c, cfg.CassettePath, out)
	if err != nil {
		return err
	}

	addr := fmt.Sprintf(":%d", cfg.Port)
	ln, err := net.Listen("tcp", addr)
	if err != nil {
		return fmt.Errorf("listen on %s: %w", addr, err)
	}

	srv := &http.Server{
		Handler:           rep,
		ReadHeaderTimeout: 10 * time.Second,
	}

	fmt.Fprintf(out, "tapeline replay listening on http://localhost:%d (cassette: %s, exchanges: %d)\n",
		ln.Addr().(*net.TCPAddr).Port, cfg.CassettePath, len(c.Exchanges))

	errCh := make(chan error, 1)
	go func() {
		if err := srv.Serve(ln); err != nil && !errors.Is(err, http.ErrServerClosed) {
			errCh <- err
		}
		close(errCh)
	}()

	select {
	case err := <-errCh:
		if err != nil {
			return fmt.Errorf("replay server error: %w", err)
		}
	case <-ctx.Done():
	}

	shutdownCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := srv.Shutdown(shutdownCtx); err != nil {
		_ = srv.Close()
		return fmt.Errorf("shut down replay server: %w", err)
	}

	fmt.Fprintln(out, "tapeline replay stopped")
	return nil
}
