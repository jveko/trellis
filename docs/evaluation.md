# Evaluation

`cmd/trellis-eval` is an offline provider bake-off harness for measuring retrieval quality,
latency, and cost tradeoffs without changing Trellis's production routing. It replays a fixed
JSONL case set against every configured search provider, the default Trellis routed policy,
and a per-query oracle, then produces a report and an optional raw observation log.

Cost metrics are informational only; Trellis never chooses providers by cost. Costs come from
`TRELLIS_<NAME>_COST` (default 0). Provider configuration comes from the same environment
variables as the server; see [configuration.md](configuration.md). The harness does not pass
`TRELLIS_<NAME>_WEIGHT` to its `trellis_routed` aggregator and uses the default weight 1.0 per
provider.

## Quick run

 ```bash
 mkdir -p bin
 go build -o bin/trellis-eval ./cmd/trellis-eval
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

`go run ./cmd/trellis-eval -cases ...` works the same way, and
`bash scripts/build-release.sh` builds all three binaries (`trellis`, `trellisctl`,
`trellis-eval`) with stripped static flags.

A committed, deterministic benchmark case set lives at `benchmarks/cases.jsonl` (20
gold-labeled queries across `docs`, `research`, and `factual` strata, including long-tail
research queries and a few exact short `gold_answer` labels; every case uses `max_results: 10`).
Run it directly:

```bash
./bin/trellis-eval -cases benchmarks/cases.jsonl -format markdown -report report.md
```

The rendered report is always written to stdout; `-report` additionally writes the same bytes
to a file, and `-out` writes the raw observations JSONL.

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
| `-providers` | all configured | Comma-separated subset of provider/extractor names; unknown names error. Per-mode rules below |
| `-concurrency` | `4` | Worker pool size over (case, provider, routed) / (case, extractor) / judge jobs; must be >= 1 |
| `-timeout` | `10s` | Per-provider call timeout for direct baseline calls. The `trellis_routed` aggregator receives the same per-attempt timeout and additionally applies strategy deadlines and its outer budgets. In extraction mode this is the per-extractor, per-URL timeout |
| `-stratum` | — | Only evaluate cases in this stratum (trimmed; blank cases group under `default`; error if none match) |
| `-limit` | `0` | Evaluate at most N cases after filtering (`0` = all) |
| `-k` | `10` | Results requested per query when a case omits `max_results` (must be >= 1; values above 20 clamp to 20) |
| `-judge-model` | — | Optional OpenAI-compatible judge model for search observations (empty disables judging) |
| `-judge-base-url` | env/default | Judge base URL; precedence is flag, `TRELLIS_NEWAPI_BASE_URL`, then `https://ai.porsed.com/v1` |
| `-judge-timeout` | `30s` | Per-observation judge HTTP timeout for search/judge calls |

`-providers` by mode:

- **Search:** a subset of the registry search providers,
  `epochal,exa,firecrawl,parallel,tavily,you,arxiv`. Unknown names error, unconfigured
  providers are skipped (`arxiv` requires `TRELLIS_ARXIV_ENABLED=true`), and at least one
  usable provider is required.
- **Replay:** filters which recorded observations are scored; `trellis_routed` is always kept.
  No provider keys are required.
- **Extract:** an optional subset of
  `firecrawl,parallel,you,exa,epochal,tavily,jina,native`; `native` is always included last as
  a keyless fallback.

Search provider keys come from `TRELLIS_<NAME>_API_KEY(S)` and base URLs from
`TRELLIS_<NAME>_BASE_URL` via `config.FromEnv`. The harness exits non-zero if no providers are
usable or if case input is invalid. Provider call errors are recorded per observation rather
than aborting the run.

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
| `gold_urls` | no | Array of `{url, grade}` objects (URL strings are not accepted); `url` required; `grade` 0–3 defaults to 1 when omitted; explicit 0 is valid; grades clamp 0–3 |
| `gold_answer` | no | Reference answer for answer-accuracy scoring |
| `freshness_class` | no | Loaded and retained for analysis (not mapped into provider query parameters or metrics) |
| `max_results` | no | Default 10, clamped 1–20; when present, overrides `-k` for that case |

Empty/blank lines are ignored; a file with no cases returns `no cases found`. Missing/blank
`id` or `query`, blank `gold_urls[].url`, or malformed JSON are load errors.

## Observation JSONL

Each completed `(case, provider)` call and each `(case, trellis_routed)` call produces one
line:

