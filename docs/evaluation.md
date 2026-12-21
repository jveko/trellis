# Trellis evaluation harness

`cmd/trellis-eval` is an offline provider bake-off harness for measuring retrieval quality, latency, and cost tradeoffs without changing Trellis's production routing. It replays a fixed JSONL case set against every configured search provider, the default Trellis routed policy, and a per-query oracle, then produces a report and optional raw observation log.

Cost metrics are informational only; Trellis never chooses providers by cost. Costs come from `TRELLIS_<NAME>_COST` (default 0). The harness does not pass `TRELLIS_<NAME>_WEIGHT` to its `trellis_routed` aggregator; it uses the aggregator defaults (weight 1.0 per provider).

## Quick run

```bash
mise run build
./bin/trellis-eval \
  -cases cases.jsonl \
  -out observations.jsonl \
  -report report.md \
  -format markdown \
  -providers epochal,exa,firecrawl,parallel,tavily,you,arxiv \
  -concurrency 4 \
  -timeout 10s \
  -k 10
```

Or via mise:

```bash
mise run eval -- -cases cases.jsonl -format json -report report.json
```

A committed, deterministic benchmark case set lives at `benchmarks/cases.jsonl` (20 gold-labeled queries across `docs`, `research`, and `factual` strata, including long-tail research queries and a few exact short `gold_answer` labels; every case uses `max_results: 10`). Run it directly:

```bash
./bin/trellis-eval -cases benchmarks/cases.jsonl -format markdown -report report.md
```

The rendered report is always written to stdout; `-report` additionally writes the same bytes to a file. `-out` writes the raw observations JSONL.

### Flags

| Flag | Default | Meaning |
| --- | --- | --- |
| `-cases` | required (search/replay) | JSONL file of evaluation cases (non-empty; duplicate ids rejected) |
| `-observations` | — | Replay/rescore an existing observations JSONL offline against `-cases` and configured costs; no provider construction or network calls |
| `-extract-cases` | — | Extract cases JSONL `{id,url,stratum?}`; switches to extraction evaluation mode instead of search |
| `-out` | — | Write raw observations as JSONL for replay/audit (search/extract; rejected with `-observations`) |
| `-report` | — | Write the rendered report (JSON or Markdown per `-format`) to a file; stdout still receives the report |
| `-priority-out` | — | Write the benchmark-ranked single-provider priority order as comma-separated names (usable as `TRELLIS_PROVIDER_PRIORITY`); search/replay only |
| `-format` | `markdown` | `markdown` or `json` |
| `-providers` | all configured | Search: comma-separated subset of the registry search providers (`epochal,exa,firecrawl,parallel,tavily,you,arxiv`); unknown names error, unconfigured providers are skipped (arxiv requires `TRELLIS_ARXIV_ENABLED=true`), and at least one usable provider is required. Extract: optional subset of `firecrawl,parallel,you,exa,epochal,tavily,jina,native`; native is always included last as a keyless fallback |
| `-concurrency` | `4` | Worker pool size over (case, provider, routed) / (case, extractor) / judge jobs; must be >= 1 |
| `-timeout` | `10s` | Per-provider call timeout for direct baseline calls. The `trellis_routed` aggregator receives the same per-attempt timeout and additionally applies strategy deadlines and its outer budgets. In extraction mode this is the per-extractor, per-URL timeout |
| `-stratum` | — | Only evaluate cases in this stratum (trimmed; blank cases group under `default`; error if none match) |
| `-limit` | `0` | Evaluate at most N cases after filtering (`0` = all) |
| `-k` | `10` | Results requested per query when a case omits `max_results` (must be >= 1; values above 20 clamp to 20) |
| `-judge-model` | — | Optional OpenAI-compatible judge model for search observations (empty disables judging) |
| `-judge-base-url` | env/default | Judge base URL; precedence is flag, `TRELLIS_NEWAPI_BASE_URL`, then `https://ai.porsed.com/v1` (judge-only env; the NEWAPI provider was removed) |
| `-judge-timeout` | `30s` | Per-observation judge HTTP timeout for search/judge calls |

Provider configuration comes from `config.FromEnv` (`TRELLIS_<NAME>_API_KEY(S)`, `_BASE_URL`, `_COST`, `_WEIGHT` is not applied to eval fusion). The harness exits non-zero if none are usable or if case input is invalid. Provider call errors are recorded per observation rather than aborting the run.

## Case JSONL

One JSON object per line:

```json
{"id":"q1","query":"go profile-guided optimization","stratum":"docs","gold_urls":[{"url":"https://go.dev/doc/pgo","grade":3},{"url":"https://pkg.go.dev/cmd/compile"}],"gold_answer":"...","freshness_class":"evergreen","max_results":10}
```

