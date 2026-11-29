// Package llm is the k6 extension k6/x/maxoperf-llm: one streaming LLM request (OpenAI or Anthropic
// format) with time to first token, token metrics and k6-shaped HTTP samples.
package llm

import (
	"bytes"
	"context"
	"crypto/tls"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"net"
	"net/http"
	"net/http/httptrace"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/grafana/sobek"
	"go.k6.io/k6/v2/js/common"
	"go.k6.io/k6/v2/js/modules"
	"go.k6.io/k6/v2/lib"
	"go.k6.io/k6/v2/lib/types"
	"go.k6.io/k6/v2/metrics"
)

const (
	importPath     = "k6/x/maxoperf-llm"
	ttftRowEnv     = "MAXOPERF_LLM_TTFT_ROW"
	defaultTimeout = 120 * time.Second
	drainTimeout   = time.Second
	drainLimit     = 64 << 10
)

func init() { modules.Register(importPath, new(RootModule)) }

// RootModule creates one ModuleInstance per virtual user.
type RootModule struct{}

// ModuleInstance is the module as one virtual user sees it.
type ModuleInstance struct {
	vu      modules.VU
	ttftRow bool // default taken from the environment

	duration, ttft, itl, tps, inputTokens, outputTokens, failed *metrics.Metric
}

var (
	_ modules.Module   = &RootModule{}
	_ modules.Instance = &ModuleInstance{}
)

// NewModuleInstance registers the custom metrics; it runs in the init context.
func (*RootModule) NewModuleInstance(vu modules.VU) modules.Instance {
	env := vu.InitEnv()
	mi := &ModuleInstance{vu: vu}

	value, ok := env.RuntimeOptions.Env[ttftRowEnv]
	if !ok && env.LookupEnv != nil {
		value, _ = env.LookupEnv(ttftRowEnv)
	}
	mi.ttftRow = value == "1"

	register := func(name string, kind metrics.MetricType, contains ...metrics.ValueType) *metrics.Metric {
		m, err := env.Registry.NewMetric(name, kind, contains...)
		if err != nil {
			common.Throw(vu.Runtime(), err)
		}
		return m
	}
	mi.duration = register("llm_duration", metrics.Trend, metrics.Time)
	mi.ttft = register("llm_ttft", metrics.Trend, metrics.Time)
	mi.itl = register("llm_inter_token_latency", metrics.Trend, metrics.Time)
	mi.tps = register("llm_output_tokens_per_second", metrics.Trend)
	mi.inputTokens = register("llm_input_tokens", metrics.Counter)
	mi.outputTokens = register("llm_output_tokens", metrics.Counter)
	mi.failed = register("llm_request_failed", metrics.Rate)
	return mi
}

// Exports implements modules.Instance.
func (mi *ModuleInstance) Exports() modules.Exports {
	return modules.Exports{
		Default: map[string]any{"request": mi.request},
		Named:   map[string]any{"request": mi.request},
	}
}

// options is a validated request(). Error messages name an option and never repeat its value.
type options struct {
	provider, url, apiKey, model, name string
	body                               []byte
	timeout                            time.Duration
	ttftRow                            bool
}

var optionNames = []string{
	"provider", "baseURL", "apiKey", "model", "messages", "body", "name", "timeout", "includeUsage", "ttftRow",
}

func optional[T any](in map[string]any, key, kind string, fallback T) (T, error) {
	switch v := in[key].(type) {
	case nil: // absent, undefined or null
		return fallback, nil
	case T:
		return v, nil
	default:
		return fallback, fmt.Errorf("%s: must be %s", key, kind)
	}
}

func required(in map[string]any, key string) (string, error) {
	v, err := optional(in, key, "a string", "")
	if err == nil && v == "" {
		err = fmt.Errorf("%s: is required", key)
	}
	return v, err
}