```json
{"case_id":"q1","provider":"tavily","items":[...],"answer":"...","latency_ms":412.5,"timestamp":"2026-12-20T12:00:00Z"}
```

- `provider` is the policy label from the CLI: a single provider name or `trellis_routed`.
  `oracle` is synthesized by `ComputeReport`; reserved `oracle` rows passed into
  `ComputeReport` are validated for id/case/duplicates then ignored rather than used as
  inputs.
- `items` holds raw `provider.SearchResult` values from that call (empty/null for errors).
- `answer` is omitted when empty.
- `provider_used` is an optional extra field recording the routed response's `provider_used`;
  `ComputeReport` uses it for `trellis_routed` cost attribution when it matches a cost key.
- `latency_ms` is measured wall time; `error` is emitted only when the call failed;
  `timestamp` is UTC RFC3339.
- `judge_score` is an optional 0..1 score added when `-judge-model` is enabled and the judge
  call succeeds; `judge_error` records a failed judge call without discarding the observation
  or aborting the run. Oracle observations do not carry judge scores.
- Failed observations still count in `Requests`, `Errors`, latency percentiles, and per-case
  metric denominators, with quality 0. On replay, missing observations for a case are not
  counted in `Requests`/`Errors` but still count in metric denominators (quality 0).

`internal/eval.ComputeReport(cases, observations, costs)` is a pure function over the case
list, observations, and cost map (`LoadObservations` parses the JSONL). Because observations
contain the raw provider items and answer, the file can be re-scored offline — counterfactual
replay, different gold labels, or recalculated costs — without re-calling providers.

## Offline replay/rescore

`-observations <path>` re-scores recorded observations without constructing providers or
making network calls; provider API keys are not required. Costs still come from
`TRELLIS_<NAME>_COST` via config env parsing, so recalculation is possible by changing env
costs.

```bash
./bin/trellis-eval \
  -cases benchmarks/cases.jsonl \
  -observations observations.jsonl \
  -report report.json \
  -format json \
  -priority-out priority.txt
```

Replay validates duplicate case ids (`LoadCases`), duplicate `(case_id, provider)`
observations (`LoadObservations`), and observations that reference a missing/unknown
`case_id`. Missing observations for a case are allowed and scored as quality 0. `-stratum` and
`-limit` filter the evaluated cases; observations outside the filter are ignored rather than
erroring. `-judge-model` and `-out` are rejected in replay mode (replay is strictly offline).

## Policies

- **Single-provider baselines** — one policy per non-reserved provider label present in
  observations, sorted by name. Direct calls request `Query`, `MaxResults`, and
  `IncludeAnswer: true`. Baseline and routed policies use separately constructed provider
  instances (separate key pools and circuit breakers), so one policy's failures or resets
  cannot affect another's results; baseline instances are shared across cases of the same run.
- **`trellis_routed`** — `search.NewAggregator` over its own provider instances with caching
  disabled (`CacheTTL: 0`), no extractor, default fusion weights, configured provider
  priority, and the configured search providers. Each case calls
  `Search(Request{Query, MaxResults})` and records `Response.Results`/`Answer` under the
  `trellis_routed` label with `provider_used` from the response.
- **`oracle`** — a per-case synthetic upper bound: picks the non-error single-provider
  observation with the highest case quality (ties broken by alphabetically-first provider
  name). It reports requests = cases, errors = 0, and zero latency/cost, with regret 0.

## Metrics

JSON report output has shape:

```json
{"cases": N, "k": 10, "policies": [{"policy": "<name>", "...": "metrics", "strata": {"<label>": {"...": "metrics"}}}], "ranking": [{"rank": 1, "provider": "...", "quality_score": 0.0}]}
```

`k` is always `MetricK` (10) for report metrics. `strata` is always present when cases exist,
with cases lacking a stratum grouped under `"default"`. Additional fields are additive: metrics
include `ndcg10_ci95_low`/`ndcg10_ci95_high` and optional `judge_score`/`judge_cases`; ranking
rows copy `ndcg10_ci95_low`/`ndcg10_ci95_high`. Markdown output renders a provider ranking
table, the policy comparison table (with NDCG@10 CI95 and Judge Score columns), and per-stratum
tables (stratum tables omit cost, regret, answer-substring, and judge columns).

Metric denominators are the number of cases evaluated in the slice: all cases for the main
report, and the stratum's cases for a stratum table.

