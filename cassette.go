package main

import (
	"bytes"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"strings"

	"gopkg.in/yaml.v3"
)

const (
	CassetteSchemaVersion = "1"
	RedactedValue         = "[REDACTED]"
)

var defaultSensitiveHeaders = map[string]struct{}{
	"authorization": {},
	"cookie":        {},
	"set-cookie":    {},
	"x-api-key":     {},
}

// Cassette is the top-level deterministic YAML document stored on disk.
type Cassette struct {
	Version    string     `yaml:"version"`
	Target     string     `yaml:"target"`
	RecordedAt string     `yaml:"recorded_at"`
	Exchanges  []Exchange `yaml:"exchanges"`
}

// Exchange captures a single HTTP request/response pair and its timing.
type Exchange struct {
	Timestamp       string  `yaml:"timestamp"`
	Method          string  `yaml:"method"`
	Path            string  `yaml:"path"`
	EscapedPath     string  `yaml:"escaped_path,omitempty" json:",omitempty"`
	Query           string  `yaml:"query,omitempty"`
	RequestHeaders  Headers `yaml:"request_headers,omitempty"`
	RequestBody     string  `yaml:"request_body,omitempty"`
	StatusCode      int     `yaml:"status_code"`
	ResponseHeaders Headers `yaml:"response_headers,omitempty"`
	ResponseBody    string  `yaml:"response_body,omitempty"`
	LatencyMs       float64 `yaml:"latency_ms"`
}

func (ex Exchange) endpointPath() string {
	if ex.EscapedPath != "" {
		return ex.EscapedPath
	}
	return ex.Path
}

// Headers stores HTTP headers and marshals them with deterministically sorted keys
// so cassette diffs stay clean in version control.
type Headers map[string][]string

// MarshalYAML emits a YAML mapping node with keys in strict lexicographical order.
// Single-value headers marshal as scalars for readability; multi-value headers marshal as sequences.
func (h Headers) MarshalYAML() (any, error) {
	node := &yaml.Node{
		Kind: yaml.MappingNode,
		Tag:  "!!map",
	}

	keys := make([]string, 0, len(h))
	for k := range h {
		keys = append(keys, k)
	}
	sort.Strings(keys)

	for _, k := range keys {
		vals := h[k]
		var keyNode, valNode yaml.Node
		keyNode.SetString(k)

		if len(vals) == 1 {
			valNode.SetString(vals[0])
		} else {
			valNode.Kind = yaml.SequenceNode
			for _, value := range vals {
				var item yaml.Node
				item.SetString(value)
				valNode.Content = append(valNode.Content, &item)
			}
		}

		node.Content = append(node.Content, &keyNode, &valNode)
	}

	return node, nil
}

// UnmarshalYAML accepts either scalar strings or sequences of strings for each header key.
func (h *Headers) UnmarshalYAML(value *yaml.Node) error {
	if value.Kind == 0 || value.Tag == "!!null" {
		*h = nil
		return nil
	}
	if value.Kind != yaml.MappingNode {
		return fmt.Errorf("expected mapping node for headers, got kind %d", value.Kind)
	}

	result := make(Headers, len(value.Content)/2)
	for i := 0; i+1 < len(value.Content); i += 2 {
		k, err := decodeHeaderScalar(value.Content[i])
		if err != nil {
			return err
		}
		vNode := value.Content[i+1]

		switch vNode.Kind {
		case yaml.ScalarNode:
			val, err := decodeHeaderScalar(vNode)
			if err != nil {
				return err
			}
			result[k] = []string{val}
		case yaml.SequenceNode:
			vals := make([]string, 0, len(vNode.Content))
			for _, item := range vNode.Content {
				val, err := decodeHeaderScalar(item)
				if err != nil {
					return err
				}
				vals = append(vals, val)
			}
			result[k] = vals
		default:
			return fmt.Errorf("unexpected YAML node kind %d for header %q", vNode.Kind, k)
		}
	}

	*h = result
	return nil
}

func decodeHeaderScalar(node *yaml.Node) (string, error) {
	if node.Kind != yaml.ScalarNode {
		return "", fmt.Errorf("expected scalar header, got YAML node kind %d", node.Kind)
	}
	if node.Tag == "!!binary" {
		var decoded string
		err := node.Decode(&decoded)
		return decoded, err
	}
	// Older cassettes can contain unquoted strings that YAML resolves as
	// numbers, booleans, or null. Keep the original text in those cases.
	return node.Value, nil
}

// IsSensitiveHeader reports whether a header name matches the default redaction list
// case-insensitively.
func IsSensitiveHeader(name string) bool {
	_, ok := defaultSensitiveHeaders[strings.ToLower(strings.TrimSpace(name))]
	return ok
}

// CloneHeaders copies an http.Header into a deterministic Headers map,
// redacting sensitive headers when redact is true.
func CloneHeaders(src http.Header, redact bool) Headers {
	if len(src) == 0 {
		return nil
	}

	out := make(Headers, len(src))
	for k, vals := range src {
		copied := make([]string, len(vals))
		if redact && IsSensitiveHeader(k) {
			for i := range vals {
				copied[i] = RedactedValue
			}
		} else {
			copy(copied, vals)
		}
		out[k] = copied
	}
	return out
}

// MarshalCassette serializes a Cassette to deterministic 2-space indented YAML.
func MarshalCassette(c *Cassette) ([]byte, error) {
	if c == nil {
		return nil, fmt.Errorf("cassette is nil")
	}

	var buf bytes.Buffer
	enc := yaml.NewEncoder(&buf)
	enc.SetIndent(2)
	if err := enc.Encode(c); err != nil {
		_ = enc.Close()
		return nil, fmt.Errorf("encode cassette YAML: %w", err)
	}
	if err := enc.Close(); err != nil {
		return nil, fmt.Errorf("finalize cassette YAML: %w", err)
	}
	return buf.Bytes(), nil
}

// UnmarshalCassette parses YAML bytes into a Cassette.
func UnmarshalCassette(data []byte) (*Cassette, error) {
	var c Cassette
	if err := yaml.Unmarshal(data, &c); err != nil {
		return nil, fmt.Errorf("decode cassette YAML: %w", err)
	}
	if c.Exchanges == nil {
		c.Exchanges = []Exchange{}
	}
	return &c, nil
}

// WriteCassette writes a Cassette cleanly to disk, creating parent directories if needed.
func WriteCassette(path string, c *Cassette) error {
	data, err := MarshalCassette(c)
	if err != nil {
		return err
	}

	dir := filepath.Dir(path)
	if dir != "" && dir != "." {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			return fmt.Errorf("create output directory %q: %w", dir, err)
		}
	}

	if err := os.WriteFile(path, data, 0o644); err != nil {
		return fmt.Errorf("write cassette %q: %w", path, err)
	}
	return nil
}

// ReadCassette loads and validates a YAML cassette file from disk.
func ReadCassette(path string) (*Cassette, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("read cassette %q: %w", path, err)
	}
	return UnmarshalCassette(data)
}

// LoadCassette is an alias for ReadCassette used by diff and UI commands.
func LoadCassette(path string) (*Cassette, error) {
	return ReadCassette(path)
}

func formatEndpoint(path, query string) string {
	if query == "" {
		return path
	}
	return path + "?" + query
}
