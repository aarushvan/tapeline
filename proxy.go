package main

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"log"
	"math"
	"net"
	"net/http"
	"net/http/httputil"
	"net/url"
	"os"
	"sync"
	"time"
)

// RecordConfig configures the CLI recording proxy server.
type RecordConfig struct {
	Target   string
	Port     int
	OutPath  string
	NoRedact bool
	Out      io.Writer
}

type captureContextKey struct{}

type responseCapture struct {
	statusCode  int
	respHeaders http.Header
	body        *recordedBody
	errorBody   string
}

type recordedBody struct {
	io.ReadCloser
	data     bytes.Buffer
	complete bool
}

func (body *recordedBody) Read(p []byte) (int, error) {
	n, err := body.ReadCloser.Read(p)
	_, _ = body.data.Write(p[:n])
	if err == io.EOF {
		body.complete = true
	}
	return n, err
}

// Recorder is a thread-safe HTTP reverse proxy handler that captures exchanges
// into an in-memory cassette and logs each proxied request in real time.
type Recorder struct {
	target     *url.URL
	noRedact   bool
	logger     *log.Logger
	recordedAt time.Time
	proxy      *httputil.ReverseProxy

	mu        sync.Mutex
	exchanges []Exchange
}

// NewRecorder constructs a Recorder targeting the given upstream URL.
func NewRecorder(targetRaw string, noRedact bool, out io.Writer) (*Recorder, error) {
	parsed, err := url.Parse(targetRaw)
	if err != nil {
		return nil, fmt.Errorf("parse target URL %q: %w", targetRaw, err)
	}
	if parsed.Scheme != "http" && parsed.Scheme != "https" {
		return nil, fmt.Errorf("target URL %q must use http or https scheme", targetRaw)
	}
	if parsed.Host == "" {
		return nil, fmt.Errorf("target URL %q must include a host", targetRaw)
	}
	if out == nil {
		out = io.Discard
	}

	rec := &Recorder{
		target:     parsed,
		noRedact:   noRedact,
		logger:     log.New(out, "", 0),
		recordedAt: time.Now().UTC(),
		exchanges:  []Exchange{},
	}

	rec.proxy = &httputil.ReverseProxy{
		Rewrite: func(pr *httputil.ProxyRequest) {
			pr.SetURL(parsed)
			pr.Out.Host = parsed.Host
		},
		ModifyResponse: func(resp *http.Response) error {
			// ReverseProxy needs the original bidirectional body for upgrades.
			if resp.StatusCode == http.StatusSwitchingProtocols {
				return nil
			}

			if capture, ok := resp.Request.Context().Value(captureContextKey{}).(*responseCapture); ok {
				capture.statusCode = resp.StatusCode
				capture.respHeaders = resp.Header.Clone()
				if resp.Body != nil {
					capture.body = &recordedBody{ReadCloser: resp.Body}
					resp.Body = capture.body
				}
			}
			return nil
		},
		ErrorHandler: func(w http.ResponseWriter, r *http.Request, err error) {
			msg := fmt.Sprintf("tapeline upstream error: %v", err)
			if capVal, ok := r.Context().Value(captureContextKey{}).(*responseCapture); ok && capVal != nil {
				capVal.statusCode = http.StatusBadGateway
				capVal.respHeaders = http.Header{"Content-Type": []string{"text/plain; charset=utf-8"}}
				capVal.errorBody = msg
			}
			w.Header().Set("Content-Type", "text/plain; charset=utf-8")
			w.WriteHeader(http.StatusBadGateway)
			_, _ = io.WriteString(w, msg)
		},
	}

	return rec, nil
}