| Field | Required | Notes |
| --- | --- | --- |
| `id` | yes | Unique non-empty case identifier (duplicates rejected) |
| `query` | yes | Non-empty search query |
| `stratum` | no | Label used for per-stratum breakdown/filtering; blank/absent cases group under `default` |
| `gold_urls` | no | Array of objects `{url, grade}` (URL strings are not accepted); `url` required; `grade` 0–3 defaults to 1 when omitted; explicit 0 is valid; grades clamp 0–3 |
| `gold_answer` | no | Reference answer for answer-accuracy scoring |
| `freshness_class` | no | Loaded and retained for analysis (not mapped into provider query parameters or metrics) |
| `max_results` | no | Default 10, clamped 1–20; when present overrides `-k` for that case |

Empty/blank lines are ignored; a file with no cases returns `no cases found`. Missing/blank `id` or `query`, blank `gold_urls[].url`, or malformed JSON are load errors.

## Observation JSONL

Each completed `(case, provider)` call and each `(case, trellis_routed)` call produces one line:

```json
{"case_id":"q1","provider":"tavily","items":[...],"answer":"...","latency_ms":412.5,"timestamp":"2026-12-20T12:00:00Z"}
```

- `provider` is the policy label from the CLI: a single provider name or `trellis_routed`. `oracle` is synthesized by `ComputeReport`; reserved `oracle` rows passed into `ComputeReport` are validated for id/case/duplicates then ignored rather than used as inputs.
- `items` holds raw `provider.SearchResult` values from that call (empty/null for errors).
- `answer` is omitted when empty.
- `provider_used` is an optional extra field recording the routed response's `provider_used`; `ComputeReport` uses it for `trellis_routed` cost attribution when it matches a cost key.
- `latency_ms` is measured wall time; `error` is emitted only when the call failed; `timestamp` is UTC RFC3339.
- `judge_score` is an optional 0..1 score added when `-judge-model` is enabled and the judge call succeeds; `judge_error` records a failed judge call without discarding the observation or aborting the run. Oracle observations do not carry judge scores.
- Failed observations still count in `Requests`, `Errors`, latency percentiles, and per-case metric denominators, with quality 0. On replay, missing observations for a case are not counted in `Requests`/`Errors` but still count in metric denominators (quality 0).

`internal/eval.ComputeReport(cases, observations, costs)` is a pure function over the case list, observations, and cost map (`LoadObservations` parses the JSONL). Because observations contain the raw provider items/answer, the file can be re-scored offline (counterfactual replay, different gold labels, or recalculated costs) without re-calling providers.

## Offline replay/rescore

`-observations <path>` re-scores recorded observations without constructing providers or making network calls; provider API keys are not required. Costs still come from `TRELLIS_<NAME>_COST` via config env parsing, so recalculation is possible by changing env costs.

```bash
./bin/trellis-eval \
  -cases benchmarks/cases.jsonl \
  -observations observations.jsonl \
  -report report.json \
  -format json \
  -priority-out priority.txt
```

Replay validates duplicate case ids (`LoadCases`), duplicate `(case_id, provider)` observations (`LoadObservations`), and observations that reference a missing/unknown `case_id`. Missing observations for a case are allowed and scored as quality 0. `-stratum` and `-limit` filter the evaluated cases; observations for removed cases are ignored rather than erroring. `-judge-model` and `-out` are rejected in replay mode (replay is strictly offline).

## Policies

- **Single-provider baselines** — one policy per non-reserved provider label present in observations, sorted by name. Direct calls request `Query`, `MaxResults`, and `IncludeAnswer: true` (social/source fields were removed). Baseline and routed policies use separately constructed provider instances (separate key pools/circuit breakers), so one policy's failures/resets cannot affect another's results; baseline instances are shared across cases of the same run.
- **`trellis_routed`** — `search.NewAggregator` over its own provider instances with caching disabled (`CacheTTL: 0`), no extractor, default fusion weights, configured provider priority, and the configured search providers; each case calls `Search(Request{Query, MaxResults})` (default `include_answer` behavior) and records `Response.Results`/`Answer` under provider label `trellis_routed` with `provider_used` from the response.
- **`oracle`** — per-case synthetic upper bound: picks the non-error single-provider observation with the highest case quality (ties broken by alphabetically-first provider name). It reports requests = cases, errors = 0, zero latency/cost, regret 0.

## Metrics

JSON report output has shape `{"cases": N, "k": 10, "policies": [{"policy": "<name>", ...metrics..., "strata": {"<label>": {...metrics...}}}], "ranking": [{"rank": 1, "provider": "...", "quality_score": ..., ...}]}`. `k` is always `MetricK` (10) for report metrics; `strata` is always present when cases exist, with cases lacking a stratum grouped under `"default"`. Additional fields are additive: metrics include `ndcg10_ci95_low`/`ndcg10_ci95_high` and optional `judge_score`/`judge_cases`; ranking rows copy `ndcg10_ci95_low`/`ndcg10_ci95_high`. Markdown output renders a provider ranking table, the policy comparison table (with NDCG@10 CI95 and Judge Score columns), and per-stratum tables (stratum tables omit cost/regret/answer-substring/judge columns and include NDCG@10 CI95).

