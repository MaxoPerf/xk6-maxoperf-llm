package llm

import (
	"encoding/json"
	"os"
	"strings"
	"testing"
	"time"
)

var fixtureModels = []string{
	"mock-ok", "mock-no-usage", "mock-no-tokens", "mock-truncated",
	"mock-error-event", "mock-reasoning", "mock-tool-call",
}

type fixture struct {
	Status       int     `json:"status"`
	OK           bool    `json:"ok"`
	ErrorCode    *string `json:"errorCode"`
	InputTokens  *int64  `json:"inputTokens"`
	OutputTokens *int64  `json:"outputTokens"`
	Content      string  `json:"content"`
}

func loadFixture(t *testing.T, provider, model string) (string, fixture) {
	t.Helper()
	base := "testdata/llm/" + provider + "/" + model
	sse, err := os.ReadFile(base + ".sse")
	if err != nil {
		t.Fatalf("%v (scripts/test.sh k6/llm copies the fixtures)", err)
	}
	raw, err := os.ReadFile(base + ".json")
	if err != nil {
		t.Fatal(err)
	}
	var want fixture
	if err := json.Unmarshal(raw, &want); err != nil {
		t.Fatal(err)
	}
	return string(sse), want
}

// ticking returns a clock that advances 100 ms on every call.
func ticking(t0 time.Time) func() time.Time {
	now := t0
	return func() time.Time {
		now = now.Add(100 * time.Millisecond)
		return now
	}
}

func same(a, b *int64) bool {
	return (a == nil && b == nil) || (a != nil && b != nil && *a == *b)
}

func TestFixtures(t *testing.T) {
	for _, provider := range []string{"openai", "anthropic"} {
		for _, model := range fixtureModels {
			t.Run(provider+"/"+model, func(t *testing.T) {
				sse, want := loadFixture(t, provider, model)
				p := &parser{anthropic: provider == "anthropic"}
				code := p.read(strings.NewReader(sse), time.Now)
				wantCode := ""
				if want.ErrorCode != nil {
					wantCode = *want.ErrorCode
				}
				if code != wantCode || (code == "") != want.OK {
					t.Fatalf("code = %q, want %q", code, wantCode)
				}
				if p.content.String() != want.Content {
					t.Errorf("content = %q, want %q", p.content.String(), want.Content)
				}
				// A failed call reports no token counts.
				if code == "" && (!same(p.input, want.InputTokens) || !same(p.output, want.OutputTokens)) {
					t.Errorf("tokens = %v/%v, want %v/%v", p.input, p.output, want.InputTokens, want.OutputTokens)
				}
			})
		}
	}
}

func TestFraming(t *testing.T) {
	long := strings.Repeat("x", 200_000)
	cases := []struct {
		name, provider, stream, code, content string
		tokens                                int
	}{
		{
			"crlf, comments, unknown fields", "openai",
			": hi\r\nid: 1\r\nretry: 5\r\ndata: {\"choices\":[{\"delta\":{\"content\":\"a\"}}]}\r\n\r\n: keep-alive\r\n\r\ndata: [DONE]\r\n\r\n",
			"", "a", 1,
		},
		{"no space after colon", "openai", "data:{\"choices\":[{\"delta\":{\"content\":\"a\"}}]}\n\ndata:[DONE]\n\n", "", "a", 1},
		{"multi-line data", "openai", "data: {\"choices\":\ndata: [{\"delta\":{\"content\":\"a\"}}]}\n\ndata: [DONE]\n\n", "", "a", 1},
		{"line over 64 KiB", "openai", `data: {"choices":[{"delta":{"content":"` + long + "\"}}]}\n\ndata: [DONE]\n\n", "", long, 1},
		{"reasoning field", "openai", "data: {\"choices\":[{\"delta\":{\"reasoning\":\"r\"}}]}\n\ndata: [DONE]\n\n", "", "", 1},
		{"empty delta is no token", "openai", "data: {\"choices\":[{\"delta\":{\"content\":\"\",\"tool_calls\":[{\"function\":{\"arguments\":\"\"}}]}}],\"error\":null}\n\ndata: [DONE]\n\n", "", "", 0},
		{"malformed JSON", "openai", "data: {nope\n\n", "provider_error", "", 0},
		{"choices that are not a list are ignored", "openai", "data: {\"choices\":5}\n\ndata: [DONE]\n\n", "", "", 0},
		{"error event without data", "openai", "event: error\n\n", "provider_error", "", 0},
		{"anthropic malformed", "anthropic", "event: content_block_delta\ndata: [\n\n", "provider_error", "", 0},
		{"anthropic type from data", "anthropic", "data: {\"type\":\"message_stop\"}\n\n", "", "", 0},
		{"anthropic error type from data", "anthropic", "data: {\"type\":\"error\",\"error\":{}}\n\n", "provider_error", "", 0},
		{"anthropic unknown delta", "anthropic", "event: content_block_delta\ndata: {\"delta\":{\"type\":\"signature_delta\",\"signature\":\"s\"}}\n\nevent: message_stop\ndata: {}\n\n", "", "", 0},
		{"end marker without blank line", "openai", "data: [DONE]\n", "stream_truncated", "", 0},
		{"not SSE", "openai", `{"choices":[]}`, "stream_truncated", "", 0},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			p := &parser{anthropic: c.provider == "anthropic"}
			if code := p.read(strings.NewReader(c.stream), time.Now); code != c.code {
				t.Fatalf("code = %q, want %q", code, c.code)
			}
			if p.content.String() != c.content || p.tokens != c.tokens {
				t.Errorf("content %d bytes, tokens %d", p.content.Len(), p.tokens)
			}
		})
	}
}