| Metric | Definition |
| --- | --- |
| `Requests` | Non-oracle: recorded observations, including error observations. Oracle: number of evaluated cases |
| `Errors` / `ErrorRate` | Non-oracle: recorded observations with non-empty `error`; `ErrorRate = Errors / Requests`. Oracle: 0. Missing replay observations are not counted in either |
| `NDCG10` | Mean NDCG@10 over all evaluated cases; failed or missing observations, and cases without gold URLs, contribute 0 |
| `NDCG10CI95Low` / `NDCG10CI95High` | Normal-approximation 95% CI for `NDCG10` across evaluated cases, clamped to 0..1. Also copied onto ranking rows |
| `JudgeScore` / `JudgeCases` | Optional mean LLM judge score (0..1) over successfully judged non-error observations; `JudgeCases` is the denominator. Omitted when judging is disabled |
| `MRR` | Mean reciprocal rank of the first relevant (grade >= 1) URL over all evaluated cases |
| `Recall10` | Mean fraction of distinct relevant gold URLs found in the top 10 results over all evaluated cases |
| `AnswerAccuracy` | Over cases with a non-empty normalized `gold_answer` (`answer_cases`): fraction whose successful answer matches after normalization. Missing or failed observations count as incorrect |
| `AnswerSubstringAccuracy` | Additional diagnostic: exact match or either-direction substring containment after normalization |
| `DuplicateRate` | Mean of `1 - unique normalized URLs / items` per successful observation over all evaluated cases |
| `P50LatencyMS` / `P95LatencyMS` | Nearest-rank percentiles over recorded observation latencies, including errors; oracle has none → 0 |
| `CostPerCase` | Total observation cost / number of evaluated cases |
| `CostPerCorrect` | Total observation cost / number of evaluated cases with quality > 0 (0 when none). Oracle reports 0 |
| `OracleRegret` | Mean of `max(0, best_single_provider_case_quality - policy_case_quality)` over all evaluated cases; oracle reports 0 |

**NDCG details:** graded gain `2^grade - 1`, discount `log2(rank + 2)` over 0-based ranks;
duplicate ranked URLs count only at their first occurrence; normalized by ideal DCG over gold
grades. The confidence interval uses `mean ± 1.96 * sample_stddev / sqrt(n)` over per-case NDCG
values (failed/missing cases contribute 0). A single case has a zero-width interval at the
mean; empty slices are 0/0.

**Case quality** (used by oracle, cost-per-correct, and regret) is `0` when the observation is
missing or failed; otherwise `1` when the case has a non-empty normalized `gold_answer` and the
answer matches exactly under normalization; otherwise `NDCG(items, gold_urls, 10)` in 0..1.
Answer normalization lowercases and joins Unicode letters/digits as single-space tokens.

**Cost attribution:** lookup uses normalized keys from the cost map. `trellis_routed` tries
`provider_used`, then `policy`; other policies try `policy`, then `provider_used`. Composite
labels such as `blended(tavily+firecrawl)` are not decomposed and cost 0 unless that literal
key is configured.

### Provider ranking and strongest-first priority

`RankProviders` ranks single-provider baseline policies (never `trellis_routed` or `oracle`)
strongest-first using a quality-first score:

```text
quality_score = (0.45*NDCG10 + 0.20*MRR + 0.20*Recall10 + 0.15*AnswerAccuracy)
                * (1 - ErrorRate)
```

Metrics are clamped to 0..1; costs are never used. Ties break by NDCG10, MRR, Recall10, lower
ErrorRate, lower P95 latency, then provider name for determinism. AnswerAccuracy is part of
`quality_score`, not a tie-break key.

`trellis-eval -priority-out <file>` writes the resulting provider order as a single
comma-separated line. Set `TRELLIS_PROVIDER_PRIORITY="$(cat <file>)"` when starting Trellis to
route strongest-first (auto routing, fallbacks, provider ordering, blend base weights, `max`,
`Explain`) while preserving explicit/content/verify capability gates. The routed evaluation
policy uses the configured provider priority (the default
`epochal,exa,firecrawl,parallel,tavily,you,arxiv` or an env override); re-run the benchmark and
regenerate the priority file whenever providers or routing weights change.

## Optional LLM judge