### Provider ranking and strongest-first priority

`RankProviders` ranks single-provider baseline policies (never `trellis_routed` or `oracle`) strongest-first using a quality-first score:

```
quality_score = (0.45*NDCG10 + 0.20*MRR + 0.20*Recall10 + 0.15*AnswerAccuracy)
                * (1 - ErrorRate)
```

Metrics are clamped to 0..1; costs are never used. Ties break by NDCG10, MRR, Recall10, AnswerAccuracy, lower ErrorRate, lower P95 latency, then provider name for determinism. `trellis-eval -priority-out <file>` writes the resulting provider order as a single comma-separated line; set `TRELLIS_PROVIDER_PRIORITY="$(cat <file>)"` when starting Trellis to route strongest-first (auto routing, fallbacks, provider ordering, blend base weights, `max`, `Explain`) while preserving explicit/content/verify capability gates. The routed evaluation policy uses the configured provider priority (the benchmark-derived default `epochal,exa,firecrawl,parallel,tavily,you,arxiv` or an env override); re-run the benchmark and regenerate the priority file whenever providers, weights, or routing change.

Metric denominators are the number of cases evaluated in the slice (all cases for the main report; stratum cases for a stratum table).

| Metric | Definition |
| --- | --- |
| `Requests` | Non-oracle: recorded observations (including error observations). `oracle`: number of evaluated cases |
| `Errors` / `ErrorRate` | Non-oracle: recorded observations with non-empty `error`; `ErrorRate = Errors / Requests`. `oracle`: 0 and 0. Missing observations on replay are not counted in Requests or Errors |
| `NDCG10` | Mean NDCG@K (K=10) over all evaluated cases: successful observations contribute graded NDCG (gain `2^grade − 1`, discount `log2(rank + 2)`, 0-based ranks, duplicate ranked URLs count only at first occurrence, normalized by ideal DCG over gold grades); failed/missing observations and cases without gold URLs contribute 0 |
| `NDCG10CI95Low` / `NDCG10CI95High` | Normal-approximation 95% confidence interval for `NDCG10` across evaluated cases: `mean ± 1.96 * sample_stddev / sqrt(n)` using per-case NDCG values (failed/missing cases contribute 0), clamped to 0..1. A single case has zero-width interval at the mean; empty slices are 0/0. The same fields are copied onto ranking rows |
| `JudgeScore` / `JudgeCases` | Optional: mean LLM judge score (0..1) over successfully judged non-error observations, with `judge_cases` as the denominator. Excluded observations include missing observations, failed provider calls, failed judge calls (`judge_error`), and oracle rows. Fields are omitted (zero) when the judge is disabled |
| `MRR` | Mean reciprocal rank of the first relevant (grade ≥ 1) URL across returned items over all evaluated cases; failed/missing observations, no match, or no relevant gold contribute 0 |
| `Recall10` | Mean fraction of distinct relevant gold URLs (grade ≥ 1) found in the top K=10 results over all evaluated cases; failed/missing observations or no relevant gold contribute 0 |
| `AnswerAccuracy` | Over evaluated cases with a non-empty normalized `gold_answer` (reported as optional `answer_cases`): fraction where a successful observation's answer matches after normalization (lowercase, Unicode letters/digits tokens joined by single spaces). Failed/missing observations count as incorrect. `AnswerSubstringAccuracy` is an additional diagnostic counting exact or either-direction substring containment |
| `DuplicateRate` | Mean over all evaluated cases of each successful observation's `1 − unique normalized URLs / items` using `provider.NormalizeURL` (raw URL fallback for non-normalizable URLs; non-URL items treated as distinct); failed/missing observations and empty item lists contribute 0 |
| `P50LatencyMS` / `P95LatencyMS` | Nearest-rank percentiles over latencies of recorded observations (including error observations; missing observations and oracle have none → 0) |
| `CostPerCase` | Total observation cost / number of evaluated cases. Cost lookup uses exact normalized keys from the cost map: `trellis_routed` tries `provider_used` then `policy`; other policies try `policy` then `provider_used`. Composite labels such as `blended(tavily+firecrawl)` are not decomposed and therefore cost 0 unless that literal key is configured |
| `CostPerCorrect` | Total observation cost / number of evaluated cases with quality > 0 (0 when none). `oracle` reports 0 |
| `OracleRegret` | Non-oracle: mean over all evaluated cases of `max(0, max_single_provider_case_quality − policy_case_quality)`; `oracle`: 0 |

