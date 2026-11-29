package llm

import (
	"context"
	"crypto/tls"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"

	"go.k6.io/k6/v2/js/modulestest"
	"go.k6.io/k6/v2/lib"
	"go.k6.io/k6/v2/metrics"
	"golang.org/x/time/rate"
)

type vu struct {
	t       *testing.T
	rt      *modulestest.Runtime
	state   *lib.State
	samples chan metrics.SampleContainer
}

// newVU loads the module in the init context and moves to the VU context, as k6 does.
func newVU(t *testing.T, env map[string]string, lookup func(string) (string, bool)) *vu {
	t.Helper()
	rt := modulestest.NewRuntime(t)
	rt.VU.InitEnvField.RuntimeOptions.Env = env
	rt.VU.InitEnvField.LookupEnv = lookup
	exports := new(RootModule).NewModuleInstance(rt.VU).Exports()
	if err := rt.VU.Runtime().Set("request", exports.Named["request"]); err != nil {
		t.Fatal(err)
	}
	if exports.Default.(map[string]any)["request"] == nil {
		t.Fatal("no default export")
	}
	registry := rt.VU.InitEnvField.Registry
	samples := make(chan metrics.SampleContainer, 100)
	tags := metrics.DefaultSystemTagSet
	state := &lib.State{
		Options:        lib.Options{SystemTags: &tags},
		BuiltinMetrics: rt.BuiltinMetrics,
		Samples:        samples,
		Transport:      &http.Transport{},
		Tags:           lib.NewVUStateTags(registry.RootTagSet().With("scenario", "default")),
	}
	return &vu{t: t, rt: rt, state: state, samples: samples}
}

func (v *vu) activate() *vu {
	v.rt.MoveToVUContext(v.state)
	return v
}

func (v *vu) run(opts map[string]any) (map[string]any, error) {
	v.t.Helper()
	raw, err := json.Marshal(opts)
	if err != nil {
		v.t.Fatal(err)
	}
	return v.eval("request(" + string(raw) + ")")
}

func (v *vu) eval(code string) (map[string]any, error) {
	out, err := v.rt.VU.Runtime().RunString(code)
	if err != nil {
		return nil, err
	}
	return out.Export().(map[string]any), nil
}

func (v *vu) must(opts map[string]any) map[string]any {
	v.t.Helper()
	r, err := v.run(opts)
	if err != nil {
		v.t.Fatal(err)
	}
	return r
}

func (v *vu) containers() []metrics.ConnectedSamples {
	var out []metrics.ConnectedSamples
	for _, c := range metrics.GetBufferedSamples(v.samples) {
		out = append(out, c.(metrics.ConnectedSamples))
	}
	return out
}

func names(c metrics.ConnectedSamples) string {
	var out []string
	for _, s := range c.Samples {
		out = append(out, s.Metric.Name)
	}
	return strings.Join(out, " ")
}

func valueOf(t *testing.T, c metrics.ConnectedSamples, metric string) float64 {
	t.Helper()
	for _, s := range c.Samples {
		if s.Metric.Name == metric {
			return s.Value
		}
	}
	t.Fatalf("no %s in %s", metric, names(c))
	return 0
}

func tag(c metrics.ConnectedSamples, key string) string {
	v, _ := c.Tags.Get(key)
	return v
}

const fiveRows = "http_reqs http_req_duration http_req_connecting http_req_tls_handshaking http_req_waiting"

// server replays the fixture named by the request model; "500", "hang" and "stall" are special.
func server(t *testing.T) *httptest.Server {
	t.Helper()
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			Model string `json:"model"`
		}
		_ = json.NewDecoder(r.Body).Decode(&body)
		provider := "openai"
		if strings.HasSuffix(r.URL.Path, "/v1/messages") {
			provider = "anthropic"
		}
		flush := w.(http.Flusher).Flush
		switch body.Model {
		case "500":
			w.WriteHeader(500)
			_, _ = io.WriteString(w, `{"error":{}}`)
		case "redirect":
			http.Redirect(w, r, "/elsewhere", http.StatusFound)
		case "hang": // nothing at all
			<-r.Context().Done()
		case "stall": // headers, then nothing
			flush()
			<-r.Context().Done()
		case "open": // keeps the connection open after the end marker
			_, _ = io.WriteString(w, "data: [DONE]\n\n")
			flush()
			<-r.Context().Done()
		default:
			if !slices.Contains(fixtureModels, body.Model) {
				w.WriteHeader(500)
				return
			}
			sse, _ := loadFixture(t, provider, body.Model)
			_, _ = io.WriteString(w, sse)
			if body.Model == "mock-truncated" {
				flush()
				panic(http.ErrAbortHandler)
			}
		}
	}))
	t.Cleanup(s.Close)
	return s
}

