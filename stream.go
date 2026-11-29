package llm

import (
	"bufio"
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"math"
	"strings"
	"time"
)

const (
	codeProviderError   = "provider_error"
	codeStreamTruncated = "stream_truncated"
	codeTimeout         = "timeout"
	codeConnectError    = "connect_error"
)

// parser reads one server-sent-event stream of a provider. It does no network I/O of its own.
type parser struct {
	anthropic bool

	content       strings.Builder
	input, output *int64    // server-reported usage only
	first, last   time.Time // arrival of the first and last token-bearing event
	tokens        int       // number of token-bearing events
	done, failed  bool
}

// read consumes the stream up to the end marker or the first failure and returns the failure code,
// "" on success. An event is dispatched by the blank line that ends it.
func (p *parser) read(r io.Reader, now func() time.Time) string {
	br := bufio.NewReader(r) // ReadBytes has no line length limit
	var event string
	var data []string
	for !p.done && !p.failed {
		line, err := br.ReadBytes('\n')
		if err != nil {
			return codeStreamTruncated
		}
		line = bytes.TrimSuffix(line[:len(line)-1], []byte("\r"))
		if len(line) == 0 {
			if event != "" || data != nil {
				p.dispatch(event, data, now())
			}
			event, data = "", nil
			continue
		}
		field, value, _ := strings.Cut(string(line), ":") // a comment has an empty field name
		value = strings.TrimPrefix(value, " ")
		switch field {
		case "event":
			event = value
		case "data":
			data = append(data, value)
		}
	}
	if p.failed {
		return codeProviderError
	}
	return ""
}

func (p *parser) dispatch(event string, data []string, at time.Time) {
	if event == "error" { // whatever its data holds
		p.failed = true
		return
	}
	payload := strings.Join(data, "\n")
	hasData := strings.TrimSpace(payload) != "" // an empty data line is a keepalive
	var token bool
	var err error
	if p.anthropic {
		token, err = p.anthropicEvent(event, payload, hasData)
	} else {
		token, err = p.openaiEvent(payload, hasData)
	}
	if err != nil {
		p.failed = true
		return
	}
	if token {
		if p.tokens == 0 {
			p.first = at
		}
		p.last = at
		p.tokens++
	}
}

// count stores a usage value when the server sent a non-negative integral number. Anything else
// leaves the count already seen in place.
func count(dst **int64, v any) {
	f, ok := v.(float64)
	if !ok || f < 0 || f >= math.MaxInt64 || f != math.Trunc(f) {
		return
	}
	n := int64(f)
	*dst = &n
}

// object, list and text read a decoded JSON value; a value of another type counts as absent, so a
// delta field that is not a string is neither an error nor a token.
func object(v any) map[string]any { m, _ := v.(map[string]any); return m }

func list(v any) []any { l, _ := v.([]any); return l }

func text(v any) string { s, _ := v.(string); return s }

// decode parses a data payload, which must be a JSON object.
func decode(payload string) (map[string]any, error) {
	var v any
	if err := json.Unmarshal([]byte(payload), &v); err != nil {
		return nil, err
	}
	if object(v) == nil {
		return nil, errors.New("data is not a JSON object")
	}
	return object(v), nil
}

func (p *parser) openaiEvent(payload string, hasData bool) (bool, error) {
	if payload == "[DONE]" {
		p.done = true
		return false, nil
	}
	var chunk map[string]any
	if hasData {
		var err error
		if chunk, err = decode(payload); err != nil {
			return false, err
		}
	}
	if chunk["error"] != nil {
		p.failed = true
		return false, nil
	}
	usage := object(chunk["usage"])
	count(&p.input, usage["prompt_tokens"])
	count(&p.output, usage["completion_tokens"])
	token := false
	for _, choice := range list(chunk["choices"]) {
		d := object(object(choice)["delta"])
		p.content.WriteString(text(d["content"]))
		token = token || text(d["content"]) != "" || text(d["reasoning_content"]) != "" || text(d["reasoning"]) != ""
		for _, call := range list(d["tool_calls"]) {
			token = token || text(object(object(call)["function"])["arguments"]) != ""
		}
	}
	return token, nil
}

func (p *parser) anthropicEvent(event, payload string, hasData bool) (bool, error) {
	var msg map[string]any
	if hasData {
		var err error
		if msg, err = decode(payload); err != nil {
			return false, err
		}
	}
	if event == "" {
		event = text(msg["type"])
	}
	switch event {
	case "error":
		p.failed = true
	case "message_stop":
		p.done = true
	case "message_start":
		count(&p.input, object(object(msg["message"])["usage"])["input_tokens"])
	case "message_delta":
		count(&p.output, object(msg["usage"])["output_tokens"])
	case "content_block_delta":
		delta := object(msg["delta"])
		switch text(delta["type"]) {
		case "text_delta":
			p.content.WriteString(text(delta["text"]))
			return text(delta["text"]) != "", nil
		case "thinking_delta":
			return text(delta["thinking"]) != "", nil
		case "input_json_delta":
			return text(delta["partial_json"]) != "", nil
		}
	}
	return false, nil
}

// measures are the derived metrics of a successful call; nil means "cannot be known".
type measures struct {
	ttft, itl *float64 // milliseconds
	tps       *float64 // output tokens per second
}

func millis(d time.Duration) float64 { return float64(d) / float64(time.Millisecond) }

func (p *parser) measure(start, end time.Time) measures {
	var m measures
	if p.tokens > 0 {
		v := millis(p.first.Sub(start))
		m.ttft = &v
	}
	if p.output == nil {
		return m
	}
	if *p.output >= 2 && p.tokens >= 2 {
		v := millis(p.last.Sub(p.first)) / float64(*p.output-1)
		m.itl = &v
	}
	if seconds := end.Sub(start).Seconds(); seconds > 0 {
		v := float64(*p.output) / seconds
		m.tps = &v
	}
	return m
}