func TestMetricMath(t *testing.T) {
	token := "data: {\"choices\":[{\"delta\":{\"content\":\"a\"}}]}\n\n"
	usage := func(n string) string { return "data: {\"choices\":[],\"usage\":{\"completion_tokens\":" + n + "}}\n\n" }
	done := "data: [DONE]\n\n"
	t0 := time.Unix(1000, 0)
	// The clock is read once per dispatched event: 100 ms, 200 ms, ...
	run := func(stream string) *parser {
		p := &parser{}
		if code := p.read(strings.NewReader(stream), ticking(t0)); code != "" {
			t.Fatal(code)
		}
		return p
	}
	end := t0.Add(2 * time.Second)

	m := run(token+token+token+usage("5")+done).measure(t0, end)
	if *m.ttft != 100 || *m.itl != 50 || *m.tps != 2.5 { // (300-100)/(5-1); 5 tokens in 2 s
		t.Errorf("ttft %v itl %v tps %v", *m.ttft, *m.itl, *m.tps)
	}
	if m := run(token+usage("5")+done).measure(t0, end); m.itl != nil || m.ttft == nil || m.tps == nil {
		t.Error("one token event: no inter-token latency")
	}
	if m := run(token+token+usage("1")+done).measure(t0, end); m.itl != nil {
		t.Error("one output token: no inter-token latency")
	}
	if m := run(token+token+done).measure(t0, end); m.itl != nil || m.tps != nil {
		t.Error("no usage: no rate")
	}
	if m := run(usage("0")+done).measure(t0, end); m.ttft != nil || *m.tps != 0 {
		t.Error("no token event: no ttft")
	}
	if m := run(usage("0")+done).measure(t0, t0); m.tps != nil {
		t.Error("zero duration: no rate")
	}
	for _, bad := range []string{`"5"`, "5.5", "-1", "null"} {
		if p := run(usage(bad) + done); p.output != nil {
			t.Errorf("usage %s accepted as %d", bad, *p.output)
		}
	}
}

// The parsing rules shared by all load tools.
func TestParsingRules(t *testing.T) {
	a := `data: {"choices":[{"delta":{"content":"a"}}]}` + "\n\n"
	done := "data: [DONE]\n\n"
	text := "event: content_block_delta\ndata: {\"delta\":{\"type\":\"text_delta\",\"text\":\"a\"}}\n\n"
	stop := "event: message_stop\n\n"
	cases := []struct {
		name, provider, stream, code string
		tokens                       int
	}{
		{"openai empty data is ignored", "openai", "data:\n\n" + a + "data: \n\ndata:\ndata:\n\n" + done, "", 1},
		{"anthropic empty data is ignored", "anthropic", "data:\n\nevent: ping\ndata: \n\nevent: content_block_delta\ndata:\n\n" + text + stop, "", 1},
		{"event line wins over data type", "anthropic", "event: message_stop\ndata: {\"type\":\"error\"}\n\n", "", 0},
		{"type from data without event line", "anthropic", "data: {\"type\":\"message_stop\"}\n\n", "", 0},
		{"message_stop without data", "anthropic", stop, "", 0},
		{"message_stop with empty data", "anthropic", "event: message_stop\ndata:\n\n", "", 0},
		{"error without data", "anthropic", "event: error\n\n", "provider_error", 0},
		{"error with empty data", "anthropic", "event: error\ndata:\n\n", "provider_error", 0},
		{"openai error with empty data", "openai", "event: error\ndata:\n\n", "provider_error", 0},
		{"error with end marker as data", "openai", "event: error\ndata: [DONE]\n\n", "provider_error", 0},
		{"error with other type as data", "anthropic", "event: error\ndata: {\"type\":\"message_stop\"}\n\n", "provider_error", 0},
		{"error with text as data", "anthropic", "event: error\ndata: overloaded\n\n", "provider_error", 0},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			p := &parser{anthropic: c.provider == "anthropic"}
			if code := p.read(strings.NewReader(c.stream), time.Now); code != c.code || p.tokens != c.tokens {
				t.Errorf("code = %q, tokens %d, want %q, %d", code, p.tokens, c.code, c.tokens)
			}
		})
	}
}