`-judge-model <model>` enables an optional OpenAI-compatible `/chat/completions` judge during a
live search run (disabled by default; no live judge calls are made unless the flag is set). The
judge base URL resolves from `-judge-base-url`, then `TRELLIS_NEWAPI_BASE_URL`, then
`https://ai.porsed.com/v1`. The API key resolves from `TRELLIS_NEWAPI_API_KEY`, then
`NEWAPI_API_KEY`; a missing key is an error. These variables are read directly for the eval
judge only; they are not provider configuration. Requests use `Authorization: Bearer <key>`
against `POST <base-url>/chat/completions` with a `-judge-timeout` (default 30s) per observation.

Every non-error search observation (single-provider baselines and `trellis_routed`, never
provider-error rows or the synthesized oracle) is judged once with a concise rubric prompt
containing the case query, `gold_answer`, `gold_urls`, observation `answer`, and top results
(titles, URLs, snippets/content, truncated). The system prompt asks for a single JSON object
`{"score": <number 0..1>}` scoring relevance and answer quality only; latency and cost are
ignored. Response content may be plain or fenced JSON; the numeric `score` is parsed and
clamped to 0..1. A failed HTTP/decode/timeout call records `judge_error` on the observation
and does not abort the run; failed judge calls are excluded from `JudgeScore`/`JudgeCases`.
`-judge-model` is rejected in offline replay mode.

## Extraction evaluation mode

`-extract-cases <jsonl>` evaluates extraction providers separately per URL (search mode is
unchanged when `-extract-cases` is empty). Each JSONL line is:

```json
{"id":"e1","url":"https://go.dev/doc/pgo","stratum":"docs"}
```

`id` and `url` are required and ids must be unique; blank lines are ignored; `stratum` is
optional and supports the same `-stratum`/`-limit` filters as search cases. Extractors are
constructed from `config.FromEnv` keys and base URLs: configured `firecrawl`, `parallel`,
`you`, `exa`, `epochal`, `tavily`, and `jina` extractors are added, with keyless `native`
always appended last as a fallback. No search providers or search API keys are required, and
`-cases`, `-observations`, `-judge-model`, and `-priority-out` cannot be combined with
`-extract-cases`.

Each `(case, extractor)` pair is called independently with
`ExtractQuery{URL, MaxChars: 8000, Formats: ["markdown"], OnlyMainContent: true}` under the
`-timeout` per-call context (worker pool size `-concurrency`). An extraction succeeds when it
returns no error and non-empty trimmed content; `content_runes` records the rune length of
returned content and `latency_ms` the wall time. Failures record `error`, typed `error_code`
(provider error codes such as `not_found`, `rate_limited`, `timeout`, `no_usable_content`,
plus `blocked_address`/`domain_not_allowed`/`invalid_url`), optional `http_status`, and
`retryable`. `-out` writes these extraction observations as JSONL.

The JSON report has shape:

```json
{"cases": N, "extractors": [{"extractor": "...", "requests": 0, "successes": 0, "errors": 0, "success_rate": 0.0, "mean_content_runes": 0.0, "p50_latency_ms": 0.0, "p95_latency_ms": 0.0}], "ranking": [{"rank": 1, "extractor": "..."}]}
```

Markdown renders the same ranking and metrics. Each extractor is evaluated over all cases
(`requests = cases`; missing observations count as failures). `mean_content_runes` averages
content runes over successful extractions only; latency percentiles are nearest-rank over
recorded observations. Ranking is success rate (descending), mean content runes (descending),
P95 latency (ascending), P50 latency (ascending), then extractor name. No cost metric is used
or consulted.

## Interpreting results

- Use `trellis_routed` versus single-provider baselines to validate that default routing is not
  leaving quality on the table; `OracleRegret` isolates headroom for routing and weight tuning.
- Compare `trellis_routed` and single-provider NDCG/MRR/Recall across `stratum` values to find
  query classes where a provider or strategy performs better.
- Treat latency percentiles and cost metrics as constraints and information, not routing
  objectives; routing is tuned for result quality first.
- Evaluation calls are live provider calls and bill against provider quotas. Keep case sets
  focused and rerun after provider additions or routing changes. Free-tier quotas can be low
  (for example, Firecrawl free is 10 search requests/minute): the provider client retries 429s
  after `Retry-After` when the per-call timeout has budget, so use a larger `-timeout` (for
  example, `90s`) and/or lower `-concurrency` on free-tier keys.

Before changing the harness, run `go test -race ./...`, or `bash scripts/ci.sh` for the full
lint and test gate. See [architecture.md](architecture.md) for the routing and fusion pipeline
being evaluated, [performance.md](performance.md) for local-path measurements, and
[configuration.md](configuration.md) for provider and cost variables.