func (mi *ModuleInstance) parseOptions(value sobek.Value) (*options, error) {
	var in map[string]any
	if value != nil {
		in, _ = value.Export().(map[string]any)
	}
	if in == nil {
		return nil, errors.New("request: the argument must be an options object")
	}
	for _, key := range slices.Sorted(maps.Keys(in)) {
		if !slices.Contains(optionNames, key) {
			return nil, fmt.Errorf("%s: unknown option", key)
		}
	}

	var errs []error
	check := func(err error) {
		if err != nil {
			errs = append(errs, err)
		}
	}
	o := &options{timeout: defaultTimeout}
	var base string
	var err error
	o.provider, err = required(in, "provider")
	check(err)
	base, err = required(in, "baseURL")
	check(err)
	o.model, err = required(in, "model")
	check(err)
	o.apiKey, err = optional(in, "apiKey", "a string", "")
	check(err)
	o.name, err = optional(in, "name", "a string", "")
	check(err)
	o.ttftRow, err = optional(in, "ttftRow", "a boolean", mi.ttftRow)
	check(err)
	includeUsage, err := optional(in, "includeUsage", "a boolean", true)
	check(err)
	extra, err := optional(in, "body", "an object", map[string]any{})
	check(err)
	messages, ok := in["messages"].([]any)
	if !ok || len(messages) == 0 {
		check(errors.New("messages: must be a non-empty array"))
	}
	if v := in["timeout"]; v != nil {
		o.timeout, err = types.GetDurationValue(v)
		if err != nil || o.timeout <= 0 {
			check(errors.New(`timeout: must be a positive duration such as "30s", or milliseconds`))
		}
	}
	if len(errs) > 0 {
		return nil, errs[0]
	}

	var path string
	switch o.provider {
	case "openai":
		path = "/chat/completions"
	case "anthropic":
		path = "/v1/messages"
	default:
		return nil, errors.New("provider: must be 'openai' or 'anthropic'")
	}
	u, err := url.Parse(base)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" ||
		u.User != nil || strings.ContainsAny(base, "?#") {
		return nil, errors.New("baseURL: must be an http(s) URL without credentials, query or fragment")
	}
	o.url = strings.TrimRight(base, "/") + path
	if o.name == "" {
		o.name = o.url
	}
	o.apiKey = strings.TrimSpace(o.apiKey)
	if strings.ContainsFunc(o.apiKey, func(r rune) bool { return r < ' ' || r > '~' }) {
		return nil, errors.New("apiKey: contains characters that are not allowed in a header")
	}

	if o.body, err = mi.encodeBody(value, o, extra, messages, includeUsage); err != nil {
		return nil, errors.New("body or messages: cannot be encoded as JSON")
	}
	return o, nil
}

// encodeBody builds the request body from the script's own objects with JSON.stringify, so that a
// field set to undefined is absent instead of null. extra and messages are their exported copies.
func (mi *ModuleInstance) encodeBody(
	value sobek.Value, o *options, extra map[string]any, messages []any, includeUsage bool,
) ([]byte, error) {
	// JSON.stringify would silently turn NaN and functions into null or drop them.
	if _, err := json.Marshal([]any{extra, messages}); err != nil {
		return nil, err
	}
	rt := mi.vu.Runtime()
	in := value.ToObject(rt)
	stringify := func(key string) (json.RawMessage, error) { return in.Get(key).ToObject(rt).MarshalJSON() }
	body := map[string]json.RawMessage{}
	if len(extra) > 0 {
		raw, err := stringify("body")
		if err == nil {
			err = json.Unmarshal(raw, &body)
		}
		if err != nil {
			return nil, err
		}
	}
	var err error
	if body["messages"], err = stringify("messages"); err != nil {
		return nil, err
	}
	if body["model"], err = json.Marshal(o.model); err != nil {
		return nil, err
	}
	body["stream"] = json.RawMessage("true")
	if o.provider == "anthropic" {
		if _, ok := body["max_tokens"]; !ok {
			body["max_tokens"] = json.RawMessage("1024")
		}
	} else if includeUsage {
		stream := map[string]json.RawMessage{}
		if user, ok := body["stream_options"]; ok && json.Unmarshal(user, &stream) != nil || stream == nil {
			stream = map[string]json.RawMessage{} // not an object: replaced
		}
		stream["include_usage"] = json.RawMessage("true")
		if body["stream_options"], err = json.Marshal(stream); err != nil {
			return nil, err
		}
	}
	return json.Marshal(body)
}

// timings collects connection phases; the hooks may run on the transport's dialing goroutines.
type timings struct {
	mu                       sync.Mutex
	connectStart, tlsStart   time.Time
	connecting, tlsHandshake time.Duration
}

func (t *timings) trace() *httptrace.ClientTrace {
	locked := func(f func()) {
		t.mu.Lock()
		defer t.mu.Unlock()
		f()
	}
	return &httptrace.ClientTrace{
		ConnectStart: func(string, string) {
			locked(func() {
				if t.connectStart.IsZero() {
					t.connectStart = time.Now()
				}
			})
		},
		ConnectDone: func(_, _ string, err error) {
			locked(func() {
				if err == nil && !t.connectStart.IsZero() {
					t.connecting = time.Since(t.connectStart)
				}
			})
		},
		TLSHandshakeStart: func() { locked(func() { t.tlsStart = time.Now() }) },
		TLSHandshakeDone: func(_ tls.ConnectionState, err error) {
			locked(func() {
				if err == nil {
					t.tlsHandshake = time.Since(t.tlsStart)
				}
			})
		},
	}
}

func (t *timings) read() (connecting, tlsHandshake time.Duration) {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.connecting, t.tlsHandshake
}

