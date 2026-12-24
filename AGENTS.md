# AGENTS.md

This file tells an AI agent how to use and how to change this repository.
Human documentation is in `README.md` (Turkish) and `README.en.md` (English).

## What this repository is

`ibench` (Inference Bench) sends controlled load to one LLM inference endpoint and measures it.
The endpoint is a vLLM server or any server with the OpenAI chat completions API.
One benchmark writes two files:

- the **run file**: a JSON file with all measured numbers.
- the **report**: one HTML file with charts. The report opens without internet access.

## Rules

1. Do not compile. Use the prebuilt binary `./bin/ibench`.
2. Do not invent an endpoint URL, a model name or an SLO value. Ask the user for each missing value.
3. Write all output files to a writable directory. In an OpenShift pod, use `/tmp`.
4. Run one benchmark at a time. Two parallel benchmarks change the results of each other. Exception: a multi-target config with `"parallel": true`, when the user asks for it (see [Procedure: measure several targets](#procedure-measure-several-targets)).
5. Report only numbers that you read from the run file or from the command output.
6. Do not write an API key into a file. Put the API key in the `IBENCH_API_KEY` environment variable. For a secret in a custom header, write `${VAR}` in the config and set `VAR` in the environment.
7. Do not use `ibench mock` results as real measurements. The mock is a fake server for tests.

## Values that you need from the user

| Value | Config field | If the user gives no value |
|---|---|---|
| Endpoint address | `endpoint.url`, or `endpoint.name` + `endpoint.namespace` + `endpoint.port` | Ask. There is no default. |
| Model name | `model` | Leave `""`. `ibench` then uses the first model from `/v1/models`. |
| SLO for time to first token | `slo.ttft_ms` | Default 2000 ms. Tell the user that you used the default. |
| SLO for time per output token | `slo.tpot_ms` | Default 100 ms. Tell the user that you used the default. |
| API key | `IBENCH_API_KEY` environment variable | Use no key. |
| Extra HTTP headers (gateway key, tenant id, Host) | `endpoint.headers` | Send no extra headers. |
| Prompt size | `dataset.input_tokens`, `dataset.output_tokens` | Default 512 input tokens and 256 output tokens. |

## Procedure: measure an endpoint

Do these steps in this sequence.

### 1. Get the binary

```bash
git clone --depth 1 https://github.com/mustafacavusoglu/inference-bench.git
cd inference-bench
./bin/ibench version
```

The last command prints the version, for example `0.4.2`.
`bin/ibench` is a shell script. It reads `uname -m` and starts `bin/ibench-linux-amd64` or `bin/ibench-linux-arm64`.
Both binaries are static Linux binaries. They need no Go, no Python and no packages.

If the pod has no `git`, copy one binary into the pod from a different machine:

```bash
oc exec <pod> -- uname -m          # x86_64 → amd64, aarch64 → arm64
oc cp bin/ibench-linux-amd64 <pod>:/tmp/ibench
oc exec <pod> -- /tmp/ibench version
```

### 2. Write the config

If vLLM runs on the same machine at port 8000 and the user wants the reference measurement, use `base.json` and do not change its values. The results stay comparable only with the same values.

If not, copy `config.example.json` to `/tmp/config.json`. Then change these fields:

- `name`: a short label for this run. The report shows this label.
- `endpoint`: see [Endpoint types](#endpoint-types).
- `model`, `slo`, `dataset`: the values from the user.

All other fields have defaults. See [Config fields](#config-fields).

### 3. Do a short test run first

A short test run finds a wrong URL or a wrong key in some seconds.
Make a copy of the config with a small load:

```bash
sed 's/"levels": *\[[^]]*\]/"levels": [1]/; s/"requests_per_stage": *[0-9]*/"requests_per_stage": 5/' /tmp/config.json > /tmp/smoke.json
./bin/ibench run -f /tmp/smoke.json -o /tmp/smoke-run.json
echo "exit code: $?"
```

Continue only if the exit code is `0`. If the exit code is not `0`, see [Errors](#errors).

### 4. Do the full run

```bash
./bin/ibench run -f /tmp/config.json -o /tmp/run.json -html /tmp/report.html
echo "exit code: $?"
```

The run can take many minutes. Each load level stops after `requests_per_stage` requests are complete.
Level 1 is the slowest level, because it sends one request at a time.
If your command tool has a time limit, start the command in the background and write the output to a log file.
`ibench` prints one progress line each 5 seconds on stderr:

```text
ölçüm  aşama 2/7  seviye 2  19/64
```

This line means: measurement, load level 2 of 7, level value 2, 19 of 64 requests complete.
`ibench` saves the run file after each load level. Thus a stopped run keeps the completed levels.

### 5. Read the result

`ibench run` prints a table on stdout. The column labels are Turkish:

| Column | Meaning |
|---|---|
| `seviye` | Load level: concurrent requests in `concurrency` mode, requests per second in `rate` mode |
| `istek/s` | Requests per second. A warmup request that overlaps the measured window counts with the part inside the window, thus `istek/s` × output tokens ≈ `çıkış tok/s`. With a long `TTFT`, `çıkış tok/s` is up to about 10% higher. |
| `çıkış tok/s` | Output tokens per second for the full system |
| `TTFT p50`, `TTFT p95` | Time to first token in ms |
| `TPOT p50`, `TPOT p95` | Time per output token in ms |
| `goodput` | Percentage of requests that were in the SLO |
| `hata` | Number of failed requests |
| `← SLO içi en yüksek` | Mark on the highest load level that is in the SLO. This level is the SLO capacity. |

If no row has the mark, no load level was in the SLO.

A load level is in the SLO when these three conditions are true:

- `ttft.p95` is not more than `slo.ttft_ms`.
- `tpot.p95` is not more than `slo.tpot_ms`.
- `errors` is not more than 1% of `requests`.

If a level has two rows (the confirm stage of `load.search`), both rows must be in the SLO.

### 6. Give the result to the user

Tell the user these values. Read them from the table or from the run file:

- the SLO capacity (load level) and the output tokens per second at that level.
- the highest output tokens per second and its load level.
- `TTFT p95` and `TPOT p95` at the SLO capacity.
- the number of failed requests.
- each warning line. A warning line starts with `uyarı:`.

Copy the report out of the pod for the user:

```bash
oc cp <pod>:/tmp/report.html report.html
oc cp <pod>:/tmp/run.json run.json
```

## Procedure: measure several targets

Use this procedure when the user wants to measure two or more models or endpoints with the same settings.
One config file with `targets` makes one run for each target.

1. Copy `multi.example.json` to `/tmp/multi.json`.
2. Write the shared settings one time at the top level: `name` (the group label), `dataset`, `load`, `slo`.
3. Write one object in `targets` for each target. Each target must have `endpoint`. A target can also have `name`, `model`, `models`, `slo`, `dataset`, `load`, `ignore_eos`, `extra_body` and `seed`. Other fields in a target cause exit code `2`.
4. Set `parallel`:
   - `false` (default): `ibench` measures the targets one after the other. Use this value if the user does not tell you a different value.
   - `true`: `ibench` measures all targets at the same time. Use this value only when the user wants to know how the targets change the results of each other (shared GPUs or one shared gateway), or the total capacity. The CPU and the network of the client are shared too. Tell the user this.
5. Do a short test run first (see step 3 of the procedure above, and use `-o /tmp/smoke-multi`).
6. Do the full run:

```bash
./bin/ibench run -f /tmp/multi.json -o /tmp/multi-out
echo "exit code: $?"
```

`-o` is a directory. Do not use `-html`: the exit code is then `2`.
The directory gets these files:

| File | Contents |
|---|---|
| `<target>.json` | The run file of one target. `<target>` is the target `name`; characters other than `A-Z a-z 0-9 . _ -` become `-`. |
| `<target>.html` | The normal report of one target (the same as `-html` of a single run). |
| `summary.json` | `targets[]`: `name`, `status`, `error`, `run_file`, `model`, `errors`, `recommended_level` (SLO capacity), `recommended_out_tok_per_s`, `recommended_ttft_p95_ms`, `recommended_tpot_p95_ms`, `peak_out_tok_per_s`. Also `id`, `name`, `parallel`. |
| `comparison.html` | The comparison report of all targets that have data. |

Stdout has the table of load levels for each target, and then one summary table with one row for each target.
Give the user the values from step 6 of the procedure above for each target.

Rules for the config:

- Maximum 8 targets.
- Target names must be different. A target without `name` gets the name `hedef-N`.
- An object in a target is merged with the shared object field by field. Example: a target with `"slo": {"ttft_ms": 1500}` keeps `slo.tpot_ms` from the top level. A list, for example `load.levels`, is replaced.
- A target with `load.search` replaces the shared `load.levels`, and a target with `load.levels` replaces the shared `load.search`. Each target searches independently.
- To measure one endpoint at several input lengths, use `dataset.input_tokens_sweep` instead of `targets`. See [Multi-turn chat and input-length sweep](#multi-turn-chat-and-input-length-sweep).
- Same prompts: by default (`"same_prompts": true`) all targets get the same prompt texts. One group seed (the shared `seed`, or a seed that `ibench` draws) sets the prompt content of every target. The word count of a synthetic prompt comes from the calibration of the first target. Only the nonce (the random words at the start of each user message) is different for each target, so two targets on one server do not get prefix-cache hits from each other. The input tokens per model still come from the server and change with the tokenizer. Tell the user this when you compare TTFT.
- A target with its own `seed` (different from the shared `seed`) gets its own prompts. `"same_prompts": false` (shared config only) gives each target its own seed. Use it only when the user asks for it.
- Each run file has `group.same_prompts` (true when the target got the shared prompts) and `group.prompt_seed`.

## Procedure: compare chosen models

Use this procedure when the user wants to measure several models and then see named comparisons between some of them (for example "Llama against Qwen", "latency of all three", "Llama now against last month"), in one command.

1. Copy `comparisons.example.json` to `/tmp/multi.json`. Write `targets` as in [Procedure: measure several targets](#procedure-measure-several-targets).
2. Write one object in `comparisons` for each comparison that the user asks for (1 to 16). Fields:

| Field | Meaning |
|---|---|
| `name` | Required. The report title. At most 100 characters. Each name must be different. |
| `targets` | Names of targets in `targets[]`. Exact match. A target without `name` is `hedef-N`; an input-length sweep gives `giriş <n>`. |
| `files` | Optional. Older run files. A relative path is relative to the directory of the config file. Only for `ibench run`, not for `ibench serve`. |
| `metrics`, `sections`, `plan` | Optional. The same as in `report.json` (see [Custom report](#custom-report)). |
| `baseline` | Optional. One member (a target name or one item of `files`). Each other member is compared with it, as `ibench compare` does. |
| `max_drop` | Optional, only with `baseline`. Default 10. The allowed drop in % of the SLO capacity and of the tok/s at the SLO. |

   A comparison must have 2 to 8 members (`targets` + `files`), with no repeats. Other fields cause exit code `2`.
3. Run it like a config with `targets`: `./bin/ibench run -f /tmp/multi.json -o /tmp/multi-out`. All comparisons are checked before the first request. An unknown target, a missing file, a file that is not a run file, an unknown metric or section, or a `baseline` that is not a member gives exit code `2` and a message that starts with `comparisons[<n>] ("<name>")`.
4. Outputs in the `-o` directory, in addition to the files of [Procedure: measure several targets](#procedure-measure-several-targets):

| File | Contents |
|---|---|
| `compare-<name>.html` | One report for each comparison. `<name>` is the comparison `name` with Turkish letters made ASCII and other characters made `-` (for example `compare-Llama-gecen-ay-bugun.html`). |
| `summary.json` | Also `comparisons[]`: `name`, `file` (empty when skipped), `members`, `skipped` (targets that did not get status `done`), `note`, and `gate`: `baseline`, `max_drop`, `failed` (members that fell more than `max_drop`), `note`. |

5. A target that did not get status `done` is left out of its comparisons. If fewer than 2 members are left, the comparison is skipped (`note` in `summary.json`). Tell the user which comparisons were skipped.
6. With `baseline`, stdout has one `ibench compare` table for each other member under the line `Karşılaştırma: <name>`. If a member fell more than `max_drop` %, the exit code is `3` (only when it would be `0` otherwise). Tell the user the members in `gate.failed`.
7. At the end, stdout lists the comparison files under `Karşılaştırmalar:`. Give the user these file names.

In `ibench serve`, `comparisons` without `files` is accepted. The history shows one link "Karşılaştır: <name>" for each comparison. The server does not check `baseline`.

## Multi-turn chat and input-length sweep

Multi-turn chat: use it when the user asks how a chat with a growing history behaves, or how much the prefix cache helps.

1. Copy `multiturn.example.json` to `/tmp/config.json`.
2. Set `dataset.turns` (turns per session), `dataset.think_time_ms` (pause of the user between turns) and `dataset.input_tokens` / `dataset.output_tokens`. These two are for one turn: the new user message and the reply of each turn. Ask the user for the values.
3. Run it like a normal config. Each turn counts as one request in `requests`, goodput and `requests_per_stage`. A load level is the number of concurrent sessions (`concurrency`) or of new sessions per second (`rate`).
4. Read `stages[].by_turn[]`: `turn`, `requests`, `ok`, `ttft` (`p50`, `p95`, ...), `in_tokens_mean`. Tell the user how `ttft.p95` changes from turn 1 to the last turn at each level, and `stages[].server.prefix_hit_pct` (if not `null`).

Input-length sweep: use it when the user asks how the input length changes the capacity (KV cache limit).

1. In a config without `targets`, set `dataset.input_tokens_sweep`, for example `[2048, 8192, 32768]`. Only with `dataset.type` `synthetic`. At most 8 values. Remove `dataset.input_tokens` or keep it: the sweep replaces it.
2. Run it like a config with `targets` (see [Procedure: measure several targets](#procedure-measure-several-targets)): `-o` is a directory. Each length is one target with the name `giriş <n>`.
3. A length where input + output tokens are more than `resolved.max_model_len` is not measured. Its status is `skipped` and its run file has the warning `Giriş uzunluğu <n> atlandı`. Tell the user which lengths were skipped. The exit code is `0` if all other lengths are `done`, and `1` if all lengths were skipped.
4. Give the user the SLO capacity and the tok/s at the SLO for each length from `summary.json` (`targets[].input_tokens`). A large drop between two lengths shows the KV cache limit.

## Procedure: measure an embedding or rerank model

Use this procedure when the user wants to size a RAG embedding or reranker model (vLLM). Ask the user which kind it is. Do not guess `api`.

1. Copy `embeddings.example.json` to `/tmp/config.json`. Set `api` to `"embeddings"` or `"rerank"`.
2. Set `dataset.input_tokens` (length of one text or document) and `dataset.batch_size` (embeddings: texts per request) or `dataset.documents` (rerank: documents per request). Use the values from the user. Defaults: batch 1, 16 documents.
3. Set `slo.e2e_ms` (p95 end-to-end time, default 1000 ms). Tell the user when you used the default. `slo.ttft_ms` and `slo.tpot_ms` are not used.
4. Run the short test run and the full run as for chat (steps 3 and 4 above).
5. The table has the columns `seviye`, `istek/s`, `öğe/s` (items per second: texts or documents), `giriş tok/s`, `E2E p50/p95/p99`, `goodput`, `hata`. There is no TTFT and TPOT. Report: the SLO capacity (load level), `öğe/s` at that level, the highest `öğe/s` and `E2E p95` at the SLO capacity.

Notes: the answer is not streamed, so only E2E exists (`ttft`, `tpot`, `itl` are `null`). A response with the wrong item count (not `batch_size` embeddings, not `documents` results) is a failed request. `dataset.type` must be `synthetic`. `ignore_eos` and `output_tokens` have no effect. The chat calibration is skipped; the token/word ratio comes from `usage` (1.3 if the server sends none).

## Capacity search

Use `load.search` when the user asks "how much load can this endpoint take in the SLO?" and gives no levels.

1. Copy `search.example.json` to `/tmp/config.json`. Remove `load.levels` if you start from another config: `levels` and `search` together are an error.
2. `ibench` measures `min`, then 2 × the level, until a level is not in the SLO or `max` is reached.
3. Then it measures the middle between the highest level in the SLO and the lowest level out of the SLO (whole numbers in `concurrency` mode, 2 significant digits in `rate` mode). It stops when the gap is 10% or less, or after `max_steps` stages.
4. With `"confirm": true`, it measures the found level once more with 2 × the requests. If that stage is not in the SLO, the result is the next lower level that was in the SLO, and `search.confirmed` is `false`.
5. Read `search.found_level` in the run file. `ibench run` also prints the line `otomatik arama: SLO içindeki en yüksek seviye <X>, <N> denemede bulundu`.

The rule "in the SLO" is the same rule as in [step 5](#5-read-the-result). Thus `found_level` is the same as the marked row of the table.

## Exit codes of `ibench run`

| Exit code | Meaning |
|---|---|
| `0` | The run is complete. The run file has status `done`. For a config with `targets`: all targets have status `done`. |
| `1` | The run failed or was stopped (stderr has a line that starts with `hata:`), or a result file (`-o`, `-html`) could not be written. For a config with `targets`: one or more targets did not get status `done`. |
| `2` | `-f` is missing, the config file is missing or not valid, or `-o` / `-html` is not writable (checked before the run). Stderr gives the reason. No request was sent. |
| `3` | Only with `-fail-under N`: the run is complete (status `done`), but the SLO capacity level is below N, or no load level met the SLO. For a config with `targets`: any target is under N. Also for a config with `comparisons`: a member fell more than `max_drop` % below the `baseline` of its comparison. Codes `1` and `2` win over `3`. Without `-fail-under` or a `baseline` this code never happens. |

`{id}` in the `-o` file name becomes a new run id. Example: `-o /data/runs/nightly-{id}.json`. Use it for scheduled runs (`openshift/cronjob-run.yaml`, `openshift/tekton-task.yaml`).

Exit codes of `ibench sweep`: `0` all variants have status `done`. `1` one or more variants failed or were stopped, or the original args of the OpenShift resource could not be restored. `2` the sweep config is not valid. Exit code `3` (a regression against a baseline) is not available yet.

`ibench help`, `-h` and `--help` print the usage on stdout with exit code `0`. `ibench version`, `-v` and `--version` print the version.
`ibench report` exits with `1` if the `-o` file cannot be written, and `2` for invalid input. `ibench compare` exits with `0` (no drop), `2` (invalid input) or `3` (see [Plan, CSV and gates](#plan-csv-and-gates)).

## Endpoint types

Set `endpoint.type` to one of these values.

| `type` | Fields | When to use |
|---|---|---|
| `url` | `url` | The safest choice. Works from any machine. Use the base URL with or without `/v1`. |
| `service` | `name`, `namespace`, `port`, `scheme` | In a pod. Makes `scheme://name.namespace.svc.cluster.local:port`. Needs no Kubernetes permission. |
| `route` | `name`, `namespace` | In a pod. Reads the Route host from the Kubernetes API. The service account must have permission to read Routes. |
| `pod` | `name`, `namespace`, `port`, `scheme` | In a pod. Reads the pod IP from the Kubernetes API. The service account must have permission to read pods. |
| `litellm` | `url`, `model` (necessary) | A LiteLLM proxy. |

Defaults: `port` 8080, `scheme` `http`, `verify_tls` `true`.
If you are not sure, use `url`.

Every endpoint type accepts `headers`: extra HTTP headers for each request to the endpoint.
`${VAR}` in a value is read from the environment by `ibench run`. If `VAR` is not set, the exit code is `2`.
A header in `headers` replaces the `Authorization` header from the API key. `Host` sets the request host.
The run file keeps only the header names. The values become `***`.

```json
{ "type": "url", "url": "https://gateway.example.com", "headers": { "X-Api-Key": "${GATEWAY_KEY}", "X-Tenant-Id": "team-a" } }
```

Examples:

```json
{ "type": "url", "url": "https://my-model-my-namespace.apps.example.com" }
```

```json
{ "type": "service", "name": "my-model-predictor", "namespace": "my-namespace", "port": 80, "scheme": "http" }
```

## Config fields

The full example is `config.example.json`. Fields that you do not write keep their defaults.

| Field | Default | Meaning |
|---|---|---|
| `name` | run id | Label in the report |
| `model` | first model from `/v1/models` | Model name in each request |
| `dataset.type` | `synthetic` | `synthetic` (random words of a set length), `sharegpt` (real conversations in the binary), `custom` or `multiturn` (chat sessions of synthetic text, see [Multi-turn chat and input-length sweep](#multi-turn-chat-and-input-length-sweep)) |
| `dataset.turns` | 4 | `multiturn` only: turns per session, 1 to 50 |
| `dataset.think_time_ms` | 0 | `multiturn` only: pause in ms after a reply, before the next turn is sent |
| `dataset.input_tokens_sweep` | none | List of input lengths. Makes one run for each length (a multi-target run). `synthetic` only, not together with `targets`. |
| `dataset.input_tokens` | 512 | Prompt length for `synthetic`. For `multiturn`: length of the new user message of each turn. |
| `dataset.output_tokens` | 256 | Output length. For `sharegpt` this is the maximum. |
| `dataset.input_std`, `dataset.output_std` | 0 | Standard deviation of the lengths |
| `load.mode` | `concurrency` | `concurrency` (constant number of open requests) or `rate` (requests per second) |
| `load.levels` | `[1, 2, 4, 8, 16, 32, 64]` | Load levels, measured one after the other. Do not use together with `load.search`. |
| `load.search` | none | Find the highest load level that meets the SLO, instead of `levels`. `{"min": 1, "max": 256, "max_steps": 8, "confirm": true}` (these are the defaults, except `confirm`, default `false`). Example: `search.example.json`. See [Capacity search](#capacity-search). |
| `load.min_duration_s` | 0 | Each stage continues to send requests until it has run this number of seconds, also after `requests_per_stage`. Set 60 when GPU data comes from Prometheus/DCGM (scraped each 15–30 s). 0 = the stage stops after `requests_per_stage`. |
| `load.requests_per_stage` | 100 | Requests for each load level. In `concurrency` mode the level uses at least 4 × level requests, plus 1 warmup request for each concurrent request. |
| `load.warmup` | 4 | Requests before the measurement. These are not in the result. |
| `load.timeout_s` | 300 | Time limit for one request |
| `ignore_eos` | `true` | Makes each output have exactly `output_tokens` tokens (vLLM). If the server refuses this parameter, `ibench` disables it and gives a warning. |
| `slo.ttft_ms` | 2000 | SLO for p95 time to first token |
| `slo.tpot_ms` | 100 | SLO for p95 time per output token |
| `api` | `chat` | `chat` (streaming chat completions), `embeddings` (`POST /v1/embeddings`) or `rerank` (`POST /v1/rerank`). Set it yourself; there is no auto-detection. See [Procedure: measure an embedding or rerank model](#procedure-measure-an-embedding-or-rerank-model). |
| `dataset.batch_size` | 1 | `api: embeddings`: texts in one request, each `dataset.input_tokens` long |
| `dataset.documents` | 16 | `api: rerank`: documents in one request, each `dataset.input_tokens` long |
| `slo.e2e_ms` | 1000 (only for `embeddings` and `rerank`) | SLO for p95 end-to-end time. It replaces `slo.ttft_ms` and `slo.tpot_ms` for these kinds. |
| `endpoint.verify_tls` | `true` | Set `false` for a self-signed certificate |
| `endpoint.headers` | none | Extra HTTP headers, `{"Name": "value"}`. `${VAR}` is read from the environment. |
| `endpoint.metrics_url` | `<endpoint>/metrics` | vLLM metrics URL. It gets the API key and the headers only if it is the same server as the endpoint (scheme, host and port). |
| `prometheus.enabled` | `true` | GPU data from the cluster Prometheus (DCGM). If not available, the result is a warning. |
| `prometheus.url` | in-cluster Thanos | Only the in-cluster Thanos gets the service account token. For a different URL, put its bearer token in the `IBENCH_PROM_TOKEN` environment variable. A user name, a password or a query string in this URL is an error. |
| `local_gpu` | `true` | GPU data from `nvidia-smi` on the machine that runs `ibench`. If not available, the result is a warning. |
| `labels` | none | Free labels for this run, for example `{"gpu": "H100", "node_arch": "arm64", "quant": "fp8", "tp": "2"}`. At most 20 keys. A key has 1 to 40 characters of `a-z 0-9 _ . -`. A value has at most 120 characters. Ask the user for the values. Do not guess them. |
| `extra_body` | none | Object merged into every chat request, for example `{"chat_template_kwargs": {"enable_thinking": false}, "temperature": 0}`. At most 16 KB. The keys `model`, `messages`, `stream`, `stream_options`, `max_tokens`, `min_tokens`, `ignore_eos` are an error. |
| `models` | none | Model / LoRA mix instead of `model` (not both): `[{"name": "base", "weight": 3}, {"name": "sql-lora", "weight": 1}]`. Weight missing or 0 = 1. Each request picks a model by weight. A name that `/v1/models` does not list gives a warning. Ask the user for the names. |
| `tools`, `tool_choice` | none | OpenAI tools array (at most 64 KB) and tool choice, sent with every request. Example: `tools.example.json`. |
| `dataset.images` | none | `{"count": 1, "width": 512, "height": 512}`: each user message gets `count` (1–8) generated PNG images (16–2048 px, at most 4,194,304 pixels per request in total) for a vision model. Input token numbers then come only from the server `usage`. |
| `seed` | none (new seed for each run) | Random seed for the prompts. To send the same prompts again, copy `resolved.seed` of a run here. The prompts of each load level come from the seed and the level. In a config with `targets`, the shared `seed` is the seed of the group (see [Procedure: measure several targets](#procedure-measure-several-targets)). |

## Run file

The run file is JSON. These are the fields that you need:

| Field | Meaning |
|---|---|
| `status` | `done`, `failed` or `stopped`. In `ibench serve`, a target of a group that did not start yet has `queued`. `skipped`: a length of an input-length sweep that does not fit `max_model_len`. |
| `error` | Reason, when `status` is `failed` |
| `group` | Only for a target of a config with `targets`: `id`, `name`, `parallel`, `targets` (all target names), `same_prompts`, `prompt_seed`. `sweep` is `input_tokens` when the targets came from `dataset.input_tokens_sweep`. `comparisons` is the `comparisons` list of the config. |
| `warnings` | List of warning texts (Turkish) |
| `resolved.base_url`, `resolved.model` | The address and the model that `ibench` used |
| `resolved.seed` | The random seed of the prompts |
| `resolved.network` | `rtt_ms_min`, `rtt_ms_p50`, `rtt_ms_p95`: round trip time from `ibench` to the endpoint (10 small GET requests). `connect_ms`: TCP + TLS connect time. Absent if the endpoint did not answer the probe. |
| `resolved.ibench_version`, `resolved.client` | Version of `ibench`. `client` has `os`, `arch`, `cpus`, `hostname` of the machine that runs `ibench`. |
| `resolved.server_version`, `resolved.cache_config` | vLLM version (`GET /version`) and the labels of `vllm:cache_config_info` (`block_size`, `num_gpu_blocks`, `gpu_memory_utilization`, ...). Absent if the server gives none. |
| `config.labels` | The labels of the run. The report shows them. |
| `timeseries[]` | One point each second. `cpu_pct` (CPU of `ibench`, % of the available cores), `rx_bps` and `tx_bps` (wire bits per second), `lag_ms` (worst lateness of a 100 ms timer) describe the health of the client. |
| `stages[].client` | `cpu_pct_max`, `rx_mbps_max`, `tx_mbps_max` (megabits per second), `lag_ms_p99`. `null` if the stage was shorter than one second. |
| `stages[].network_ms` | Mean TTFT of the client minus mean TTFT of vLLM (`stages[].server.ttft_ms`), at least 0. This is the time outside vLLM: network, Route, gateway, proxy. `null` if the server TTFT is not known. |
| `config.slo.ttft_ms`, `config.slo.tpot_ms` | The SLO values of this run |
| `stages[]` | One object for each load level, in the sequence of the run. With `load.search` the levels are not in increasing order, and the confirm stage repeats a level. |
| `search` | Only with `load.search`. `found_level`: the highest level that meets the SLO (`null` if `min` does not meet it). `probes[]`: `level`, `pass`, `confirm` for each stage, in the sequence of the run. `confirmed`: `true` if the confirm stage also met the SLO. |
| `stages[].level` | Load level |
| `stages[].requests`, `stages[].ok`, `stages[].errors` | Request counts. These do not include the warmup requests. |
| `stages[].warmup_requests` | In `concurrency` mode: the first request of each concurrent request. These are not in the latency numbers. |
| `stages[].out_tok_per_s` | Output tokens per second |
| `stages[].items_per_s` | Only for `api` `embeddings` / `rerank`: texts or documents per second. For these kinds `ttft`, `tpot`, `itl` are `null`, `out_tok_per_s` is 0, and `in_tok_per_s` is the input tokens per second from `usage`. The SLO is `slo.e2e_ms` on `e2e.p95`. |
| `stages[].ttft`, `stages[].tpot`, `stages[].e2e` | Objects with `mean`, `min`, `max`, `p50`, `p90`, `p95`, `p99`. Unit: ms. These are `null` if all requests failed. In `rate` mode, TTFT and E2E start at the scheduled send time. Thus they include the wait in `stages[].client_queue`. |
| `stages[].goodput_pct` | Percentage of requests in the SLO |
| `stages[].by_model` | Only with `models`: one object for each model: `model`, `requests`, `ok`, `errors`, `ttft`, `tpot` |
| `stages[].tool_call_pct` | Only with `tools`: percentage of successful requests whose answer had `tool_calls` |
| `stages[].error_samples` | The most frequent error texts with their counts |
| `stages[].by_turn` | Only for `multiturn`: one object for each turn: `turn`, `requests`, `ok`, `ttft` (`mean`, `p50`, `p95`, ...), `in_tokens_mean`. Warmup requests are not in it. |

## Compare two runs

`ibench report` with two or more run files makes one comparison report:

```bash
./bin/ibench report /tmp/run-amd64.json /tmp/run-arm64.json > /tmp/compare.html
```

To compare an amd64 node with an arm64 node, change only one thing between the two runs.
Keep the config the same. Give each run a different `name`, for example `amd64` and `arm64`.
The CPU of the machine that runs `ibench` also has an effect on the result.

## Custom report

Use a custom report when the user names the runs and the metrics that they want to see.
Copy `report.example.json` and change these fields:

- `title`: the report title. Optional.
- `runs`: 1 to 8 run files. Each item is a file name, or `{"file": "...", "name": "..."}`. `name` is the label in the report. A relative path is relative to the directory of the report file.
- `metrics`: metric names. Get the valid names with `./bin/ibench report -metrics`. Do not invent a name.

```bash
./bin/ibench report -f /tmp/report.json > /tmp/report.html
echo "exit code: $?"
```

- `sections`: optional. The parts of the report and their sequence: `summary`, `charts`, `table`, `insights`, `timeline`, `kpis`. If you do not write it, the report has `summary`, `charts` and `table`.

Exit code `2` means that the report file is not valid. Stderr gives the reason, for example `bilinmeyen metrik` (unknown metric) or `bilinmeyen bölüm` (unknown section).
The report shows a warning box for each metric that no run has. Each table has the buttons "CSV indir" (CSV download) and "Markdown kopyala" (copy as Markdown).

## Plan, CSV and gates

Capacity plan. Add `plan` to the run config, or to `report.json` (the report `plan` replaces the `plan` of the runs). All fields are optional:

| Field | Meaning |
|---|---|
| `plan.target_users` | Target concurrent users. Used when `load.mode` is `concurrency`. |
| `plan.target_rps` | Target requests per second. Used when `load.mode` is `rate`. |
| `plan.gpus_per_replica` | GPUs of one replica. If not set: `gpus` (config), then `resolved.gpus`, then 1. |
| `plan.gpu_hour_cost`, `plan.currency` | Price of one GPU hour (default currency `USD`). |
| `gpus` (config, not in `plan`) | GPU count of the measured replica, when DCGM gives no count. |

Replicas = `ceil(target / SLO capacity)`. GPUs = replicas × GPUs per replica. Cost per 1M output tokens = `gpu_hour_cost × gpus_per_replica / (tok/s at the SLO × 3600) × 1e6`.
If no load level met the SLO, ibench prints `SLO'yu sağlayan yük seviyesi yok` and calculates nothing.
`ibench run` prints the block `Kapasite planı` below the table. The report has a section with the same name.
Give the user only the numbers from this block. The plan is an estimate: it assumes that replicas scale in a straight line.

## Errors

Most messages are Turkish. Find the message text in this table.

| Message contains | Meaning | What to do |
|---|---|---|
| `küme dışında çalışıyor` | `ibench` is not in a pod, and the type is `route` or `pod` | Use type `url` |
| `yetki yok` | The service account has no permission to read the Route or the pod | Use type `service` or type `url` |
| `bulunamadı` | The Route or the pod does not exist | Check `name` and `namespace` |
| `/v1/models yanıtı okunamadı` | The address is not an OpenAI-compatible server | Check `endpoint.url`. Use the base URL of the model server. |
| `model adı yok ve /v1/models boş döndü` | The server gave no model list | Set `model` |
| `HTTP 401` or `HTTP 403` | The API key is missing or wrong | Set `IBENCH_API_KEY`, or the header that the gateway needs in `endpoint.headers` |
| `endpoint.headers` | A header name or value is not valid, or a `${VAR}` is not set | Read the message. Set the environment variable, or fix the header. |
| `HTTP 404` | The URL or the model name is wrong | Check `endpoint.url` and `model` |
| `x509` or `certificate` | The TLS certificate is not trusted | Set `"verify_tls": false` in `endpoint` |
| `erişilemiyor`, `connection refused` or `no such host` | `ibench` cannot connect to the endpoint. The address is wrong, or a NetworkPolicy blocks the pod. | Check the address from the pod with `curl <url>/v1/models` |
| `exec format error` | The binary is for a different CPU | Use `./bin/ibench`, or the binary for the output of `uname -m` |
| `Permission denied` when you start the binary | The file is not executable, or the directory does not permit execution | Run `chmod +x`, or copy the binary to `/tmp` |
| `read-only file system` | The output directory is not writable | Write to `/tmp` |
| `uyarı: GPU telemetrisi` | Warning only. No GPU data is available. | Continue. The latency and throughput numbers are valid. |
| `uyarı: vLLM /metrics okunamadı` | Warning only. No server metrics are available. The key and the headers go only to a `metrics_url` on the same server as the endpoint. | Continue. The report has no queue, prefill and KV cache data. To get it, use a `metrics_url` that needs no key. |
| `0.4.1 öncesi sürümle ölçülmüş` | `compare` or `baseline`, embeddings and rerank only: one of the runs is from an old version with a low `öğe/s`. Exit code `2`. | Measure the old run again with this version. |
| `metadata adresine istek engellendi` | The address is link-local (for example `169.254.169.254`). `ibench` refuses these addresses. | Use the address of the model server |
| `küme dışında çalışıyor: kümeden model listesi` | `serve` only: "Kümeden seç" works only when `ibench serve` runs in a pod | Enter the endpoint by hand |
| `güncellenemedi` or `hazır olmadı` or `rollout ilerlemiyor` | `sweep` with `runtime: openshift`: the patch was refused (no permission: `openshift/rbac-sweep.yaml` is not applied), or the rollout did not become ready in `ready_timeout_s` | Tell the user. Do not apply RBAC yourself. |
| `özgün argümanlar geri yüklenemedi` | `sweep` with `runtime: openshift`: the original args are not restored | Tell the user at once. The original args are in the first log line of the sweep. |
| `içinde kullanıcı:parola veya sorgu` or `geçersiz: http:// veya https://` | An address in the config contains a secret, or it is not a valid `http(s)` address. Exit code `2`. | Remove the secret from the address. Use `IBENCH_API_KEY`, `endpoint.headers` or `IBENCH_PROM_TOKEN`. |
| `adıyla erişim kapalı` | `serve` only, without `IBENCH_TOKEN`: the page was opened by a domain name that is not in `IBENCH_HOSTS` | Open it by IP address or `localhost`, or add the name to `IBENCH_HOSTS` |
| `prefix cache'inden geldi` | Warning only. The server had the prompts in its cache. `TTFT` is too low. | Do not report the TTFT of that level. Remove `seed` from the config and measure again. |
| `kararlı yüke ulaşmadan aşama bitti` | Warning only. The `rate` stage was too short. The latency and the SLO result can be too good. | Set `load.min_duration_s` to the value in the message and measure again |
| `ölçüm gürültülü olabilir` | Warning only. A level below the SLO capacity was not in the SLO. | Tell the user. Measure again with more `requests_per_stage` before you report the capacity. |
| `ısınma isteği başarısız` | Warning only. Warmup requests failed. They are not in `hata`. | Tell the user. Show the error in the message. |
| `namespace ... izinli değil` | `serve` only: the namespace is not in `IBENCH_NAMESPACES` | Use a namespace from the list, or ask the administrator |
| `Yetkisiz: IBENCH_TOKEN gerekli` | `serve` only: the API needs the token | Send `Authorization: Bearer <token>`, or open `/?token=<token>` once in the browser |
| `max_model_len` in a warning | Input tokens + output tokens are more than the model limit. For `multiturn`: `turns × (input_tokens + output_tokens)` of the last turn. | Decrease `dataset.input_tokens` or `dataset.output_tokens` (or `dataset.turns`) |
| `Giriş uzunluğu ... atlandı` | Warning only. A length of `dataset.input_tokens_sweep` does not fit `max_model_len`. Its run has status `skipped`. | Tell the user. The other lengths are measured. |
| `akış yarıda kesildi` | The response stream stopped before its end. A proxy timeout or a pod restart can cause this. | Check the gateway timeouts and the model pod |
| `ignore_eos uygulanmadı` | The server stopped before `output_tokens` tokens, although `ignore_eos` is on | Tell the user. Set `"ignore_eos": false` if the server does not support it. |
| `gpu_selector boş` | Warning only. The GPU numbers are for all GPUs of the cluster. | Set `prometheus.gpu_selector`, for example `exported_namespace="my-models"` |
| `istemci doyuma ulaştı` | Warning only. In the named load level, the CPU of `ibench` was at 85% or more, or its timers were more than 50 ms late. The result can be limited by the client, not by the model. | Tell the user. Run `ibench` on a machine with more CPU cores, or on a second machine, and measure the level again. Do not report that level as the capacity of the model. |
| `labels` | The config has more than 20 labels, a key that is not `a-z 0-9 _ . -` (1 to 40 characters), or a value longer than 120 characters. Exit code `2`. | Fix the labels. |
| `birden çok pod'dan` | Warning only. The vLLM metrics do not agree with the requests. The server breakdown of that level is not in the result. | Set `endpoint.metrics_url` to the metrics of one pod |

If a message is not in this table, show the full message to the user. Do not guess the cause.

## Try the tool without an endpoint

Use the mock server only to learn the commands or to test a change in this repository:

```bash
./bin/ibench mock -addr 127.0.0.1:8000 &
```

Then use `"endpoint": { "type": "url", "url": "http://127.0.0.1:8000" }` in the config.
Stop the mock server after the test.

## Other commands

| Command | What it does |
|---|---|
| `./bin/ibench serve -addr :8080 -data /tmp/ibench-data` | Web interface with a form, live progress, run history and reports. Environment: `IBENCH_TOKEN` (the API needs this bearer token), `IBENCH_HOSTS` (without a token: domain names that `serve` accepts; IP addresses, `localhost` and names without a dot always work), `IBENCH_NAMESPACES` (allowed namespaces for `service`/`route`/`pod`; empty = all), `IBENCH_BEHIND_PROXY=1` (behind oauth-proxy: the run owner comes from `X-Forwarded-User`; only the owner or a user in `IBENCH_ADMINS` can stop or delete the run). |
| `./bin/ibench report run.json > report.html` | Makes the report again from a run file. `-o report.html` writes a file instead of stdout. |
| `./bin/ibench report -f report.json > report.html` | Makes a custom report. See [Custom report](#custom-report). |
| `./bin/ibench report -metrics` | Lists the metric names for `report.json` |
| `./bin/ibench run -f config.json -fail-under 32` | CI gate: exit code `3` if the SLO capacity level is below 32, or if no level meets the SLO. See [Plan, CSV and gates](#plan-csv-and-gates). |
| `./bin/ibench compare old-run.json new-run.json -max-drop 10` | Prints the base, the new value and the % change of SLO capacity, tok/s at the SLO, peak tok/s, and TTFT p95 / TPOT p95 at the shared levels. Exit code `3` if SLO capacity or tok/s at the SLO fell more than `-max-drop` % (default 10). Exit code `2` for a missing file or different load modes. |
| `./bin/ibench report -csv run1.json run2.json -o out.csv` | One CSV row for each run and load level. With `-f report.json`, the `metrics` of the file are extra columns. |
| `./bin/ibench run -f multi.json -o outdir` | A config with `targets`. See [Procedure: measure several targets](#procedure-measure-several-targets). In `ibench serve`, `POST /api/runs` accepts the same config: each target becomes one stored run with the id `<group>-N`. A group is active until all targets are complete. A stop request for one run of the group stops the full group. |
| `./bin/ibench sweep -f sweep.json -o outdir` | Starts a vLLM container one time for each flag variant and measures each. Needs podman or docker and a GPU on the same machine. Do not use this in a pod. In `matrix`, `true` adds the bare flag and `false` leaves the flag out (`"negate_false": true` in `server` gives `--no-<flag>`). |
| `./bin/ibench sweep` with `"server": {"runtime": "openshift", "kind": "InferenceService" or "Deployment", "name", "namespace", "container"}` | In a pod only. Patches the args of the vLLM container one time for each variant, waits for the rollout, measures `bench.endpoint` (required), and restores the original args at the end. Each variant restarts the model. Needs `openshift/rbac-sweep.yaml` in the model namespace. Do this only when the user asks for it, and tell the user about the downtime first. |
| `GET /metrics` (`serve`) | Prometheus gauges of the newest finished run for each name + model: `ibench_slo_capacity_level`, `ibench_out_tok_per_s_at_slo`, `ibench_peak_out_tok_per_s`, `ibench_ttft_p95_ms_at_slo`, `ibench_run_timestamp_seconds`. Needs `IBENCH_TOKEN` as bearer token when it is set. |
| `GET /api/discover?namespace=<ns>` (`serve`) | In a pod only. Lists InferenceServices, and Services and Routes that look like model servers, with an `endpoint` object for the config. Without `namespace`: all `IBENCH_NAMESPACES`. |

## Web interface and API of `ibench serve`

The UI is one file, `web/index.html`. Its code uses `esc()` for every run-derived string. Routes (all except `/`, `/healthz` and `/static/` need `IBENCH_TOKEN`; every `POST`/`DELETE` must come from the page itself, see `sameOrigin`; without a token and oauth-proxy the `Host` must be known, see `knownHost`):

| Route | Meaning |
|---|---|
| `POST /api/resolve` | Test an endpoint, list its models |
| `POST /api/runs` | Start one run, or a group (config with `targets`/`parallel`/`comparisons`). Reply `{id, group?}`. `409` while a run or group is active. `400` for `comparisons[].files`: the server never reads a path from a user. |
| `GET /api/groups/{gid}/compare/{i}` | Report of comparison `i` of the group (`group.comparisons`), from its `done` runs. `409` with fewer than 2, `404` for an unknown group or index. Code: `comparisons.go`. |
| `GET /api/runs?q=&group=&limit=&offset=` | List. Always a JSON array, newest first; `X-Total-Count` = matches before paging. `q` matches id, name, model, owner, group name and `key=value` labels. Items of finished runs are cached by file name + mtime + size (`listCache` in `server_ui.go`). |
| `GET /api/runs/{id}`, `POST /api/runs/{id}/stop`, `DELETE /api/runs/{id}` | One run; stop (stops the whole group); delete |
| `GET /api/runs/{id}/report[?download=1]`, `GET /api/compare?ids=a,b` | Report HTML; comparison report (max 8) |
| `GET /api/runs/{id}/download` | Run JSON as an attachment |
| `POST /api/runs/import` | Upload a run JSON (multipart `file` or raw body, max 20 MB). Decoded through the typed `Run` (`parseRunBytes`), new id, owner = uploader, secrets scrubbed, group dropped. `400` for an invalid file. |
| `GET /api/metrics` | Metric catalog (`reportMetrics`) |
| `POST /api/report` | Custom report: `{"title", "runs": ["id" or {"id","name"}], "metrics": [...]}`. Same validation as `report.json` (`buildReportView`): `400` for an unknown or repeated metric or for 0 or more than 8 runs, `404` for an unknown run. |
| `GET/POST /api/datasets` | List / upload `.jsonl` datasets |

The form builds a group like this: no top-level `endpoint` (a shared `api_key` would reach every target); every target has its own `endpoint` (with its `api_key`) and `model`; dataset, load, SLO, labels and `name` (the group name) stay at the top level. The API key and header values are never stored. A stored run has `headers` values `***`, so "run again" asks the user for them.

## If you change the code

- Use only the Go standard library. Do not add a dependency.
- The embeddings and rerank benchmark is in `embed.go` (config helpers, request, validation, calibration, summary, CLI table). `engine.go` only has small hooks (`send`, `buildPool`, `calibrate`, `runLevel`, `meetsSLO`). A stage with `items_per_s` uses the E2E SLO; `recommend()` in `web/report.html` has the same rule as `meetsSLO()` in `engine.go`. Keep both in step. New code must not assume that `stage.ttft` is not `null`.
- Named comparisons (`comparisons` of a multi-target config) are in `comparisons.go`: `parseComparisons` (called by `parseMulti`; reads no file), `loadComparisonFiles` (CLI only, before the run), `runComparisons` (reports and baseline gates) and the server handler `groupCompare`. The validation of `metrics`, `sections` and `plan` is `buildReportView`; do not copy its rules.
- Capacity plan maths is in `capacity.go` and in `planSection()` in `web/report.html`. Keep both in step. The CLI gates and the CSV export are in `compare.go`.
- Rates of a stage (`req_per_s`, `in_tok_per_s`, `items_per_s`) use `share()` in `engine.go`, output tokens use `tokensIn()`. A new rate must use one of them, or the columns of one row do not agree. The headline throughput in `web/report.html` is `out_tok_per_s`, as in the CLI and the capacity plan.
- Do not change the values in `base.json`. Old and new results are then not comparable. `TestBaseConfig` checks them.
- A request with credentials to an address other than the endpoint root must go through `metricsAuth()` (`urls.go`). A new address field in the config must be in `checkURLs()` and `scrubURLs()`.
- `go vet ./...` and `go test ./...` must pass. The tests use the mock server. They need no GPU and no network.
- `GOOS=windows go build -o /dev/null .` must pass too. CI builds for Windows and macOS; code that uses a Unix-only syscall goes into a `//go:build unix` file with a fallback (see `cpu_unix.go`, `cpu_other.go`).
- Text that the user sees (web interface, report, command output) is Turkish.
- If you change a `.go` file or a file in `web/` or `assets/`, run `make dist`. Commit the two new binaries in `bin/` together with the change.
- If you change behaviour, update `README.md`, `README.en.md` and this file.
- The committed binaries in `bin/` are not rebuilt and diffed in CI (Go stamps VCS data into them, so the build is not reproducible). CI only checks that `bin/ibench-linux-amd64 version` equals `VERSION` in the `Makefile` and in `openshift/build.yaml`. Keep these three in sync.
- `openshift/cronjob-run.yaml`, `openshift/rbac-sweep.yaml`, `openshift/servicemonitor.yaml` and `openshift/tekton-task.yaml` are not in the kustomization. Never add write permission (patch) to `openshift/rbac.yaml`.
- `openshift/job-run.yaml` is a run-on-demand Job (not in the kustomization). Test it with `oc apply --dry-run=client -f openshift/job-run.yaml`. The run file name is the run id, and `ibench serve` lists only `<data>/runs/<id>.json`.
- The report is one file, `web/report.html`, with Plotly in the same file. Do not load a script from the internet.