// ServeHTTP forwards the incoming request to the upstream target, captures the
// request and response safely, and emits a 1-line summary log.
func (rec *Recorder) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	start := time.Now().UTC()
	method := r.Method
	path := r.URL.Path
	escapedPath := r.URL.EscapedPath()
	if escapedPath == (&url.URL{Path: path}).EscapedPath() {
		escapedPath = ""
	}
	query := r.URL.RawQuery
	reqHeaders := r.Header.Clone()

	var reqBodyBytes []byte
	if r.Body != nil {
		var err error
		reqBodyBytes, err = io.ReadAll(r.Body)
		if err != nil {
			http.Error(w, "failed to read request body", http.StatusBadRequest)
			return
		}
		_ = r.Body.Close()
		r.Body = io.NopCloser(bytes.NewReader(reqBodyBytes))
	}

	capState := &responseCapture{}
	reqWithCap := r.WithContext(context.WithValue(r.Context(), captureContextKey{}, capState))

	rec.proxy.ServeHTTP(w, reqWithCap)

	elapsedMs := float64(time.Since(start).Microseconds()) / 1000.0
	roundedMs := math.Round(elapsedMs*100) / 100

	if capState.statusCode == 0 || (capState.body != nil && !capState.body.complete) {
		return
	}

	responseBody := capState.errorBody
	if capState.body != nil {
		responseBody = capState.body.data.String()
	}
	redact := !rec.noRedact
	ex := Exchange{
		Timestamp:       start.Format(time.RFC3339Nano),
		Method:          method,
		Path:            path,
		EscapedPath:     escapedPath,
		Query:           query,
		RequestHeaders:  CloneHeaders(reqHeaders, redact),
		RequestBody:     string(reqBodyBytes),
		StatusCode:      capState.statusCode,
		ResponseHeaders: CloneHeaders(capState.respHeaders, redact),
		ResponseBody:    responseBody,
		LatencyMs:       roundedMs,
	}

	rec.mu.Lock()
	rec.exchanges = append(rec.exchanges, ex)
	rec.mu.Unlock()

	rec.logger.Printf("%s %s -> %d (%.1fms)", method, formatEndpoint(ex.endpointPath(), query), capState.statusCode, elapsedMs)
}

// Cassette returns a snapshot of all recorded exchanges.
func (rec *Recorder) Cassette() *Cassette {
	rec.mu.Lock()
	defer rec.mu.Unlock()

	exchangesCopy := make([]Exchange, len(rec.exchanges))
	for i, ex := range rec.exchanges {
		ex.RequestHeaders = CloneHeaders(http.Header(ex.RequestHeaders), false)
		ex.ResponseHeaders = CloneHeaders(http.Header(ex.ResponseHeaders), false)
		exchangesCopy[i] = ex
	}

	return &Cassette{
		Version:    CassetteSchemaVersion,
		Target:     rec.target.String(),
		RecordedAt: rec.recordedAt.Format(time.RFC3339),
		Exchanges:  exchangesCopy,
	}
}

// Save writes the current cassette snapshot to path.
func (rec *Recorder) Save(path string) error {
	return WriteCassette(path, rec.Cassette())
}

// RunRecord starts the HTTP recording proxy and writes the cassette upon context cancellation.
func RunRecord(ctx context.Context, cfg RecordConfig) error {
	out := cfg.Out
	if out == nil {
		out = os.Stdout
	}

	rec, err := NewRecorder(cfg.Target, cfg.NoRedact, out)
	if err != nil {
		return err
	}

	addr := fmt.Sprintf(":%d", cfg.Port)
	ln, err := net.Listen("tcp", addr)
	if err != nil {
		return fmt.Errorf("listen on %s: %w", addr, err)
	}

	srv := &http.Server{
		Handler:           rec,
		ReadHeaderTimeout: 10 * time.Second,
	}

	redactStatus := "enabled"
	if cfg.NoRedact {
		redactStatus = "disabled"
	}
	fmt.Fprintf(out, "tapeline record listening on http://localhost:%d -> %s (redaction: %s, out: %s)\n",
		ln.Addr().(*net.TCPAddr).Port, cfg.Target, redactStatus, cfg.OutPath)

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
			return fmt.Errorf("proxy server error: %w", err)
		}
	case <-ctx.Done():
	}

	shutdownCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	shutdownErr := srv.Shutdown(shutdownCtx)
	if shutdownErr != nil {
		_ = srv.Close()
	}

	c := rec.Cassette()
	if err := WriteCassette(cfg.OutPath, c); err != nil {
		return errors.Join(err, shutdownErr)
	}

	rec.logger.Printf("tapeline record saved %d exchange(s) to %s", len(c.Exchanges), cfg.OutPath)
	if shutdownErr != nil {
		return fmt.Errorf("shut down recording proxy: %w", shutdownErr)
	}
	return nil
}
