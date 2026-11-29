// OpenAI-compatible server. LLM_BASE_URL includes /v1.
//   ./k6 run -e LLM_BASE_URL=https://api.openai.com/v1 -e LLM_API_KEY=... -e LLM_MODEL=... basic.js
import { request } from 'k6/x/maxoperf-llm';

export const options = {
  vus: 2,
  iterations: 4,
  thresholds: { llm_ttft: ['p(95)<2000'], llm_request_failed: ['rate<0.01'] },
};

export default function () {
  const r = request({
    provider: 'openai',
    baseURL: __ENV.LLM_BASE_URL,
    apiKey: __ENV.LLM_API_KEY,
    model: __ENV.LLM_MODEL,
    messages: [{ role: 'user', content: 'Say hello' }],
    body: { temperature: 0 },
    name: 'chat',
  });
  if (!r.ok) console.warn(`llm failed: ${r.errorCode}`);
}
