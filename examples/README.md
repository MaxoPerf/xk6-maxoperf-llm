# Examples

Build a k6 binary with the extension first (see the [main README](../README.md#build)).

| Script | What it shows | Run |
| --- | --- | --- |
| `basic.js` | OpenAI-compatible server, thresholds on TTFT and failures | `./k6 run -e LLM_BASE_URL=https://api.openai.com/v1 -e LLM_API_KEY=$KEY -e LLM_MODEL=$MODEL basic.js` |
| `anthropic.js` | Anthropic format, the result object, the extra TTFT row | `./k6 run -e LLM_BASE_URL=https://api.anthropic.com -e LLM_API_KEY=$KEY -e LLM_MODEL=$MODEL anthropic.js` |
| `smoke.js` | no server needed: the binary has the extension | `./k6 run smoke.js` |

Real requests to a paid API cost money; start with few iterations.