**Case quality** (used for oracle, cost-per-correct, and regret): `0` when the observation is missing or failed; otherwise `1` when the case has a non-empty normalized `gold_answer` and the answer matches exactly under normalization; otherwise `NDCG(observation.items, gold_urls, 10)` in 0..1.

## Optional LLM judge

`-judge-model <model>` enables an optional OpenAI-compatible `/chat/completions` judge during a live search run (default disabled; no live judge calls are made unless the flag is set). The judge base URL resolves from `-judge-base-url`, then `TRELLIS_NEWAPI_BASE_URL`, then `https://ai.porsed.com/v1`. The API key resolves from `TRELLIS_NEWAPI_API_KEY`, then `NEWAPI_API_KEY`; a missing key is an error. These variables are read directly for the eval judge only; the NEWAPI provider was removed and the variables are not provider configuration. Requests use `Authorization: Bearer <key>` against `POST <base-url>/chat/completions` and a `-judge-timeout` (default 30s) per observation.

Every non-error search observation (single-provider baselines and `trellis_routed`, never provider-error rows or the synthesized oracle) is judged once with a concise rubric prompt containing the case query, `gold_answer`, `gold_urls`, observation `answer`, and top results (titles, URLs, snippets/content, truncated). The system prompt asks for a single JSON object `{"score": <number 0..1>}` scoring relevance and answer quality only; latency and cost are ignored. Response content may be plain or fenced JSON; the numeric `score` is parsed and clamped to 0..1. A failed HTTP/decode/timeout call records `judge_error` on the observation and does not abort the run; failed judge calls are excluded from `JudgeScore`/`JudgeCases`. `-judge-model` is rejected in offline `-observations` replay.

## Extraction evaluation mode

`-extract-cases <jsonl>` evaluates extraction providers separately per URL (the search mode is unchanged when `-extract-cases` is empty). Each JSONL line is:

```json
{"id":"e1","url":"https://go.dev/doc/pgo","stratum":"docs"}
```

`id` and `url` are required and ids must be unique; blank lines are ignored; `stratum` is optional and supports the same `-stratum`/`-limit` filters as search cases. Extractors are constructed from `config.FromEnv` keys/base URLs using the provider package constructors: configured `firecrawl`, `parallel`, `you`, `exa`, `epochal`, `tavily`, and `jina` extractors are added, with keyless `native` always appended last as a fallback. No search providers or search API keys are required, and `-cases`, `-observations`, `-judge-model`, and `-priority-out` cannot be combined with `-extract-cases`.

Each `(case, extractor)` pair is called independently with `ExtractQuery{URL, MaxChars: 8000, Formats: ["markdown"], OnlyMainContent: true}` under the `-timeout` per-call context (worker pool size `-concurrency`). An extraction succeeds when it returns no error and non-empty trimmed content; `content_runes` records the rune length of returned content and `latency_ms` the wall time. Failures record `error`, typed `error_code` (provider error code such as `not_found`, `rate_limited`, `timeout`, `no_usable_content`, plus `blocked_address`/`domain_not_allowed`/`invalid_url`), optional `http_status`, and `retryable`. `-out` writes these extraction observations as JSONL.

The JSON report has shape `{"cases": N, "extractors": [{"extractor": "...", "requests": ..., "successes": ..., "errors": ..., "success_rate": ..., "mean_content_runes": ..., "p50_latency_ms": ..., "p95_latency_ms": ...}], "ranking": [{"rank": 1, "extractor": "...", ...}]}`; Markdown renders the same ranking and metrics. Each extractor is evaluated over all cases (`requests = cases`; missing observations count as failures). `mean_content_runes` averages content runes over successful extractions only; latency percentiles are nearest-rank over recorded observations. Ranking is success rate (desc), mean content runes (desc), P95 latency (asc), P50 latency (asc), then extractor name. No cost metric is used or consulted.

## Interpreting results

- Use `trellis_routed` vs single-provider baselines to validate that default routing is not leaving quality on the table; OracleRegret isolates headroom for route-table/weight tuning.
- Use `trellis_routed` and single-provider NDCG/MRR/Recall differences across `stratum` to identify query classes where a provider or strategy performs better.
- Use latency percentiles and cost metrics as constraints/information, not routing objectives; the roadmap optimizes for maximum result quality.
- Evaluation calls are live provider calls and bill against provider quotas. Keep case sets focused and rerun after provider additions or route-table changes. Free-tier quotas can be low (e.g. Firecrawl free is 10 search requests/minute): the provider client retries 429s after `Retry-After` when the per-call timeout has budget, so use a larger `-timeout` (e.g. `90s`) and/or lower `-concurrency` on free-tier keys.
