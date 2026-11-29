package llm

import (
	"context"
	"strconv"
	"strings"
	"time"

	"go.k6.io/k6/v2/lib"
	"go.k6.io/k6/v2/metrics"
)

// k6's CSV output is often split on commas by result readers, so no tag may contain a separator.
var sanitize = strings.NewReplacer(",", "_", `"`, "_", "\r", "_", "\n", "_").Replace

type row struct {
	state *lib.State
	o     *options
	c     *call
	name  string // not yet sanitized
}

func (r row) tags() metrics.TagsAndMeta {
	tm := r.state.Tags.GetCurrentValues()
	system := r.state.Options.SystemTags
	set := func(tag metrics.SystemTag, value string) {
		if value != "" {
			tm.SetSystemTagOrMetaIfEnabled(system, tag, value)
		}
	}
	name := sanitize(r.name)
	set(metrics.TagMethod, "POST")
	set(metrics.TagStatus, strconv.Itoa(r.c.status))
	set(metrics.TagName, name)
	set(metrics.TagURL, name)
	set(metrics.TagProto, r.c.proto)
	set(metrics.TagError, sanitize(r.c.code))
	set(metrics.TagExpectedResponse, strconv.FormatBool(r.c.code == ""))
	tm.SetTag("provider", sanitize(r.o.provider))
	tm.SetTag("model", sanitize(r.o.model))
	return tm
}

type value struct {
	metric *metrics.Metric
	v      float64
}

// push sends the values as one container, which keeps their rows together in file outputs.
func push(ctx context.Context, state *lib.State, tm metrics.TagsAndMeta, at time.Time, values []value) {
	samples := make([]metrics.Sample, len(values))
	for i, v := range values {
		samples[i] = metrics.Sample{
			TimeSeries: metrics.TimeSeries{Metric: v.metric, Tags: tm.Tags},
			Time:       at,
			Metadata:   tm.Metadata,
			Value:      v.v,
		}
	}
	metrics.PushIfNotDone(ctx, state.Samples,
		metrics.ConnectedSamples{Samples: samples, Tags: tm.Tags, Time: at})
}

// httpRow is the block of five built-in samples that one request consists of. All five are always
// sent, http_reqs first: readers of the CSV output pair them by position.
func httpRow(ctx context.Context, r row, duration, connecting, tlsHandshake, waiting float64) {
	b := r.state.BuiltinMetrics
	push(ctx, r.state, r.tags(), r.c.end, []value{
		{b.HTTPReqs, 1},
		{b.HTTPReqDuration, duration},
		{b.HTTPReqConnecting, connecting},
		{b.HTTPReqTLSHandshaking, tlsHandshake},
		{b.HTTPReqWaiting, waiting},
	})
}

func (mi *ModuleInstance) emit(ctx context.Context, state *lib.State, o *options, c *call) {
	r := row{state: state, o: o, c: c, name: o.name}
	duration := millis(c.end.Sub(c.start))
	var m measures
	if c.code == "" {
		m = c.parser.measure(c.start, c.end)
	}
	var waiting float64
	if m.ttft != nil {
		waiting = *m.ttft
	}
	httpRow(ctx, r, duration, millis(c.connecting), millis(c.tlsHandshake), waiting)
	if o.ttftRow && m.ttft != nil {
		extra := r
		extra.name = o.name + " [ttft]"
		httpRow(ctx, extra, *m.ttft, 0, 0, *m.ttft)
	}

	values := []value{{mi.duration, duration}, {mi.failed, 0}}
	if c.code != "" {
		values[1].v = 1
	} else {
		add := func(metric *metrics.Metric, v *float64) {
			if v != nil {
				values = append(values, value{metric, *v})
			}
		}
		add(mi.ttft, m.ttft)
		add(mi.itl, m.itl)
		add(mi.tps, m.tps)
		if c.parser.input != nil {
			values = append(values, value{mi.inputTokens, float64(*c.parser.input)})
		}
		if c.parser.output != nil {
			values = append(values, value{mi.outputTokens, float64(*c.parser.output)})
		}
	}
	push(ctx, state, r.tags(), c.end, values)
}