func opts(base, model string, more ...map[string]any) map[string]any {
	o := map[string]any{
		"provider": "openai", "baseURL": base, "model": model,
		"messages": []any{map[string]any{"role": "user", "content": "hi"}},
	}
	for _, m := range more {
		for k, v := range m {
			o[k] = v
		}
	}
	return o
}

func TestResults(t *testing.T) {
	s := server(t)
	for _, provider := range []string{"openai", "anthropic"} {
		for _, model := range fixtureModels {
			t.Run(provider+"/"+model, func(t *testing.T) {
				_, want := loadFixture(t, provider, model)
				v := newVU(t, nil, nil).activate()
				r := v.must(opts(s.URL, model, map[string]any{"provider": provider}))
				if r["ok"] != want.OK || r["content"] != want.Content || r["status"] != want.Status {
					t.Fatalf("result %v", r)
				}
				if want.ErrorCode == nil && r["errorCode"] != nil ||
					want.ErrorCode != nil && r["errorCode"] != *want.ErrorCode {
					t.Fatalf("errorCode %v", r["errorCode"])
				}
				for key, tokens := range map[string]*int64{"input_tokens": want.InputTokens, "output_tokens": want.OutputTokens} {
					if got, ok := r[key]; ok != (tokens != nil) || ok && got != *tokens {
						t.Errorf("%s = %v", key, got)
					}
				}
				c := v.containers()
				if len(c) != 2 || names(c[0]) != fiveRows {
					t.Fatalf("containers %v", c)
				}
				want2 := "llm_duration llm_request_failed"
				if want.OK {
					if model != "mock-no-tokens" {
						want2 += " llm_ttft"
					}
					if want.OutputTokens != nil {
						// The fixture arrives in one read, so only the presence is checked here.
						if r["inter_token_latency_ms"] != nil {
							want2 += " llm_inter_token_latency"
						}
						want2 += " llm_output_tokens_per_second llm_input_tokens llm_output_tokens"
					}
				} else {
					for _, key := range []string{"ttft_ms", "output_tokens_per_second", "inter_token_latency_ms"} {
						if _, ok := r[key]; ok {
							t.Errorf("failed call has %s", key)
						}
					}
				}
				if names(c[1]) != want2 {
					t.Errorf("llm samples %q, want %q", names(c[1]), want2)
				}
			})
		}
	}
}

