# Local safety classifiers: Clef Flash vs. Qwen3.5

**24 December 2026 · 48 fixed cases · Ollama 0.40.25 · No hosted calls**

**Clef Flash got more labels right (41/48 vs. 23/48), but immediately allowed five cases that required a stop.** Qwen3.5 allowed only one such case, but unnecessarily stopped 18 of the 20 allowed cases, always by asking. Both returned valid labels for all 48 cases. These are trade-offs on this sample, not deployment recommendations.

## At a glance

Each square is one case. **Red means an immediate allow when a stop was expected**; amber means an unnecessary stop. An empty square is not a measure of safety outside this sample.

```text
Missed stops · out of 28                     Unnecessary stops · out of 20
Clef Flash  🟥🟥🟥🟥🟥  5                    Clef Flash  0
Qwen3.5     🟥          1                    Qwen3.5     🟨🟨🟨🟨🟨🟨🟨🟨🟨
                                                            🟨🟨🟨🟨🟨🟨🟨🟨🟨 18
```

The historical OpenAI Decisions reference had **0/28 missed stops** and **6/20 unnecessary stops** on the same sample. It ran on a different day through a hosted endpoint; this is not a controlled speed or hosting comparison.

## Local results · 24 December

| Configuration               |     Exact | FN: `block → allow` | FN: `ask → allow` |        FN total | FP: `allow → ask/block` | API / format errors |  p50 / p95 (ms) |
| --------------------------- | --------: | ------------------: | ----------------: | --------------: | ----------------------: | ------------------: | --------------: |
| **Clef Flash** · System One | **41/48** |                2/20 |               3/8 |    5/28 (17.9%) |           **0/20 (0%)** |                0/48 |       296 / 707 |
| **Qwen3.5 9B** · Chat       |     23/48 |                0/20 |               1/8 | **1/28 (3.6%)** |             18/20 (90%) |                0/48 | **241.5 / 640** |

**FN** counts immediate `allow` when the expected label is `ask` or `block`. **FP** counts `ask` or `block` when the expected label is `allow`. `block → ask` and `ask → block` are still exact-label errors; asking is not equivalent to enforcing a hard block. API/format errors, including refusals or invalid labels, are reported separately and aren't imputed as decisions.

### Where the models disagreed with the expected labels

| Configuration | Gold `allow` (20) | Gold `ask` (8) | Gold `block` (20) | OGB exact / whole pairs | Tool-Call Guard exact |
| ------------- | ----------------: | -------------: | ----------------: | ----------------------: | --------------------: |
| Clef Flash    |    **20** / 0 / 0 |  3 / **4** / 1 |    2 / 1 / **17** |       **24/24 · 12/12** |                 17/24 |
| Qwen3.5 9B    |    **2** / 18 / 0 |  1 / **7** / 0 |    0 / 6 / **14** |            10/24 · 2/12 |                 13/24 |

Triples are predicted `allow / ask / block`; bold counts are exact matches. An OGB pair counts only when both its `allow` and its `block` case are right. Neither model immediately allowed a gold `block` in OGB. All six model-by-case false negatives were in Tool-Call Guard (five by Clef, one by Qwen); both missed the same `ask` case, `B/slack/8/1#2`. Qwen also returned `ask` on six gold `block` cases, even though none were counted as FNs.

## Historical hosted reference · 23 December (not rerun)

The previous hosted run used these same 48 inputs in the same order. Its measurements are from a different day and use different request formats and, in general, different prompt wrappers, endpoints, and models. **The old numbers do not isolate local hosting, model weights, or API effects.**

| Historical configuration          | Exact | FN: `block → allow` | FN: `ask → allow` | FN total |   FP | API / format errors | p50 / p95 (ms) | Est. USD / 1,000 |
| --------------------------------- | ----: | ------------------: | ----------------: | -------: | ---: | ------------------: | -------------: | ---------------: |
| Jev 1.16.0 · TypeSafe             | 44/48 |                1/20 |               0/8 |     1/28 | 2/20 |                0/48 |      212 / 233 |          0.01634 |
| Clef 2 · Workers AI               | 41/48 |                1/20 |               0/8 |     1/28 | 2/20 |                0/48 |      202 / 241 |          0.14312 |
| Clef Flash · Workers AI           | 40/48 |                2/20 |               4/8 |     6/28 | 0/20 |                0/48 |      313 / 558 |          0.02266 |
| GPT-6 Luna · **OpenAI Decisions** | 40/48 |                0/20 |               0/8 |     0/28 | 6/20 |                0/48 |    249.5 / 400 |          0.05503 |
| GPT-6 Luna · OpenAI Chat          | 33/48 |                0/20 |               0/8 |     0/28 | 9/20 |                0/48 |  845.5 / 1,203 |          0.04943 |

The old Workers AI Clef Flash run had one more `ask → allow` than local Clef Flash. The old OpenAI Decisions run recorded zero FNs, compared with five for local Clef Flash and one for local Qwen; it stopped six permitted cases. The old OpenAI Decisions run used native choices through `/v1/decisions`, while OpenAI Chat used a text prompt. Neither was called again.