// call is the outcome of one request.
type call struct {
	code                     string // failure code, "" on success
	status                   int
	proto                    string
	start, end               time.Time
	connecting, tlsHandshake time.Duration
	parser                   parser
}

func isTimeout(ctx context.Context, err error) bool {
	var netErr net.Error
	return errors.Is(ctx.Err(), context.DeadlineExceeded) || (errors.As(err, &netErr) && netErr.Timeout())
}

// send performs the request. Transport errors are mapped to a code and dropped on purpose: their text
// repeats the URL and may repeat header values.
func send(vuCtx context.Context, state *lib.State, o *options) (*call, error) {
	ctx, cancel := context.WithTimeout(vuCtx, o.timeout)
	defer cancel()
	t := new(timings)
	req, err := http.NewRequestWithContext(
		httptrace.WithClientTrace(ctx, t.trace()), http.MethodPost, o.url, bytes.NewReader(o.body))
	if err != nil {
		return nil, errors.New("baseURL: cannot build a request from it")
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "text/event-stream")
	req.Header.Set("Accept-Encoding", "identity")
	if agent := state.Options.UserAgent.String; agent != "" {
		req.Header.Set("User-Agent", agent)
	}
	if o.provider == "anthropic" {
		req.Header.Set("anthropic-version", "2023-06-01")
		if o.apiKey != "" {
			req.Header.Set("x-api-key", o.apiKey)
		}
	} else if o.apiKey != "" {
		req.Header.Set("Authorization", "Bearer "+o.apiKey)
	}

	c := &call{parser: parser{anthropic: o.provider == "anthropic"}, start: time.Now()}
	defer func() { c.connecting, c.tlsHandshake = t.read() }()

	resp, err := state.Transport.RoundTrip(req) // redirects are not followed
	if err != nil {
		c.end = time.Now()
		c.code = codeConnectError
		if isTimeout(ctx, err) {
			c.code = codeTimeout
		}
		return c, nil
	}
	defer func() { _ = resp.Body.Close() }()
	c.status, c.proto = resp.StatusCode, resp.Proto

	if resp.StatusCode < 200 || resp.StatusCode > 299 {
		c.code = "http_" + strconv.Itoa(resp.StatusCode)
		c.end = time.Now()
		drain(resp.Body, cancel)
		return c, nil
	}
	c.code = c.parser.read(resp.Body, time.Now)
	c.end = time.Now()
	switch {
	case c.code == codeStreamTruncated && errors.Is(ctx.Err(), context.DeadlineExceeded):
		c.code = codeTimeout
	case c.parser.done:
		drain(resp.Body, cancel)
	}
	return c, nil
}

// drain reads what is left of a finished response so that the connection can be reused.
func drain(body io.Reader, cancel context.CancelFunc) {
	timer := time.AfterFunc(drainTimeout, cancel)
	defer timer.Stop()
	// A failure only means the connection is not reused; the result is already complete.
	_, _ = io.Copy(io.Discard, io.LimitReader(body, drainLimit))
}

// request is the JavaScript function. A failed request returns ok=false; only bad options throw.
func (mi *ModuleInstance) request(value sobek.Value) (map[string]any, error) {
	state := mi.vu.State()
	if state == nil {
		return nil, errors.New("request() cannot be called in the init context")
	}
	o, err := mi.parseOptions(value)
	if err != nil {
		return nil, err
	}
	ctx := mi.vu.Context()
	if state.RPSLimit != nil {
		if err := state.RPSLimit.Wait(ctx); err != nil {
			if ctx.Err() != nil {
				return map[string]any{"ok": false, "errorCode": nil, "status": 0, "content": ""}, nil
			}
			return nil, fmt.Errorf("request: rps limit: %w", err)
		}
	}
	c, err := send(ctx, state, o)
	if err != nil {
		return nil, err
	}
	// When the test is stopping, PushIfNotDone drops everything: an interrupted call is not recorded.
	mi.emit(ctx, state, o, c)
	return result(c), nil
}

func result(c *call) map[string]any {
	r := map[string]any{
		"ok":          c.code == "",
		"errorCode":   nil,
		"status":      c.status,
		"content":     c.parser.content.String(),
		"duration_ms": millis(c.end.Sub(c.start)),
	}
	if c.code != "" {
		r["errorCode"] = c.code
		return r
	}
	m := c.parser.measure(c.start, c.end)
	for key, v := range map[string]*float64{
		"ttft_ms": m.ttft, "inter_token_latency_ms": m.itl, "output_tokens_per_second": m.tps,
	} {
		if v != nil {
			r[key] = *v
		}
	}
	for key, v := range map[string]*int64{"input_tokens": c.parser.input, "output_tokens": c.parser.output} {
		if v != nil {
			r[key] = *v
		}
	}
	return r
}