func TestUsageRules(t *testing.T) {
	openai := func(usage string) string { return `data: {"choices":[],"usage":` + usage + "}\n\n" }
	start := func(usage string) string {
		return "event: message_start\ndata: {\"message\":{\"usage\":" + usage + "}}\n\n"
	}
	delta := func(usage string) string { return "event: message_delta\ndata: {\"usage\":" + usage + "}\n\n" }
	seven, five := int64(7), int64(5)
	cases := []struct {
		name, provider, stream string
		input, output          *int64
	}{
		{"openai integral float", "openai", openai(`{"prompt_tokens":7.0,"completion_tokens":5.0}`), &seven, &five},
		{"openai ignored values", "openai", openai(`{"prompt_tokens":-7,"completion_tokens":1e30}`), nil, nil},
		{
			"openai never cleared", "openai",
			openai(`{"prompt_tokens":7,"completion_tokens":5}`) + openai(`{}`) + openai(`null`) +
				openai(`{"prompt_tokens":null,"completion_tokens":null}`) +
				openai(`{"prompt_tokens":-1,"completion_tokens":2.5}`),
			&seven, &five,
		},
		{"anthropic integral float", "anthropic", start(`{"input_tokens":7.0}`) + delta(`{"output_tokens":5.0}`), &seven, &five},
		{
			"anthropic never cleared", "anthropic",
			start(`{"input_tokens":7}`) + delta(`{"output_tokens":5}`) + start(`{}`) + start(`null`) +
				start(`{"input_tokens":-1}`) + delta(`{}`) + delta(`null`) + delta(`{"output_tokens":null}`) +
				delta(`{"output_tokens":-1}`),
			&seven, &five,
		},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			p := &parser{anthropic: c.provider == "anthropic"}
			end := "data: [DONE]\n\n"
			if p.anthropic {
				end = "event: message_stop\n\n"
			}
			if code := p.read(strings.NewReader(c.stream+end), time.Now); code != "" {
				t.Fatal(code)
			}
			if !same(p.input, c.input) || !same(p.output, c.output) {
				t.Errorf("tokens = %v/%v", p.input, p.output)
			}
		})
	}
}

func TestNonStringDeltaFieldsAreIgnored(t *testing.T) {
	streams := map[bool]string{
		false: `data: {"choices":[{"delta":{"content":5,"reasoning":{},"reasoning_content":["x"],` +
			`"tool_calls":[{"function":{"arguments":1}}]}}]}` + "\n\ndata: [DONE]\n\n",
		true: `data: {"type":"content_block_delta","delta":{"type":"text_delta","text":5}}` + "\n\n" +
			`data: {"type":"content_block_delta","delta":{"type":"thinking_delta","thinking":{}}}` + "\n\n" +
			`data: {"type":"content_block_delta","delta":{"type":"input_json_delta","partial_json":[1]}}` + "\n\n" +
			"event: message_stop\n\n",
	}
	for anthropic, sse := range streams {
		p := &parser{anthropic: anthropic}
		if code := p.read(strings.NewReader(sse), time.Now); code != "" || p.tokens != 0 || p.content.Len() != 0 {
			t.Errorf("anthropic=%v: code %q, tokens %d, content %q", anthropic, code, p.tokens, p.content.String())
		}
	}
}

func TestDataThatIsNotAnObjectIsProviderError(t *testing.T) {
	for _, anthropic := range []bool{false, true} {
		for _, data := range []string{"null", "5", `"x"`, "true", "[]"} {
			p := &parser{anthropic: anthropic}
			if code := p.read(strings.NewReader("data: "+data+"\n\n"), time.Now); code != codeProviderError {
				t.Errorf("anthropic=%v data %s: code %q", anthropic, data, code)
			}
		}
	}
}