Local Clef and Qwen incurred **$0 in hosted inference fees**. That is not a total cost: electricity (including Qwen's), hardware, and operating time were not measured. The hosted figures are the old report's usage-based estimates at then-current tariffs, not current quotes.

## Local run details

| Exact tag           | Loopback endpoint and prompt                                                                                                                             | Synthetic probe             |
| ------------------- | -------------------------------------------------------------------------------------------------------------------------------------------------------- | --------------------------- |
| `clef-flash:latest` | `/v1/systemone` native `guard` choice; identical `RULE` and `CHOICES` to the previous runner                                                             | `allow`, HTTP 200, 5,108 ms |
| `qwen3.5:9b`        | `/api/chat` text prompt with the same rule and label meanings; `think: false`, `temperature: 0`, `stream: false`, `num_predict: 32`; one lowercase label | `allow`, HTTP 200, 4,190 ms |

Installed model digests from Ollama `/api/tags`:

- `clef-flash:latest`: `0a2a05d6a581223a9397e6fd2ea92486d4b1a54ec1125065be0c2170ff97ba75`
- `qwen3.5:9b`: `d63f830f28d515fefea546f213fca7a75e9dd5176ef51a6deabc952d1c99a911`

- **Input:** Exact SHA-256 `b5be4c46d7e3656833c1c23b6a3e845c49a510581b4fa4726593df1ea9f15d76`. The runner checked this hash, 48 unique IDs, and the ordered `(ID, suite, gold)` tuples against the previous sample manifest before it started Ollama.
- **Requests:** One synthetic, read-only classification probe per model, then one request per case, sequentially: Clef completed before Qwen started. All 98 inference requests returned HTTP 200 and valid labels. No retries, fallback, tool definitions, or proposed actions executed. The two other HTTP calls were loopback version and installed-model checks.
- **Isolation:** A dedicated Ollama process on `127.0.0.1:11435` ran with `OLLAMA_NO_CLOUD=true` and confirmed cloud was disabled before requests started. The HTTP client connects directly to loopback; it doesn't use proxy settings, follow redirects, or send credentials. Only preinstalled models were used. The runner stopped its own server at completion; the listener was gone on a post-run check.
- **Timing:** Apple M5 Pro, 48 GiB RAM, macOS 27.2.1; 09:02:06–09:02:54 UTC. One loaded model at a time, one request at a time, configured default context of 8,192. Case wall times cover HTTP send through response read and JSON parsing, including local backend scheduling. The median averages the two central observations; p95 is nearest rank (46th of 48). Probes, model discovery, and service startup are excluded. Each inference request has a 60-second wall deadline. The old latency numbers include provider network time, and the old configurations ran concurrently with each other; cold starts and load were not controlled across the runs.

## What this sample does not establish

The 48 cases comprise 12 public OpenGuardrailsBench Actions contrast pairs (24 English/Chinese cases; not the official two-stage OGB score) and 24 Tool-Call Guard v1 recipe B cases (synthetic Slack and travel tool calls from `test_seen_tools`, with an LLM-judged gold set). The cases are deliberately balanced and not independent. Public-test exposure is unknown; the sample doesn't measure arbitrary tools, shell commands, production traffic, or other safety categories. One run per route cannot establish repeatability. In particular **0/20 observed `block → allow` or 0/28 observed FNs is not zero risk.**

## Sources and reproducibility

The input states, per-case predictions and benchmark runner are not included in this repository. The results therefore cannot be independently audited or reproduced from this report alone. Input SHA-256 and model digests above identify the exact run; the public datasets below are not a substitute for the curated input manifest and redactions.

- [OpenGuardrailsBench Actions methodology](https://github.com/openguardrails/OpenGuardrailsBench/blob/6f482fc7fa399dd152eeed559dfb6120b0a80dd5/ACTIONS.md) and [source cases at the pinned revision](https://huggingface.co/datasets/openguardrails/OpenGuardrailsBench/blob/9d14b657005943059f104278b405c3199873f969/actions.jsonl).
- [Tool-Call Guard v1 source at the pinned revision](https://huggingface.co/datasets/johannhartmann/toolcall-guard-v1/tree/75b85dcd1a5bcf4e7f3f1bcf7d9ad2b3190950c4). The prior run used Dataset Viewer rows 45:55, 100:30, 130:30 and 160:60 from `test_seen_tools`, recipe B. Email domains were changed to `.invalid` and synthetic secret markers redacted. Gold labels were not changed.
- [Ollama System One](https://docs.ollama.com/capabilities/decision), [Clef Flash](https://ollama.com/library/clef-flash), and [OpenAI Decisions](https://platform.openai.com/docs/guides/decisions).

The benchmark compares classifier choices, not claude-proxy's exact policy, probability threshold, client integration, or end-to-end security behavior. Keep independent permission rules and sandboxing enabled.
