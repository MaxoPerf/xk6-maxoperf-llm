# maxoperf-llm for k6

`k6/x/maxoperf-llm` load-tests LLM streaming APIs (OpenAI-compatible and Anthropic) with k6 and
measures time to first token, inter-token latency and token rates. `k6/http` reads the whole response
before returning, so it cannot see those. No telemetry; it talks only to the URL you give it.

## Build

It is a k6 extension, so you build your own k6 binary with [xk6](https://github.com/grafana/xk6).
Docker is enough. The commands below build a Linux binary; add `-e GOOS=darwin` (and `-e GOARCH=arm64`
on Apple silicon) for macOS.

k6 1.8.1, from the release tarball:

```bash
curl -fLO https://github.com/MaxoPerf/load-testing-plugins/releases/download/k6-llm-v0.1.0/xk6-maxoperf-llm-v1src-0.1.0.tar.gz
tar xzf xk6-maxoperf-llm-v1src-0.1.0.tar.gz
docker run --rm -u "$(id -u):$(id -g)" -v "$PWD:/xk6" grafana/xk6:1.5.1 \
  build v1.8.1 --with github.com/MaxoPerf/xk6-maxoperf-llm=./v1src
```

k6 2.x, from a source checkout:

```bash
git clone https://github.com/MaxoPerf/load-testing-plugins
docker run --rm -u "$(id -u):$(id -g)" -v "$PWD:/xk6" grafana/xk6:1.5.1 \
  build v2.4.0 --with github.com/MaxoPerf/xk6-maxoperf-llm=./load-testing-plugins/k6/llm
```

Then `./k6 run script.js`.

A binary built this way contains only the extensions you gave to `xk6 build`. Stock k6 can fetch some
extensions on its own when a script imports them; that may not work together with this one, so add
every extension your script needs as another `--with`.

k6 is licensed under AGPL-3.0. This extension is Apache-2.0, but a k6 binary that includes it is a k6
binary: if you distribute it, follow the AGPL-3.0 terms.

## Example

```js
import { request } from 'k6/x/maxoperf-llm';

export const options = {
  vus: 2,
  iterations: 4,
  thresholds: { llm_ttft: ['p(95)<2000'], llm_request_failed: ['rate<0.01'] },
};

export default function () {
  const r = request({
    provider: 'openai',
    baseURL: __ENV.LLM_BASE_URL, // openai includes /v1, anthropic does not
    apiKey: __ENV.LLM_API_KEY,
    model: __ENV.LLM_MODEL,
    messages: [{ role: 'user', content: 'Say hello' }],
    name: 'chat',
  });
  if (!r.ok) console.warn(`llm failed: ${r.errorCode}`);
}
```

Runnable scripts are in [`examples/`](examples).

## Options

`request(options)` sends one request and blocks until the stream ends, like `http.post`.

| Option | Default | Meaning |
| --- | --- | --- |
| `provider` | required | `openai` or `anthropic` |
| `baseURL` | required | `http(s)` URL without credentials, query or fragment; openai includes `/v1`, anthropic does not |
| `model` | required | model name |
| `messages` | required | non-empty array in the provider's format |
| `apiKey` | none | `Authorization: Bearer` or `x-api-key`; surrounding whitespace is removed |
| `body` | none | extra body fields, such as `temperature`; they never replace `model`, `messages` or `stream` |
| `name` | request URL | value of the `name` and `url` tags |
| `timeout` | `'120s'` | total time per call, connect included; a duration string or milliseconds |
| `includeUsage` | `true` | openai only: ask for token usage; turn off for servers that reject `stream_options` |
| `ttftRow` | env `MAXOPERF_LLM_TTFT_ROW=1` | also record `<name> [ttft]`; when given, it wins over the env |

Invalid options throw an error that names the option and never its value. Anthropic requests get
`max_tokens: 1024` unless you set it. Redirects are not followed.

## Result

`{ ok, errorCode, status, content, duration_ms, ttft_ms, input_tokens, output_tokens,
inter_token_latency_ms, output_tokens_per_second }`

A failed request does not throw: `ok` is `false`, `errorCode` is set and the only metric is
`duration_ms`. A metric that cannot be computed from what the server sent is `undefined`; nothing is
estimated. `status` is 0 when no response headers arrived.

| `errorCode` | Meaning |
| --- | --- |
| `http_<status>` | any status outside 2xx |
| `provider_error` | an error event or malformed data in the stream |
| `stream_truncated` | the stream closed without its end marker |
| `timeout` | `timeout` reached, also while connecting |
| `connect_error` | no response: DNS, refused connection, TLS failure, blocked address |

A call interrupted because the test is stopping is not recorded.

## Metrics

| Metric | Type | Recorded | Meaning |
| --- | --- | --- | --- |
| `llm_duration` | Trend (ms) | every call | send start to end marker, or to the failure |
| `llm_request_failed` | Rate | every call | share of failed calls |
| `llm_ttft` | Trend (ms) | success | send start to the first text, reasoning or tool-call token |
| `llm_inter_token_latency` | Trend (ms) | success, at least 2 output tokens and 2 token events | (last token event - first) / (output tokens - 1) |
| `llm_output_tokens_per_second` | Trend | success, usage reported | output tokens / duration |
| `llm_input_tokens`, `llm_output_tokens` | Counter | success, usage reported | as counted by the server |

Every call also records `http_reqs`, `http_req_duration`, `http_req_connecting`,
`http_req_tls_handshaking` and `http_req_waiting`, so summaries and dashboards built for HTTP show LLM
calls too. `http_req_waiting` is the time to first token, and 0 when there is none.

Tags: your VU tags, `method`, `status`, `name`, `url` (same as `name`), `proto`, `error` (the error
code), `expected_response`, `provider` and `model`. In the values the extension sets, commas, double
quotes and line breaks become `_`, so that CSV results stay readable by simple tools.

With the TTFT row, a second set of the five `http_*` samples is recorded under `<name> [ttft]` with
duration = waiting = time to first token. It counts in request totals.

## Differences from `k6/http`

- Duration starts just before the request is sent, so `http_req_duration` includes DNS, connect and
  TLS time. Native `k6/http` excludes connect and TLS.
- These calls do not feed `http_req_failed`, are not shown by `--http-debug` and are not part of
  `http.batch`. Use `llm_request_failed` in thresholds.
- `options.rps`, `hosts`, `blacklistIPs`, `blockHostnames`, TLS settings, connection reuse, `userAgent`
  and `data_sent` / `data_received` apply as usual.

Time is measured in the load generator: a CPU-saturated generator inflates `ttft_ms`. Watch its CPU
before trusting the numbers.

## Versions

| k6 | Source | Tested with |
| --- | --- | --- |
| 1.8.1 | `xk6-maxoperf-llm-v1src-<version>.tar.gz` (same code, k6 1.x import paths) | xk6 1.5.1 |
| 2.x (2.4.0 tested) | this directory | xk6 1.5.1 |

## Development

In the [plugin repository](https://github.com/MaxoPerf/load-testing-plugins),
`scripts/test.sh k6/llm` builds and tests everything in Docker.

## Run it at scale on MaxoPerf

[Run it at scale on MaxoPerf](https://www.maxoperf.com).

Apache-2.0. An independent extension for k6; not endorsed by the k6 project or its owners.