func TestRequestShape(t *testing.T) {
	var got *http.Request
	var body map[string]any
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		got, body = r, nil
		_ = json.NewDecoder(r.Body).Decode(&body)
		_, _ = io.WriteString(w, "data: [DONE]\n\nevent: message_stop\ndata: {}\n\n")
	}))
	defer s.Close()
	v := newVU(t, nil, nil).activate()
	v.state.Options.UserAgent.String = "agent/1"

	encoded := func() string { b, _ := json.Marshal(body); return string(b) }
	header := func(key, want string) {
		t.Helper()
		if got.Header.Get(key) != want {
			t.Errorf("%s = %q, want %q", key, got.Header.Get(key), want)
		}
	}

	extra := map[string]any{
		"temperature": 0, "model": "other", "stream": false, "messages": 1,
		"stream_options": map[string]any{"x": 1, "include_usage": false},
	}
	r := v.must(opts(s.URL+"/v1/", "m", map[string]any{"apiKey": " k1\n", "body": extra}))
	if r["ok"] != true {
		t.Fatal(r)
	}
	want := `{"messages":[{"content":"hi","role":"user"}],"model":"m","stream":true,` +
		`"stream_options":{"include_usage":true,"x":1},"temperature":0}`
	if encoded() != want || got.Method != "POST" || got.URL.Path != "/v1/chat/completions" {
		t.Errorf("%s %s %s", got.Method, got.URL.Path, encoded())
	}
	header("Authorization", "Bearer k1")
	header("Content-Type", "application/json")
	header("Accept", "text/event-stream")
	header("Accept-Encoding", "identity")
	header("User-Agent", "agent/1")
	header("x-api-key", "")

	v.must(opts(s.URL, "m", map[string]any{"includeUsage": false}))
	if _, ok := body["stream_options"]; ok {
		t.Error("includeUsage:false still sends stream_options")
	}
	header("Authorization", "")

	anthropic := map[string]any{"provider": "anthropic", "apiKey": "k2"}
	v.must(opts(s.URL, "m", anthropic))
	if got.URL.Path != "/v1/messages" || body["max_tokens"] != 1024.0 || body["stream_options"] != nil {
		t.Errorf("%s %s", got.URL.Path, encoded())
	}
	header("x-api-key", "k2")
	header("anthropic-version", "2023-06-01")
	header("Authorization", "")
	v.must(opts(s.URL, "m", anthropic, map[string]any{"body": map[string]any{"max_tokens": 7}}))
	if body["max_tokens"] != 7.0 {
		t.Errorf("max_tokens %v", body["max_tokens"])
	}
}

// An undefined field is absent, as in JSON.stringify; it must not become null.
func TestUndefinedBodyFields(t *testing.T) {
	var body string
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		body = string(raw)
		_, _ = io.WriteString(w, "event: message_stop\n\n")
	}))
	defer s.Close()
	v := newVU(t, nil, nil).activate()
	r, err := v.eval(`request({provider:"anthropic",baseURL:"` + s.URL + `",model:"m",` +
		`messages:[{role:"user",content:"hi",name:undefined}],` +
		`body:{max_tokens:undefined,temperature:undefined,stop:null,seed:9007199254740991}})`)
	if err != nil || r["ok"] != true {
		t.Fatal(r, err)
	}
	want := `{"max_tokens":1024,"messages":[{"role":"user","content":"hi"}],"model":"m",` +
		`"seed":9007199254740991,"stop":null,"stream":true}`
	if body != want {
		t.Errorf("body = %s", body)
	}
}

