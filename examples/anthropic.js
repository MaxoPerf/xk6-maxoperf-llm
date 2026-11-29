// Anthropic Messages API. LLM_BASE_URL is without /v1.
//   ./k6 run -e LLM_BASE_URL=https://api.anthropic.com -e LLM_API_KEY=... -e LLM_MODEL=... anthropic.js
import { check } from 'k6';
import { request } from 'k6/x/maxoperf-llm';

export const options = {
  vus: 2,
  iterations: 4,
  thresholds: { llm_ttft: ['p(95)<2000'], llm_request_failed: ['rate<0.01'] },
};

export default function () {
  const r = request({
    provider: 'anthropic',
    baseURL: __ENV.LLM_BASE_URL,
    apiKey: __ENV.LLM_API_KEY,
    model: __ENV.LLM_MODEL,
    messages: [{ role: 'user', content: 'Say hello' }],
    body: { max_tokens: 64 },
    name: 'chat',
    timeout: '60s',
    ttftRow: true, // adds a "chat [ttft]" row next to "chat"
  });
  check(r, { 'got an answer': (res) => res.ok && res.content !== '' });
  if (r.ok) console.log(`ttft ${r.ttft_ms} ms, ${r.output_tokens} output tokens`);
}
