/** Types for the k6 extension `k6/x/maxoperf-llm`. */

export interface Options {
  /** Wire format of the server. */
  provider: 'openai' | 'anthropic';
  /** openai: includes `/v1`. anthropic: without `/v1`. */
  baseURL: string;
  model: string;
  messages: object[];
  /** Sent as `Authorization: Bearer` (openai) or `x-api-key` (anthropic). */
  apiKey?: string;
  /** Extra request body fields. They never replace `model`, `messages` or `stream`. */
  body?: Record<string, unknown>;
  /** Sample name. Default: the request URL. */
  name?: string;
  /** Duration string or milliseconds. Default `'120s'`. */
  timeout?: string | number;
  /** openai only: ask the server to report token usage. Default `true`. */
  includeUsage?: boolean;
  /** Also record a `<name> [ttft]` sample. Overrides env `MAXOPERF_LLM_TTFT_ROW=1`. */
  ttftRow?: boolean;
}

export type ErrorCode =
  | `http_${number}`
  | 'provider_error'
  | 'stream_truncated'
  | 'timeout'
  | 'connect_error';

/** A metric that the server's answer does not allow to compute is `undefined`. */
export interface Result {
  ok: boolean;
  errorCode: ErrorCode | null;
  /** HTTP status, 0 when no response headers arrived. */
  status: number;
  /** Concatenated text deltas; partial when the call failed. */
  content: string;
  duration_ms?: number;
  ttft_ms?: number;
  input_tokens?: number;
  output_tokens?: number;
  inter_token_latency_ms?: number;
  output_tokens_per_second?: number;
}

/** Sends one streaming request. A failed request does not throw; invalid options do. */
export function request(options: Options): Result;

declare const llm: { request: typeof request };
export default llm;