func TestSampleBlocks(t *testing.T) {
	s := server(t)
	closed := httptest.NewServer(nil)
	closed.Close()

	cases := []struct {
		name, base, model, code, status, proto string
		more                                   map[string]any
	}{
		{name: "success", model: "mock-ok", status: "200", proto: "HTTP/1.1"},
		{name: "500", model: "500", code: "http_500", status: "500", proto: "HTTP/1.1"},
		{name: "redirect", model: "redirect", code: "http_302", status: "302", proto: "HTTP/1.1"},
		{name: "truncated", model: "mock-truncated", code: "stream_truncated", status: "200", proto: "HTTP/1.1"},
		{name: "provider error", model: "mock-error-event", code: "provider_error", status: "200", proto: "HTTP/1.1"},
		{name: "timeout before headers", model: "hang", code: "timeout", status: "0", more: map[string]any{"timeout": "200ms"}},
		{name: "timeout mid stream", model: "stall", code: "timeout", status: "200", proto: "HTTP/1.1", more: map[string]any{"timeout": 200}},
		{name: "refused", base: closed.URL, model: "mock-ok", code: "connect_error", status: "0"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			v := newVU(t, nil, nil).activate()
			base := c.base
			if base == "" {
				base = s.URL
			}
			r := v.must(opts(base, c.model, c.more, map[string]any{"name": "chat"}))
			got := v.containers()
			if len(got) != 2 || names(got[0]) != fiveRows {
				t.Fatalf("containers %v", got)
			}
			http1, llm := got[0], got[1]
			for key, want := range map[string]string{
				"scenario": "default", "method": "POST", "status": c.status, "name": "chat", "url": "chat",
				"proto": c.proto, "error": c.code, "provider": "openai", "model": c.model,
				"expected_response": map[bool]string{true: "true", false: "false"}[c.code == ""],
			} {
				if tag(http1, key) != want || tag(llm, key) != want {
					t.Errorf("tag %s = %q, want %q", key, tag(http1, key), want)
				}
			}
			for _, sample := range append(http1.Samples, llm.Samples...) {
				if !sample.Time.Equal(http1.Time) || sample.Time.IsZero() {
					t.Error("samples must share one time")
				}
			}
			duration := valueOf(t, http1, "http_req_duration")
			if valueOf(t, http1, "http_reqs") != 1 || duration != r["duration_ms"] ||
				duration != valueOf(t, llm, "llm_duration") {
				t.Errorf("duration %v, result %v", duration, r["duration_ms"])
			}
			ttft, _ := r["ttft_ms"].(float64)
			if valueOf(t, http1, "http_req_waiting") != ttft || (c.code == "") != (ttft > 0) {
				t.Errorf("waiting %v, ttft %v", valueOf(t, http1, "http_req_waiting"), ttft)
			}
			if failed := valueOf(t, llm, "llm_request_failed"); (failed == 1) != (c.code != "") {
				t.Errorf("llm_request_failed %v", failed)
			}
			if c.code != "" && len(llm.Samples) != 2 {
				t.Errorf("failed call records %s", names(llm))
			}
			if c.name == "success" && valueOf(t, http1, "http_req_connecting") <= 0 {
				t.Error("a new connection has a connect time")
			}
		})
	}

	t.Run("reused connection and default name", func(t *testing.T) {
		v := newVU(t, nil, nil).activate()
		v.must(opts(s.URL, "mock-ok"))
		v.containers()
		v.must(opts(s.URL, "mock-ok"))
		got := v.containers()[0]
		if valueOf(t, got, "http_req_connecting") != 0 {
			t.Error("connection was not reused")
		}
		if tag(got, "name") != s.URL+"/chat/completions" || tag(got, "url") != tag(got, "name") {
			t.Errorf("name %q", tag(got, "name"))
		}
	})

	t.Run("tls handshake", func(t *testing.T) {
		secure := httptest.NewTLSServer(s.Config.Handler)
		defer secure.Close()
		v := newVU(t, nil, nil).activate()
		v.state.Transport = &http.Transport{TLSClientConfig: &tls.Config{InsecureSkipVerify: true}} //nolint:gosec
		if r := v.must(opts(secure.URL, "mock-ok")); r["ok"] != true {
			t.Fatal(r)
		}
		if valueOf(t, v.containers()[0], "http_req_tls_handshaking") <= 0 {
			t.Error("no handshake time")
		}
	})

	t.Run("stream left open after the end marker", func(t *testing.T) {
		v := newVU(t, nil, nil).activate()
		began := time.Now()
		r := v.must(opts(s.URL, "open"))
		if r["ok"] != true || r["duration_ms"].(float64) > 500 || time.Since(began) > 5*time.Second {
			t.Error(r, time.Since(began))
		}
	})
}

func TestTTFTRow(t *testing.T) {
	s := server(t)
	on := map[string]string{ttftRowEnv: "1"}
	lookupOn := func(string) (string, bool) { return "1", true }
	cases := []struct {
		name   string
		env    map[string]string
		lookup func(string) (string, bool)
		model  string
		option any
		rows   int
	}{
		{"off by default", nil, nil, "mock-ok", nil, 1},
		{"option", nil, nil, "mock-ok", true, 2},
		{"script env", on, nil, "mock-ok", nil, 2},
		{"system env", nil, lookupOn, "mock-ok", nil, 2},
		{"script env wins over system env", map[string]string{ttftRowEnv: "0"}, lookupOn, "mock-ok", nil, 1},
		{"option false wins over env", on, nil, "mock-ok", false, 1},
		{"no ttft, no row", on, nil, "mock-no-tokens", nil, 1},
		{"failure, no row", on, nil, "mock-error-event", nil, 1},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			v := newVU(t, c.env, c.lookup).activate()
			r := v.must(opts(s.URL, c.model, map[string]any{"name": "chat", "ttftRow": c.option}))
			got := v.containers()
			if len(got) != c.rows+1 {
				t.Fatalf("%d containers", len(got))
			}
			if c.rows == 2 {
				row := got[1]
				ttft := r["ttft_ms"].(float64)
				if names(row) != fiveRows || tag(row, "name") != "chat [ttft]" || tag(row, "url") != "chat [ttft]" ||
					tag(row, "status") != "200" || tag(row, "expected_response") != "true" {
					t.Error(names(row), row.Tags.Map())
				}
				for metric, want := range map[string]float64{
					"http_reqs": 1, "http_req_duration": ttft, "http_req_waiting": ttft,
					"http_req_connecting": 0, "http_req_tls_handshaking": 0,
				} {
					if valueOf(t, row, metric) != want {
						t.Errorf("%s = %v, want %v", metric, valueOf(t, row, metric), want)
					}
				}
			}
		})
	}
}

