// Needs no server: checks that the extension is in the binary and reports a refused connection.
import { check } from 'k6';
import { request } from 'k6/x/maxoperf-llm';

export const options = { thresholds: { checks: ['rate==1'] } };

export default function () {
  const r = request({
    provider: 'openai',
    baseURL: 'http://127.0.0.1:1/v1',
    model: 'none',
    messages: [{ role: 'user', content: 'hi' }],
    timeout: '5s',
  });
  check(r, { 'connect_error': (res) => !res.ok && res.errorCode === 'connect_error' });
}