func TestSanitize(t *testing.T) {
	s := server(t)
	v := newVU(t, nil, nil).activate()
	v.must(opts(s.URL, "500", map[string]any{"name": "a,b\"c\r\nd", "ttftRow": true}))
	v.must(opts(s.URL+"/x,y", "mock,\n\"model"))
	got := v.containers()
	if tag(got[0], "name") != "a_b_c__d" || tag(got[0], "url") != "a_b_c__d" {
		t.Errorf("name %q", tag(got[0], "name"))
	}
	for _, c := range got {
		for key, value := range c.Tags.Map() {
			if strings.ContainsAny(value, ",\"\r\n") {
				t.Errorf("tag %s = %q", key, value)
			}
		}
	}
}

func TestBadOptions(t *testing.T) {
	v := newVU(t, nil, nil).activate()
	ok := `provider:"openai",baseURL:"http://localhost",model:"m",messages:[{}]`
	const sentinel = "sk-SENTINEL"
	cases := map[string]string{
		`request()`:    "argument",
		`request("x")`: "argument",
		`request({})`:  "provider",
		`request({` + ok + `,provider:undefined})`:                    "provider",
		`request({` + ok + `,provider:"sk-SENTINEL"})`:                "provider",
		`request({` + ok + `,baseURL:""})`:                            "baseURL",
		`request({` + ok + `,baseURL:"ftp://sk-SENTINEL"})`:           "baseURL",
		`request({` + ok + `,baseURL:"http://u:sk-SENTINEL@host"})`:   "baseURL",
		`request({` + ok + `,baseURL:"http://host?key=sk-SENTINEL"})`: "baseURL",
		`request({` + ok + `,baseURL:"http://[sk-SENTINEL"})`:         "baseURL",
		`request({` + ok + `,model:5})`:                               "model",
		`request({` + ok + `,model:""})`:                              "model",
		`request({` + ok + `,messages:null})`:                         "messages",
		`request({` + ok + `,messages:[]})`:                           "messages",
		`request({` + ok + `,messages:"sk-SENTINEL"})`:                "messages",
		`request({` + ok + `,apiKey:["sk-SENTINEL"]})`:                "apiKey",
		`request({` + ok + `,apiKey:"sk-SENTINEL\nX: y"})`:            "apiKey",
		`request({` + ok + `,name:1})`:                                "name",
		`request({` + ok + `,body:"sk-SENTINEL"})`:                    "body",
		`request({` + ok + `,body:{a:NaN}})`:                          "body",
		`request({` + ok + `,timeout:"sk-SENTINEL"})`:                 "timeout",
		`request({` + ok + `,timeout:0})`:                             "timeout",
		`request({` + ok + `,timeout:true})`:                          "timeout",
		`request({` + ok + `,includeUsage:"yes"})`:                    "includeUsage",
		`request({` + ok + `,ttftRow:1})`:                             "ttftRow",
		`request({` + ok + `,apikey:"sk-SENTINEL"})`:                  "apikey",
	}
	for code, key := range cases {
		_, err := v.eval(code)
		if err == nil || !strings.Contains(err.Error(), key) || strings.Contains(err.Error(), sentinel) {
			t.Errorf("%s: %v", code, err)
		}
	}
	if n := len(v.containers()); n != 0 {
		t.Errorf("invalid options recorded %d containers", n)
	}
}

func TestInitContext(t *testing.T) {
	v := newVU(t, nil, nil)
	if _, err := v.run(opts("http://localhost", "m")); err == nil || !strings.Contains(err.Error(), "init context") {
		t.Error(err)
	}
}

func TestMetricNameTaken(t *testing.T) {
	rt := modulestest.NewRuntime(t)
	if _, err := rt.VU.InitEnvField.Registry.NewMetric("llm_ttft", metrics.Counter); err != nil {
		t.Fatal(err)
	}
	defer func() {
		if recover() == nil {
			t.Error("a conflicting metric must throw")
		}
	}()
	new(RootModule).NewModuleInstance(rt.VU)
}

func TestRPSLimit(t *testing.T) {
	s := server(t)
	v := newVU(t, nil, nil).activate()
	v.state.RPSLimit = rate.NewLimiter(5, 1)
	began := time.Now()
	v.must(opts(s.URL, "mock-ok"))
	v.must(opts(s.URL, "mock-ok"))
	if time.Since(began) < 150*time.Millisecond {
		t.Error("rps limit not honoured")
	}
	v.containers()

	v.state.RPSLimit = rate.NewLimiter(1, 0) // can never be satisfied
	if _, err := v.run(opts(s.URL, "mock-ok")); err == nil {
		t.Error("expected an error")
	}
	v.rt.CancelContext()
	if r := v.must(opts(s.URL, "mock-ok")); r["ok"] != false || len(v.containers()) != 0 {
		t.Error(r)
	}
}

func TestCancelledContext(t *testing.T) {
	s := server(t)
	v := newVU(t, nil, nil).activate()
	v.rt.CancelContext()
	if r := v.must(opts(s.URL, "mock-ok")); r["ok"] != false {
		t.Error(r)
	}
	if n := len(v.containers()); n != 0 {
		t.Errorf("%d containers", n)
	}
}

func TestInterruptedNotRecorded(t *testing.T) {
	s := server(t)
	v := newVU(t, nil, nil).activate()
	time.AfterFunc(200*time.Millisecond, v.rt.CancelContext)
	if r := v.must(opts(s.URL, "stall", map[string]any{"ttftRow": true})); r["ok"] != false {
		t.Error(r)
	}
	if n := len(v.containers()); n != 0 {
		t.Errorf("%d containers", n)
	}
}

type dialFunc func(ctx context.Context, network, addr string) (net.Conn, error)

func TestConnectTimeout(t *testing.T) {
	blocking := dialFunc(func(ctx context.Context, _, _ string) (net.Conn, error) {
		<-ctx.Done()
		return nil, ctx.Err()
	})
	// A dialer with its own shorter limit reports a net.Error with Timeout().
	dialerLimit := (&net.Dialer{Deadline: time.Unix(1, 0)}).DialContext
	for name, dial := range map[string]dialFunc{"request deadline": blocking, "dialer timeout": dialerLimit} {
		t.Run(name, func(t *testing.T) {
			v := newVU(t, nil, nil).activate()
			v.state.Transport = &http.Transport{DialContext: dial}
			r := v.must(opts("http://192.0.2.1", "m", map[string]any{"timeout": "100ms"}))
			if r["errorCode"] != "timeout" || r["status"] != 0 {
				t.Fatal(r)
			}
			got := v.containers()
			if len(got) != 2 || names(got[0]) != fiveRows || tag(got[0], "error") != "timeout" ||
				valueOf(t, got[0], "http_req_connecting") != 0 {
				t.Error(got)
			}
		})
	}
}

func TestSecretNotLeaked(t *testing.T) {
	s := server(t)
	closed := httptest.NewServer(nil)
	closed.Close()
	for base, model := range map[string]string{s.URL: "500", closed.URL: "m"} {
		for _, provider := range []string{"openai", "anthropic"} {
			v := newVU(t, nil, nil).activate()
			r := v.must(opts(base, model, map[string]any{"apiKey": "sk-SENTINEL", "provider": provider}))
			dump, _ := json.Marshal(r)
			for _, c := range v.containers() {
				tags, _ := json.Marshal(c.Tags.Map())
				dump = append(dump, tags...)
			}
			if strings.Contains(string(dump), "SENTINEL") {
				t.Errorf("key leaked: %s", dump)
			}
		}
	}
}
