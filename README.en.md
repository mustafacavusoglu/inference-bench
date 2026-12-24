# Inference Bench

A benchmark tool that measures LLM inference endpoints (vLLM and any OpenAI-compatible server) before they go to production.

[Türkçe](README.md) · **English**

![Web UI](docs/screenshots/ui.png)

![Report](docs/screenshots/report.png)

*Screenshots show demo data generated with `ibench mock`, not a real model measurement.*

## What it does

- Puts controlled load on an endpoint (concurrency sweep or request-rate sweep) and measures TTFT, TPOT, ITL, E2E, throughput and goodput at every load level.
- Puts server and GPU metrics from vLLM `/metrics` and the DCGM exporter on the same timeline. So it tells you not only where the endpoint breaks but why (KV cache full, server queue, decode slowdown, preemptions).
- Produces a single self-contained HTML report that works air-gapped. It states in plain language the highest load level that stays within your SLO (the recommended capacity).
- One static Go binary: `ibench`. Standard library only, no Python. The web UI and a ShareGPT subset are embedded in the binary.
- Runs on OpenShift behind OpenShift OAuth, and resolves Service, Route and Pod names itself through the Kubernetes API.

If an AI agent (Copilot, Claude, etc.) will run this for you, give it the repository and tell it to read [AGENTS.md](AGENTS.md): the steps to measure with the prebuilt binary, the config fields, exit codes and an error table are there.

Only one benchmark runs at a time. Parallel runs would distort each other's measurements, so this is deliberate.

## Contents

- [Quick start (local)](#quick-start-local)
- [Prebuilt binaries (OpenShift pod, amd64 / arm64)](#prebuilt-binaries-openshift-pod-amd64--arm64)
- [CLI](#cli)
- [Custom report](#custom-report)
- [Capacity plan, cost and CI gating](#capacity-plan-cost-and-ci-gating)
- [Multi-target runs](#multi-target-runs)
- [Multi-turn chat and input-length sweep](#multi-turn-chat-and-input-length-sweep)
- [Server parameter sweep](#server-parameter-sweep)
- [Endpoint types](#endpoint-types)
- [Load and prompt settings](#load-and-prompt-settings)
- [Embeddings and rerank benchmarks](#embeddings-and-rerank-benchmarks)
- [Metrics and how they are measured](#metrics-and-how-they-are-measured)
- [Report](#report)
- [Config example](#config-example)
- [OpenShift deployment](#openshift-deployment)
- [Why Go?](#why-go)
- [Comparison with existing tools](#comparison-with-existing-tools)
- [Screenshots](#screenshots)
- [Glossary](#glossary)
- [Project layout](#project-layout)

## Quick start (local)

```bash
make ibench            # without make: go build -o ibench .  (the version shows as "dev")
./ibench mock -addr :8001 &
./ibench serve         # http://localhost:8080 → URL: http://localhost:8001
go test ./...          # end-to-end check against the built-in mock
```

After `ibench serve` starts, open `http://localhost:8080`, pick the `url` endpoint type, enter `http://localhost:8001`, click "Test connection" (the button label in the UI is Turkish: "Bağlantıyı test et") and start. No GPU needed.

## Prebuilt binaries (OpenShift pod, amd64 / arm64)

No build needed: static Linux binaries (no CGO, no dependencies) are committed under `bin/`. The pod needs no Go, Python or package install.

| File | Node architecture |
|---|---|
| `bin/ibench-linux-amd64` | x86_64 (Intel / AMD) |
| `bin/ibench-linux-arm64` | aarch64 (ARM) |
| `bin/ibench` | Small `sh` wrapper: picks the right binary with `uname -m` |

Inside the pod (an image that has git):

```bash
git clone --depth 1 https://github.com/mustafacavusoglu/inference-bench.git && cd inference-bench
./bin/ibench version
./bin/ibench run -f config.json -o /tmp/run.json -html /tmp/report.html
```

If the pod has no git, copy the binary in (find the architecture with `oc get node -o wide`, or `uname -m` in the pod):

```bash
oc cp bin/ibench-linux-arm64 <pod>:/tmp/ibench
oc exec <pod> -- /tmp/ibench run -f /tmp/config.json -o /tmp/run.json -html /tmp/report.html
oc cp <pod>:/tmp/report.html report.html
```

Notes:

- The working directory of an OpenShift pod is usually read-only. Write outputs to a writable path such as `/tmp`; for the UI use `./bin/ibench serve -data /tmp/ibench-data`.
- The client's own CPU affects the measurement. When you compare amd64 and arm64 nodes, keep the model endpoint the same and move only the client pod (or the other way round); do not change both at once.
- To rebuild the binaries: `make dist` (output in `bin/`). macOS and Windows binaries are not in the repo; GitHub Actions builds them as artifacts on every push and as a Release on a `v*` tag.

## CLI

| Command | Description |
|---|---|
| `ibench serve [-addr :8080] [-data ./ibench-data]` | Web UI + API. The `DATA_DIR` environment variable also works. Runs are stored as JSON under the data dir (a PVC on OpenShift). |
| `ibench run -f config.json [-o run.json] [-html report.html] [-fail-under N]` | Headless run (CI or an OpenShift Job). Prints a per-level summary table, and the capacity plan below it when the config has `plan`. `-fail-under N`: exit code 3 when the SLO capacity level is below N. |
| `ibench run -f multi.json [-o outdir]` | When the config has `targets`: one run per target (one after another, or all at once with `"parallel": true`), `summary.json` + `comparison.html`. See [Multi-target runs](#multi-target-runs). |
| `ibench sweep -f sweep.json [-o outdir]` | Start the server in podman/docker once per flag variant (or patch the args of an OpenShift InferenceService/Deployment), benchmark each, write `comparison.html` + `summary.json`. See [Server parameter sweep](#server-parameter-sweep). |
| `ibench report [-o report.html] run1.json [run2.json ...]` | One report, or a comparison report when you pass several files. Without `-o` it writes to stdout (`> report.html` also works). |
| `ibench report -f report.json > report.html` | Custom report: which run files and which metrics. See [Custom report](#custom-report). |
| `ibench report -metrics` | Lists the metric names you can use in `report.json`. |
| `ibench report -csv run1.json [run2.json ...] [-o x.csv]` | CSV instead of HTML: one row per run x level. With `-f report.json`, the `metrics` list become columns too. |
| `ibench compare old-run.json new-run.json [-max-drop 10]` | Compares two runs (for CI after a vLLM or model upgrade). Exit code 3 if SLO capacity or tok/s at the SLO fell by more than N %. |
| `ibench mock [-addr :8000] [-model mock-model] [-speed 1]` | Fake vLLM server: streaming, batching slowdown, KV cache, `/metrics`. For trying the tool without a GPU. |
| `ibench version` (`-v`, `--version`) | Version. |
| `ibench help` (`-h`, `--help`) | Usage summary, exit code 0. |

Exit codes of `ibench run`: `0` done, `1` the benchmark failed or was stopped, or a result file (`-o`, `-html`) could not be written, `2` the config is missing or not valid, or an output file is not writable from the start (no request is sent), `3` the run is complete but the `-fail-under` gate failed (for a multi-target config: any target is under the limit). `1` and `2` win over `3`.

`{id}` in the `-o` file name becomes a new run id (`20261222-011700-ab12`): `-o /data/runs/nightly-{id}.json` writes a new file for every scheduled run, and its name is the run id that `ibench serve` lists.

## Custom report

To customise the report, write the run files and the metrics you want to see into a JSON file (example: `report.example.json`):

```json
{
  "title": "Llama 8B vs Qwen 7B (H100)",
  "runs": [
    { "file": "results/run-llama.json", "name": "Llama 8B" },
    "results/run-qwen.json"
  ],
  "metrics": ["out_tok_per_s", "ttft.p95", "tpot.p95", "goodput_pct", "server.kv_cache_max_pct"]
}
```

```bash
./ibench report -f report.json > report.html
./ibench report -metrics        # valid metric names
```

- `runs`: 1–8 run files. A plain file name or `{"file", "name"}`; `name` changes the label in the report. Relative paths are relative to the folder of `report.json`.
- `metrics`: one chart over load per metric (one line per model) and one column in the per-level table. TTFT/TPOT percentiles get the SLO line; a p95 above the SLO is red in the table. Leave it empty to get the standard report or comparison (only the title and labels change).
- `sections`: which parts the custom report shows and in which order: `summary`, `charts`, `table`, `insights`, `timeline`, `kpis` (for example `["kpis", "insights", "charts", "timeline"]` brings the KPI tiles, insights and timeline back for a single run). Omitted: `summary`, `charts`, `table`.
- A metric that no stage of any run has (for example `server.*` when vLLM `/metrics` was not reachable, `gpu.*` without Prometheus) is listed in a warning box at the top, and its chart is left out.
- An unknown field, an unknown or repeated metric or section is an error (exit code 2).
- When the runs have different SLOs, the comparison and custom-report charts draw each run's own SLO line in its colour.
- Every table has "CSV indir" (CSV download, UTF-8 with BOM) and "Markdown kopyala" (copy as Markdown) buttons. They work offline in the browser; printing hides them.

## Capacity plan, cost and CI gating

**Capacity plan.** Put `plan` in the config (or in `report.json`) and ibench turns the SLO capacity (`recommend()`: the highest load level within the SLO; concurrent users in `concurrency` mode, requests/s in `rate` mode) into replicas, GPUs and cost for a target load. All fields are optional:

```json
"plan": { "target_users": 500, "target_rps": 0, "gpus_per_replica": 1, "gpu_hour_cost": 2.5, "currency": "USD" },
"gpus": 1
```

- Replicas needed = `ceil(target / SLO capacity per replica)` (`target_users` in `concurrency` mode, `target_rps` in `rate` mode). GPUs = replicas x `gpus_per_replica`.
- GPUs per replica: `plan.gpus_per_replica`, else `config.gpus`, else `resolved.gpus` (DCGM / nvidia-smi), else 1. `config.gpus` gives the GPU count of the measured replica by hand when DCGM reports none.
- Cost per 1M output tokens = `gpu_hour_cost x gpus_per_replica / (tok/s at the SLO point x 3600) x 1e6`. Cost per hour = GPUs x `gpu_hour_cost`.
- If no level meets the SLO, the plan says so (no division by zero).
- `ibench run` prints a "Kapasite planı" block under the table. The report (single run, comparison and custom report) gets a "Kapasite planı" section. A `plan` in `report.json` replaces the `config.plan` of the runs.

**CSV.** `ibench report -csv run1.json run2.json -o result.csv`: columns `run, mode, level, slo_capacity` and the main metrics (`requests, ok, errors, req_per_s, out_tok_per_s, steady_out_tok_per_s, ttft.p50, ttft.p95, tpot.p50, tpot.p95, e2e.p95, goodput_pct`). With `-f report.json` the metrics of its `metrics` list are added (same names as `ibench report -metrics`). A missing value is an empty cell.

**CI gates** (exit code 3):

```bash
./bin/ibench run -f config.json -o run.json -fail-under 32     # exit 3 if SLO capacity < 32 (or no level meets the SLO)
./bin/ibench compare old-run.json run.json -max-drop 10         # regression check after a vLLM / model upgrade
```

`compare` prints SLO capacity level, tok/s at the SLO, peak tok/s, and TTFT p95 and TPOT p95 at the shared levels for the base and the new run, with the percent change. If SLO capacity or tok/s at the SLO fell by more than `-max-drop` percent (default 10; this includes a new run with no level in the SLO), the exit code is 3. The latency rows are for information only. Different load modes or an unreadable file give exit code 2.

## Multi-target runs

One config file can measure several targets (models / endpoints). The shared settings are written once; each target puts its own fields on top (example: `multi.example.json`):

```json
{
  "name": "Q1 capacity",
  "parallel": false,
  "targets": [
    { "name": "Llama 8B", "endpoint": { "type": "service", "name": "llama-8b-predictor", "namespace": "models", "port": 80 } },
    { "name": "Qwen 7B", "endpoint": { "type": "url", "url": "https://qwen.apps.example.com" }, "model": "qwen", "slo": { "ttft_ms": 1500 } }
  ],
  "dataset": { "input_tokens": 512, "output_tokens": 256 },
  "load": { "levels": [1, 2, 4, 8, 16, 32, 64], "requests_per_stage": 100 },
  "slo": { "ttft_ms": 2000, "tpot_ms": 100 }
}
```

```bash
./ibench run -f multi.json -o results/q1
```

- To measure one endpoint at several input lengths, write `dataset.input_tokens_sweep` instead of `targets`; see [Multi-turn chat and input-length sweep](#multi-turn-chat-and-input-length-sweep).
- A target may set `name`, `endpoint` (required), `model`, `models`, `slo`, `dataset`, `load`, `ignore_eos`, `extra_body` and `seed`. Any other field is an error. So the same model can be compared with thinking on and off as two targets (`"extra_body": {"chat_template_kwargs": {"enable_thinking": false}}`). Objects are merged field by field: the Qwen target above keeps `slo.tpot_ms` from the shared config. Arrays (`load.levels`) are replaced. A shared `endpoint.headers` or `verify_tls` is added to every target.
- At most 8 targets (the comparison report has 8 series colours). A target without a name becomes `hedef-N`. Target names must be unique.
- `"parallel": false` (default): the targets run one after another. `"parallel": true`: all run at the same time, to see how targets on shared GPUs or behind one gateway affect each other and what the total capacity is. The client CPU and network are shared too; every run file gets a warning.
- **Same prompts for every target** (`"same_prompts": true`, the default; shared config only). All targets get the same prompt texts, so the comparison is fair: one seed for the group (the shared `seed`, or one drawn for the group) sets the content of every prompt (synthetic words, the ShareGPT/custom row order, multiturn session texts, images). The word count of a synthetic prompt comes from one calibration, that of the first target (in parallel mode the other targets wait for it, a few seconds); the real input tokens of each model still come from the server's `usage` (`in_tokens_mean`) and differ with the tokenizer. Output lengths are the same through `ignore_eos`/`max_tokens` as before. Only the nonce (the few random words at the start of each user message) differs per target: it comes from a per-target source (group seed + target index), so two targets on the same server (for example one model with thinking on and off) never get vLLM prefix-cache hits from each other's prompts, while the text after the nonce is identical. A target that sets its own `seed` (different from the shared one) gets its own prompts. `"same_prompts": false` gives every target its own seed (unless a shared `seed` is set). Every run file has `group.same_prompts` and `group.prompt_seed`; the comparison report says "Tüm modellere aynı promptlar gönderildi (seed X)".
- `-o` is a directory (default `multi-<id>/`). It gets `<target-name>.json` per target (a normal run file; the `group` field holds the group id, the mode and the target names), `<target-name>.html` per target (the normal single-run report of that target), `summary.json` (per target: status, SLO capacity, tok/s at that level, peak tok/s, error count) and `comparison.html` (the comparison report). `-html` is not used in this mode.
- The report of a parallel group says "aynı anda koşuldu" (ran at the same time) in the subtitle and shows the total output tok/s of all targets at each load level (when the levels match).
- Exit code: `0` only if all targets are `done`, `1` if a target failed or was stopped, `2` for an invalid config, `3` if a target is under the `-fail-under` limit or a comparison member fell more than `max_drop` below its `baseline` (all targets `done`). Ctrl+C stops all targets; targets that did not start are saved as `stopped`.
- `ibench serve`: `POST /api/runs` accepts the same config. Each target becomes its own stored run (id `<group>-1`, `<group>-2`, ...); waiting targets show as "sırada" (queued) in the history. No new test can start until the group is done; stopping any run of the group stops the whole group. `IBENCH_NAMESPACES` is checked for every target. The history shows the group name and a "Grubu karşılaştır" (compare group) link. The UI form can start a group too (next section).

### Named comparisons (`comparisons`)

The same config can measure the models and then write several named comparison reports between chosen models (example: `comparisons.example.json`):

```json
"comparisons": [
  { "name": "Llama ↔ Qwen", "targets": ["llama-8b", "qwen-7b"] },
  { "name": "Gecikme", "targets": ["llama-8b", "qwen-7b", "mistral-7b"], "metrics": ["ttft.p95", "tpot.p95"], "sections": ["summary", "charts", "table"] },
  { "name": "Llama: geçen ay ↔ bugün", "targets": ["llama-8b"], "files": ["results/llama-kasim.json"], "baseline": "results/llama-kasim.json", "max_drop": 10 }
]
```

- 1–16 comparisons. `name` is required, at most 100 characters, unique; it is the report title.
- `targets`: names of entries in `targets[]` (exact; a target without a name is `hedef-N`, an input-length sweep gives `giriş 8192`). `files`: older run files (CLI only; a relative path is relative to the config file's directory). Members in total (targets + files): 2–8, no repeats.
- `metrics`, `sections`, `plan`: the same fields and the same validation as `report.json`.
- `baseline`: one member (a target name or one of the comparison's files). Every other member is compared with it like `ibench compare`; if the SLO capacity or the tok/s at the SLO fell more than `max_drop` % (default 10), the exit code is 3 (only when nothing else failed; same precedence as `-fail-under`). `max_drop` is only allowed with `baseline`. The baseline and the members must have the same API type and load mode. If the baseline does not finish (for example skipped in an input sweep), the gate cannot be checked and that also gives exit code 3.
- Everything is checked before any benchmark starts: unknown target, repeated member, a file that is missing or not a run, unknown metric/section, a baseline that is not a member, an unknown field → exit code 2 with an error that names the comparison.
- After all targets finish, each comparison is written to `<outdir>/compare-<name>.html` (the name made file-safe: `Llama: geçen ay ↔ bugün` → `compare-Llama-gecen-ay-bugun.html`). A target that is not `done` is left out (with a note); with fewer than 2 members left the comparison is skipped. `comparison.html` of all targets is still written.
- `summary.json`: `comparisons: [{name, file, members, skipped, note, gate: {baseline, max_drop, failed, note}}]`. The command ends with a short list of the comparison files.
- `ibench serve`: `POST /api/runs` accepts `comparisons`, but refuses `files` (and with them file baselines) with 400: the server never reads a path given by a user. The comparisons are stored on every run of the group (`group.comparisons`); the history shows one "Karşılaştır: <name>" link per comparison (`GET /api/groups/{group}/compare/{index}`, a report of the group's `done` targets). The baseline gate is CLI only; the server stores `baseline`/`max_drop` but does not check them.

## Multi-turn chat and input-length sweep

**Multi-turn chat** (`dataset.type: "multiturn"`, example: `multiturn.example.json`). Each worker runs whole sessions: turn k sends every earlier user message and the assistant reply **actually received**, then the new user message. This shows how TTFT grows with the history and how much the vLLM prefix cache helps.

```json
"dataset": { "type": "multiturn", "turns": 4, "think_time_ms": 2000, "input_tokens": 256, "output_tokens": 256 }
```

- `turns` (default 4, 1–50): turns per session. `think_time_ms` (default 0): user pause after a reply before the next turn. `input_tokens` / `output_tokens` (± `input_std` / `output_std`) are **per turn**: the size of each new user message and of each reply. `shared_prefix_tokens` puts a shared system message at the start of every session.
- The cache-busting nonce is only in turn 1: sessions cannot reuse each other's prefix, but later turns can legitimately reuse their own session's history.
- Concurrency mode: level = concurrent sessions. Rate mode: level = sessions started per second (later turns follow after the think time; `max_concurrency` caps open requests).
- **Every turn counts as one request**: `requests`, `req_per_s`, goodput, the TTFT/TPOT distributions and `requests_per_stage` count turns (sessions = requests / turns, rounded up). A failed turn ends its session (the next turn would miss its history).
- `stages[].by_turn[]`: per turn `turn`, `requests`, `ok`, `ttft` (p50/p95/...), `in_tokens_mean`. The report shows the chart "Tur bazında TTFT" (one line per load level) and the table "Tur bazında sonuçlar", which also has the stage's prefix cache hit rate (`stages[].server.prefix_hit_pct`, when vLLM /metrics is available).
- The `max_model_len` warning uses the last turn: `shared_prefix_tokens + turns × (input_tokens + output_tokens)`.
- The bundled ShareGPT subset has no multi-turn conversations; multiturn uses synthetic text.

**Input-length sweep** (`dataset.input_tokens_sweep`, synthetic only). One run per input length with the same endpoint and load, so the length where the KV cache runs out (SLO capacity drops) becomes visible.

```json
"dataset": { "input_tokens_sweep": [2048, 8192, 32768], "output_tokens": 256 }
```

- The config expands to a multi-target run: one target per length (name "giriş 8192", the shared config with `dataset.input_tokens` replaced), measured one after the other from short to long. Outputs are those of a multi-target run: `<target>.json`, `summary.json` (`sweep: "input_tokens"`, `input_tokens` per target) and `comparison.html` in the `-o` directory. The run files have `group.sweep: "input_tokens"`.
- The comparison report adds the chart "Giriş uzunluğu ↔ SLO kapasitesi / tok/s / TTFT p95" (input length on the x axis).
- A length whose input + output does not fit `resolved.max_model_len` is **skipped** before any request (status `skipped`, warning `Giriş uzunluğu ... atlandı`); the other lengths still run and the exit code does not change. If every length is skipped, the exit code is `1`.
- At most 8 lengths, no repeats. Not together with `targets`. In the UI: the "Giriş uzunluğu taraması" field (comma list) when the dataset is "Sentetik".

## Web UI: groups, history, custom report, import

The UI text is Turkish; button names are given in quotes.

- **Start a group.** "Hedef ekle" (add target) adds target rows to the form (name, type, URL or resource name/namespace/port, API key, headers, model; at most 8 targets). The endpoint at the top of the form is target 1 (a "Hedef 1 adı" field appears). Dataset, load, SLO and labels are shared; "Test adı" becomes the group name. With "Aynı anda" (at the same time) checked, the targets run together. The form posts the `targets`/`parallel` config to `POST /api/runs`; the API key is never put at the shared top level, it stays in each target's own `endpoint`. The "Aktif test" (active run) panel follows the group: a button per target with its status, and when the running target ends the panel moves on to the next one by itself (clicking a target or a history run stops following). "Grubu durdur" stops the whole group.
- **History row actions.** "Aynı ayarla tekrar çalıştır" (run again with the same settings) posts the stored config again. The API key and header values are not stored, so a small dialog asks for them (the header names are prefilled; type the value or delete the line). "Forma kopyala" (copy to form) fills the form from the run's config (key and header values stay empty). "Rapor indir" (HTML) and "JSON indir" (the run file) are file downloads.
- **Search and paging.** The search box looks in name, model, label (`key=value`), owner, id and group name. The list has 50 rows per page. The server keeps the list items in memory keyed by file name + mtime + size, so the 10 s refresh does not re-read all run files. A running run is read from memory.
- **Custom report.** Select 1-8 runs in the history and press "Özel rapor…": set a title, a label per run and the metrics from the catalog (no metric = the default report). The report opens in a new tab. It uses the same validation as `ibench report -f report.json`.
- **Run import.** "Run içe aktar" (import run) uploads a run JSON written by the CLI or a Job (at most 20 MB). The file is decoded through the typed `Run`: it needs `config` and `stages`, no text in a numeric field, and `status` one of `done`/`failed`/`stopped`/`running`/`queued`. It gets a new id, the uploader becomes the owner, `api_key` and header values are removed, the group link is dropped. A `running`/`queued` file is stored as `stopped` (with a warning).

New API routes (all behind `IBENCH_TOKEN` and the same-site guard):

| Route | What it does |
|---|---|
| `GET /api/runs?q=&group=&limit=&offset=` | The list. Always a JSON array; `X-Total-Count` is the number of matches before paging. Without `limit`, all matches are returned. |
| `GET /api/metrics` | The metric catalog of the custom report (same names as `ibench report -metrics`: `key`, `label`, `unit`, `digits`). |
| `POST /api/report` | The `report.json` shape with run ids instead of file names: `{"title": "...", "runs": ["id", {"id": "...", "name": "label"}], "metrics": ["ttft.p95"]}`. The answer is the report HTML. Unknown or repeated metric, 0 or more than 8 runs: 400. Unknown run: 404. |
| `GET /api/groups/{group}/compare/{index}` | Report of one entry of the group's `comparisons` (from the group's `done` targets). Fewer than 2 finished targets: 409; unknown group or index: 404. |
| `POST /api/runs/import` | Upload a run JSON (multipart `file` or the raw body). The answer is `{"id": "..."}`. Invalid file: 400. |
| `GET /api/runs/{id}/download` | The run JSON as a file (`Content-Disposition: attachment`). |
| `GET /api/runs/{id}/report?download=1` | The report as an HTML file. |

## Server parameter sweep

`ibench sweep` answers "which server flags fit my GPU?". For every variant of the flags you list it starts the vLLM container with podman or docker, waits until `/v1/models` answers, runs the normal benchmark, removes the container (so the GPU is free for the next variant), and at the end writes everything into one folder:

- `<variant>.json`: the normal run file of each finished variant
- `comparison.html`: all runs side by side (the same comparison report as `ibench report`)
- `summary.json`: per variant status, startup time, KV cache size (from the server log), the highest SLO-compliant level and its throughput. `best` is the variant with the highest SLO-compliant load, ties broken by throughput.

```bash
cp sweep.example.json sweep.json     # set server.model_path (the model folder on the host)
./ibench sweep -f sweep.json -o results/sweep1
```

```json
{
  "server": {
    "runtime": "podman",
    "image": "docker.io/vllm/vllm-openai:latest",
    "name": "ibench-sweep", "port": 8000, "gpus": "all",
    "model_path": "/models/Qwen3.5-0.8B", "model_name": "Qwen/Qwen3.5-0.8B",
    "base_args": ["--max-model-len", "4096", "--gpu-memory-utilization", "0.85"],
    "extra_run_args": ["--ipc=host"],
    "ready_timeout_s": 600
  },
  "matrix": { "--max-num-seqs": [16, 64, 128] },
  "variants": [ { "name": "eager", "args": ["--enforce-eager"] } ],
  "bench": { "load": { "levels": [1, 16, 64, 128] }, "slo": { "ttft_ms": 2000, "tpot_ms": 100 } }
}
```

- `matrix` builds the cartesian product of the flag values (variant names look like `max-num-seqs=64`); `variants` lists named variants by hand. You can use both. At most 8 variants in total (the comparison report has 8 series colours).
- Variant args come after `base_args`, so a flag that appears in both takes the variant's value.
- `bench` is a normal `ibench` config. The endpoint and model are filled in automatically. It is validated before the first container starts.
- The model folder is mounted read-only at `/model`. `runtime` is `podman` (`--device nvidia.com/gpu=<gpus>`) or `docker` (`--gpus <gpus>`); extra `run` flags go in `extra_run_args`.
- A variant that fails to start (out of memory, port in use, timeout) is recorded with the container log tail and the sweep continues. Ctrl+C stops the sweep and removes the container.
- Stop any server that already holds the GPU or the port first. The sweep removes a leftover container with the same `name` before each start.
- `ibench` must run on the host that has the GPU, so the local GPU telemetry in the report works.
- A JSON boolean in `matrix` is a switch: `{"--enable-prefix-caching": [true, false]}` gives `--enable-prefix-caching` and a variant without the flag (it is also taken out of `base_args`). vLLM turns some switches on by default (prefix caching in V1); with `"negate_false": true` in `server`, `false` becomes `--no-enable-prefix-caching`. A hand-written variant can take flags out of `base_args` with `"unset": ["--flag"]`.
- A flag in a variant replaces the same flag in `base_args` (also written as `--flag=value`, `--no-flag` or with `_`).
- Exit code: `0` only when every variant is `done`; `1` when a variant failed or was stopped (or the original args could not be restored in OpenShift); `2` for an invalid config.

### OpenShift runtime

With `"runtime": "openshift"` the sweep does not start a container. It patches the args of the vLLM container of an existing InferenceService or Deployment for each variant, waits for the rollout, benchmarks the endpoint in `bench`, and at the end puts the original args back (also after a failed variant, a timeout or Ctrl+C).

```json
{
  "server": { "runtime": "openshift", "kind": "InferenceService", "name": "qwen", "namespace": "models",
              "ready_timeout_s": 900 },
  "matrix": { "--max-num-seqs": [64, 128], "--enable-prefix-caching": [true, false] },
  "bench": { "endpoint": { "type": "service", "name": "qwen-predictor", "namespace": "models", "port": 80 },
             "load": { "levels": [1, 16, 64] } }
}
```

- `kind`: `InferenceService` or `Deployment`. `container`: the vLLM container. Default: for an InferenceService `spec.predictor.model.args` (the usual ServingRuntime setup) or the container `kserve-container` in `spec.predictor.containers`; for a Deployment the only container (name it when there are more).
- Args are changed with a JSON patch through the Kubernetes API with the ServiceAccount token (in a pod only). The patch first checks the container name, so it never changes another container. `base_args` and the variant args replace the same flags in the deployed args; other flags stay.
- Ready means: Deployment: the new generation is observed and all replicas are updated and available (fails at once on `ProgressDeadlineExceeded`). InferenceService: the `Ready` condition of the new generation is `True`. `ready_timeout_s` limits the wait.
- `bench.endpoint` is required; `server.model_name` is optional (default: `bench.model`, or the first model of `/v1/models`). `IBENCH_API_KEY` and `${VAR}` in headers work as in `ibench run`.
- The original args are logged at the start. If the process is killed (SIGKILL, node loss) before the end, put them back by hand.
- Permission: get + patch on that one resource. It is NOT in the default RBAC; the admin applies [`openshift/rbac-sweep.yaml`](openshift/rbac-sweep.yaml) in the model namespace (`resourceNames` for one resource) and deletes it afterwards. Run the sweep as a Job in the `inference-bench` namespace with that ServiceAccount.
- Each variant restarts the model: plan for the downtime of a live model.

## Endpoint types

The UI form and `endpoint.type` in the config use the same types.

| type | fields | resolves to |
|---|---|---|
| `litellm` | url, model (required), api_key | LiteLLM proxy base URL. Server metrics only if `metrics_url` is given. |
| `service` | name, namespace, port, scheme | `http(s)://name.namespace.svc.cluster.local:port` |
| `route` | name, namespace | Host read from the Route through the Kubernetes API (https if TLS). |
| `pod` | name, namespace, port, scheme (or raw IP url) | Pod IP read through the Kubernetes API. |
| `url` | url | Any OpenAI-compatible base URL. |

- `api_key` is sent as a Bearer token (a LiteLLM key or an OpenShift AI token). It is never written to disk.
- `verify_tls` can be turned off for self-signed Routes.
- `headers` adds HTTP headers to every request to the endpoint (`/v1/models`, `/metrics`, chat completions). See [Custom headers](#custom-headers).
- The "Test connection" button lists the models, `max_model_len`, and whether `/metrics` is reachable.

### Custom headers

For endpoints behind an API gateway, with tenant routing, a non-Bearer auth header (`X-Api-Key`, `api-key`, ...) or Host-based ingress routing, use `endpoint.headers` in the config:

```json
"endpoint": {
  "type": "url",
  "url": "https://gateway.example.com",
  "headers": {
    "X-Tenant-Id": "team-a",
    "X-Api-Key": "${GATEWAY_KEY}",
    "Host": "llm.internal.example.com"
  }
}
```

- The headers go with every request to the endpoint: `/v1/models`, `/metrics`, warmup and measured requests. They are not sent to Prometheus/thanos.
- `${VAR}` is read from the environment by `ibench run`, so secrets stay out of the file: `GATEWAY_KEY=... ./bin/ibench run -f config.json`. An unset variable stops the run before it starts (exit code 2). The web UI does not expand variables.
- A header in `headers` overrides the `Authorization` header made from `api_key`. `Host` changes the request host (TLS SNI and the connection address still come from `url`).
- `Content-Type`, `Content-Length`, `Transfer-Encoding`, `Connection` and similar headers cannot be set. At most 50 headers.
- Values are never written to the run file; the run file and the report show only the header names (values become `***`).
- In the web UI: the "Ek HTTP header'ları" box, one `Name: value` per line. The browser does not store this box.

## Load and prompt settings

**Load**

- Concurrency sweep (closed loop): for example `1,2,4,…,64`.
- Request-rate sweep: Poisson or gamma arrivals (via `burstiness`), with an optional `max_concurrency` cap.
- Warmup requests are sent first. Before every stage the client pre-opens one connection per concurrent request, so TCP/TLS setup does not pollute TTFT.
- In concurrency mode, per level: the workers do not start at the same instant but spread over one request duration (the previous level's E2E p50, or a calibration estimate for the first level); the first request of each worker is the level warmup and is not in the statistics (`stages[].warmup_requests`). Measured requests per level: `max(requests_per_stage, 4 × level)`.
- Every run uses a new random seed, written to `resolved.seed`. To send the same prompts again, put `"seed": <value>` in the config. The prompts of each load level come from the seed and the level, so a level gets the same prompts whatever ran before it (in a multi-target group: every target at the same level). The user message of each request starts with a few random words (a nonce), so vLLM's prefix cache cannot reuse prompts of an earlier run, level or another target. The `shared_prefix_tokens` prefix is shared on purpose and comes before the nonce. ShareGPT and custom datasets are used without repeats within a level (shuffled order), and reshuffled when all rows are used.
- Per-request timeout is configurable.
- **Capacity search** (`load.search`, instead of `levels`; both together are a validation error): `"search": {"min": 1, "max": 256, "max_steps": 8, "confirm": true}` finds the highest level that meets the SLO. It starts at `min` and doubles the level until the SLO breaks or `max` is reached, then bisects between the last good and the first bad level (whole numbers in concurrency mode, 2 significant digits in rate mode) until the gap is ≤ 10% or `max_steps` stages ran. "Meets the SLO" is the same rule as the report's SLO capacity: p95 TTFT ≤ `slo.ttft_ms`, p95 TPOT ≤ `slo.tpot_ms`, errors ≤ 1%. `confirm: true` measures the found level once more with 2× the requests; if it fails, the result steps down to the next lower passing level. Every probe is a normal stage (`stages[]` keeps run order; the charts sort by level). The run file gets `search: {found_level, probes: [{level, pass, confirm}], confirmed}`; the CLI and the report insights print it. In a multi-target config each target searches on its own, and a target's `search` replaces a shared `levels` (and the other way round). Example: `search.example.json`.
- `load.min_duration_s` (default 0): a stage keeps sending until it has also run this many seconds, after `requests_per_stage`. Use ~60 with Prometheus/DCGM, which is scraped every 15–30 s, so every stage has GPU samples.

**Prompt source**

- Synthetic: target input/output tokens ± std. An optional shared system-prompt prefix tests prefix caching. Lengths are calibrated against the server's `usage` token counts, so no tokenizer download is needed.
- ShareGPT: a 3000-conversation subset embedded in the binary (the dataset vLLM bench uses).
- Custom JSONL upload: one `{"prompt": "...", "max_tokens": 256}` or `{"messages": [...]}` per line.
- Multi-turn chat (`multiturn`): sessions of synthetic text, turn k sends the whole history. See [Multi-turn chat and input-length sweep](#multi-turn-chat-and-input-length-sweep).

`ignore_eos` + `min_tokens` fix the output length. If the endpoint rejects them, they are disabled automatically with a warning.

**Request workload (sampling, LoRA mix, tool calling, images)**

```json
{
  "extra_body": {"chat_template_kwargs": {"enable_thinking": false}, "temperature": 0, "top_p": 0.9, "seed": 1},
  "models": [{"name": "base", "weight": 3}, {"name": "sql-lora", "weight": 1}],
  "tools": [ ...OpenAI tools array, see tools.example.json... ], "tool_choice": "auto",
  "dataset": {"images": {"count": 1, "width": 512, "height": 512}}
}
```

- `extra_body` (object, ≤ 16 KB) is merged into every chat request, also the calibration requests: Qwen3 thinking control, sampling parameters, any vLLM extra field. ibench owns `model`, `messages`, `stream`, `stream_options`, `max_tokens`, `min_tokens`, `ignore_eos`, `n`, `best_of`, `max_completion_tokens`; these keys are a validation error. `extra_body` is stored in the run file and shown in the report, so keys named `api_key`, `token`, `secret`, `password`, `authorization` are refused: put credentials in `endpoint.api_key` or `endpoint.headers`. The report shows it under "Test ayarları".
- `models` replaces `model` (both together are an error): every request picks a model by weight (missing/0 = 1), with a picker seeded by the run seed. At start ibench warns for every name that `/v1/models` does not list (vLLM lists loaded LoRA adapters there; check `--enable-lora` / `--lora-modules`). Each stage gets `by_model[]`: `model`, `requests`, `ok`, `errors`, `ttft`, `tpot`; the report has a small table per model. In a multi-target config a target may set `models`; a target's `model` or `models` replaces the shared one.
- `tools` (JSON array, ≤ 64 KB) and `tool_choice` are sent with every request. `stages[].tool_call_pct` is the share of successful requests whose answer streamed `tool_calls`. Tool-call deltas count as answer tokens, so TTFT is the time to the first content *or* tool-call token. Ready example: `tools.example.json`.
- `dataset.images` (`count` 1–8, `width`/`height` 16–2048 px, default 512; at most 4,194,304 pixels per request in total, e.g. 4 × 1024² or 1 × 2048²) turns every user message into content parts: the text, then `count` generated PNG data URLs (a grid of random colour blocks from the run seed, different for every request). Calibration (tokens/word) is text only, so the input token numbers of image requests come only from the server's `usage`; `input_tokens` sets the text part only.
- `ibench mock -lora sql-lora` lists extra model ids; the mock answers with `tool_calls` when `tools` are present and accepts image parts.

## Embeddings and rerank benchmarks

RAG also serves embedding and reranker models with vLLM. Set `"api": "embeddings"` or `"api": "rerank"` and `ibench` measures these endpoints instead of chat (default `"api": "chat"`). Example config: `embeddings.example.json`. You set `api` yourself; it is not auto-detected.

| `api` | Request | Items per request | Setting |
|---|---|---|---|
| `embeddings` | `POST /v1/embeddings` `{model, input: [texts]}` | `dataset.batch_size` texts (default 1) | Each text is `dataset.input_tokens` long |
| `rerank` | `POST /v1/rerank` `{model, query, documents: [...]}` | `dataset.documents` documents (default 16) | Each document is `dataset.input_tokens` long; the query is short (at most 32 tokens) |

- The answer is not streamed: only the end-to-end time (E2E) is measured. There is no TTFT, TPOT or ITL (`null` in the run file). Throughput: requests/s, **items/s** (`stages[].items_per_s`, texts or documents) and input tokens/s (`usage.prompt_tokens`; for rerank `usage.total_tokens`; empty when the server sends no usage).
- The **SLO** is `slo.e2e_ms` (default 1000): a level is in the SLO when p95 E2E is within it and errors are at most 1%. `slo.ttft_ms` / `slo.tpot_ms` are not used for these kinds. The report, `ibench compare`, `-fail-under`, the capacity plan and `load.search` use the same rule.
- The answer is validated: `data[].embedding` must be non-empty number arrays and their count must equal `batch_size`; for rerank the `results[]` count must equal `documents`, with valid, unique `index` values. A mismatch counts as a failed request.
- Every text/document starts with random words (a nonce), so the prefix cache cannot skip the work. `dataset.type` must be `synthetic`. `ignore_eos`, `output_tokens` and `shared_prefix_tokens` have no effect for these kinds.
- Calibration: the chat calibration (`max_tokens`, `ignore_eos`) is skipped. Tokens per word come from the `usage` of two small embedding/rerank requests; without usage it assumes 1.3 and warns.
- Report: KPIs (SLO capacity, items/s at the SLO, peak items/s, single-user E2E p50); charts for items/s, E2E p50/p95/p99 (with the SLO line), goodput and the E2E distribution; the stage table. No TTFT/TPOT/ITL charts. The CLI table has `öğe/s` (items/s) and `E2E` columns.
- `ibench compare` refuses two runs with different `api` kinds, or when only one of them was measured by a version before 0.4.1 (its items/s is too low) (exit code 2). A `baseline` follows the same rule. A custom report can use the `items_per_s` metric.
- The web UI has an "API türü" select (Sohbet / Embedding / Rerank) that shows the batch/documents field and the E2E SLO field.
- `ibench mock` serves these endpoints too: latency grows with batch size and load.

## Metrics and how they are measured

**Client side (per level)**

- TTFT, TTFO (first non-reasoning token, for reasoning models), TPOT, ITL (pooled per-chunk gaps), E2E: mean / p50 / p90 / p95 / p99.
- Output, input and total tok/s; steady-state output tok/s (the window from the first streamed token to the send of the last measured request, excluding ramp-up and tail); requests/s. Warmup requests that overlap the window count in req/s, input tok/s and output tok/s with the part that is inside the window (the server works on them too). So in one row req/s × mean tokens ≈ tok/s (normally ~1% apart; when TTFT is most of the answer time tok/s is up to about 10% higher, because a request counts evenly over its duration but its tokens only from the first one on), and at a steady load concurrency / E2E ≈ req/s. Items/s (embeddings/rerank) follows the same rule.
- The throughput in the report, the CLI table, the CSV, `summary.json` and the capacity plan is always the stage average (`out_tok_per_s`). The value of the steady part (`steady_out_tok_per_s`) is a separate line in the chart and a separate column in the level table.
- Versions before 0.4.1 did not count warmup requests in req/s, input tok/s, goodput req/s and items/s; at high concurrency these values are up to 20% too low. Do not compare those runs with new ones on these metrics. TTFT and output tok/s are not affected; TPOT and E2E are slightly too low only with `ignore_eos` off (more for short answers). The report shows a warning for such a run.
- Goodput: the percentage of requests that meet both the TTFT and the TPOT SLO.
- Client-side queue time in rate mode (`client_queue`, the wait for a `max_concurrency` slot). To avoid coordinated omission, TTFT, TTFO and E2E in rate mode count from the scheduled arrival time, so they include this wait. SLO, goodput and the recommendation use what a user sees.
- A stream that closes without `[DONE]` or a `finish_reason` is an error ("akış yarıda kesildi"). With `ignore_eos` on, a request whose `usage` reports fewer tokens than `max_tokens` is an error too ("ignore_eos uygulanmadı"). If the calibration request fails this way, `ignore_eos` is disabled with a warning.

**Server side (vLLM `/metrics`)**

Scraped every second, plus exact counter deltas at stage boundaries: queue / prefill / decode time, KV cache usage, running/waiting requests, prefix cache hit rate, preemptions (`null` when the server does not export the metric). If in a level the delta of `vllm:e2e_request_latency_seconds_count` differs from the number of requests sent by more than 10% (at least 2 requests), the metrics probably come from several pods or include other traffic: a warning is added and the server breakdown of that level is left out.

**GPU (DCGM exporter, via OpenShift monitoring)**

Queried from thanos-querier with a ServiceAccount token: utilization, memory, power, tokens per joule, tokens/s per GPU. DCGM samples reach Prometheus late, so the GPU numbers of all levels are queried 45 s after the last level ends. If `gpu_selector` is empty and there are more than 8 GPU series, the query covers every GPU of the cluster: a warning is added and tokens/s per GPU is not computed.

**GPU (local, `nvidia-smi`)**

When Prometheus/DCGM is not available (single machine, docker/podman, WSL, laptop), `ibench` samples `nvidia-smi` once per second on the machine it runs on and produces the same numbers: mean utilization over GPUs, summed memory and power. It is on by default (`"local_gpu": true`, or the checkbox in the UI) and is used only when Prometheus is not active. `nvidia-smi` must be on `PATH`, and `ibench` must run on the host that holds the GPU (an endpoint on another host is not measured). Memory is total used on the GPU, so other processes count too. Utilization is "a kernel was running", not saturation.

**Network and client health**

- Before the load starts, `ibench` measures the RTT to the endpoint with 10 small `GET /v1/models` requests on a warm connection (`resolved.network`: `rtt_ms_min`, `rtt_ms_p50`, `rtt_ms_p95`) and the TCP + TLS connect time of a fresh connection (`connect_ms`, median of 3). It is not a bandwidth test. With `HTTPS_PROXY` set, the connect time is the time to the proxy.
- Once per second the client samples itself (`timeseries[].cpu_pct`, `rx_bps`, `tx_bps`, `lag_ms`):
  - `cpu_pct`: CPU time of the `ibench` process (`getrusage(RUSAGE_SELF)` delta / wall time) as a percentage of the available cores (the smaller of `NumCPU` and `GOMAXPROCS`; in a CPU-limited container with Go 1.25+, `GOMAXPROCS` is the limit).
  - `rx_bps`, `tx_bps`: wire **bits** per second received and sent, TLS overhead included. They count the bytes on the load client's sockets (a wrapped `net.Conn`, one atomic add per socket read/write). The `/metrics` scrape uses the same client and is counted too.
  - `lag_ms`: the worst lateness of a 100 ms timer in that second. A saturated client wakes its timers late.
- `stages[].client` has the stage maximums: `cpu_pct_max`, `rx_mbps_max`, `tx_mbps_max` (megabits per second) and `lag_ms_p99`. If the mean client CPU of a stage is at or above 85%, or `lag_ms_p99` is above 50 ms, a warning is added: "istemci doyuma ulaştı, sonuçlar istemci sınırlı olabilir", with the level. A stage shorter than one second may have no client sample (`client` is `null`).
- `stages[].network_ms`: the part of the TTFT spent outside vLLM (network, Route/gateway, proxy) = client TTFT mean − server TTFT mean (`server.ttft_ms`, from `/metrics`), at least 0. The client mean is counted from the real send, so in rate mode the `client_queue` wait is not counted as network. `null` when the server TTFT is unknown. The server mean also includes warmup requests, the client mean does not.

**Provenance**

- `config.labels`: free-form labels, for example `{"gpu": "H100", "node_arch": "arm64", "quant": "fp8", "tp": "2"}`. At most 20 keys; a key is 1-40 characters of `[a-z0-9_.-]`; a value is at most 120 characters. Labels are shown in the report (config block and comparison table) and in the UI history. The UI form has a `key=value` text box for them.
- `resolved.ibench_version`, `resolved.client` (`os`, `arch`, `cpus`, `hostname`), `resolved.server_version` (vLLM `GET /version`, when it answers) and `resolved.cache_config` (the labels of `vllm:cache_config_info`, such as `block_size`, `num_gpu_blocks`, `gpu_memory_utilization`, when present).

**Timing**

- Monotonic clock.
- TTFT = request sent (in rate mode: the scheduled arrival time) → first non-empty content/reasoning chunk. Role-only and usage chunks are ignored.
- E2E ends at the last content chunk, or at the `finish_reason` chunk when the model ended the answer itself. The token that ends an answer has no text but `usage` counts it; without its time TPOT is too low.
- Token counts come from the server's `usage` field.

**Measurement quality warnings**

When the numbers are right but the conditions would mislead the reader, a warning goes into the run file and the report:

- **Prefix cache:** the prompts come from the vLLM prefix cache although no shared prefix was asked for. TTFT is then too low, because prefill is skipped. The usual cause is a second run with the same `seed`: remove `seed`, or restart vLLM.
- **Short req/s stage:** requests were sent for less than 3 times the duration of one request. Even an overloaded server can look fine in that time: set `load.min_duration_s`.
- **A level below the capacity is outside the SLO:** a level lower than the recommended one failed the SLO, so the measurement can be noisy.
- **Failed warmup requests:** they are not in the error count, so they are reported separately.

## Report

A single HTML file; plotly is embedded, so it opens air-gapped. It has a light/dark toggle. Up to 8 runs can be compared side by side.

- KPI tiles: highest load level within SLO (recommended capacity), throughput at that point, peak throughput, single-user TTFT, per-user tok/s, error rate, GPU.
- A plain-language "what does it mean" section: the breaking point and its cause (KV cache full, server queue, decode slowdown, preemptions).
- Charts:
  - Lines over load: throughput, TTFT, TPOT/ITL, E2E. Load levels that miss the SLO get a light red band ("SLO dışı"). The measure is p95: when only p99 crosses the SLO line there is no band.
  - SLO map: for every percentile (p50/p90/p95/p99) at every load level, the value as a multiple of its SLO. Blue is below the target, gray at the limit, red above.
  - Cumulative TTFT and TPOT distributions: read directly what share of requests meets the SLO at each load level.
  - Input length vs TTFT: one dot per request; the slope is prefill cost, the vertical spread is queueing.
  - Throughput vs per-user speed trade-off (SLO limit marked), goodput, queue/prefill/decode breakdown.
  - Timeline: open requests and server queue, live output tok/s per second, KV cache, GPU and the CPU of `ibench` itself.
  - The comparison report adds a capacity summary (tok/s at the SLO point and at peak, one bar per run) and one line per model over load for tok/s, req/s, TTFT p50/p95, TPOT p50/p95, ITL p99, E2E p50/p95, goodput, error rate and output tok/s per user.
- Comparison tables (more than one run, no `metrics`): "Metrik başına en iyi" (which model has the highest tok/s, the lowest TTFT/TPOT p95, the highest SLO capacity, the lowest error rate and the highest tok/s per GPU, at the SLO point and at peak), "Uçtan uca süre (E2E) ve dağılımı" (queue/prefill/decode bars per model at every load level, the mean E2E written on top), "Seviye bazında karşılaştırma" (every load level × tok/s, req/s, TTFT p50/p95, TPOT p50/p95, E2E p95, goodput, errors, input/output tokens: one sub-column per model, the best value in bold, a p95 over that model's SLO in red; embeddings/rerank: items/s and E2E) and "Fark" (% difference to the first model, or to the `baseline` of a named comparison, for tok/s, TTFT p95 and TPOT p95; green better, red worse). A multi-target run with `same_prompts` gets a note that all models got the same prompts.
- The "Gecikme ekseni: log / lineer" button switches the latency axis of the TTFT, E2E and distribution charts. Log is the default, so 60 ms at low load and 10 s under overload stay readable on one chart.
- Per-level table (with an "Ağ/proxy ms" column when the server TTFT is known), config (labels, versions, network probe) and glossary.
- The "what does it mean" section says which share of the TTFT is spent outside vLLM. The comparison table has a labels column.

## Config example

**Reference measurement: `base.json`.** A ready config for a vLLM on the same machine (`http://localhost:8000`): synthetic, 512 input / 256 output tokens (no deviation), 1-64 concurrent requests, 100 requests per level, SLO 2000 ms TTFT / 100 ms TPOT. The model name is empty: the first model of `/v1/models` is measured.

```bash
./bin/ibench run -f base.json -o base-run.json -html base-report.html
```

Results are comparable only with the same token counts, levels and SLO, so do not change the values; copy the file for another scenario. For another port, change `endpoint.url` and `endpoint.metrics_url` together. There is no `seed` on purpose: a fixed seed serves the second run from the prefix cache.

For `ibench run -f config.json`. Only the important fields are shown; the rest take defaults (synthetic 512/256 tokens, levels 1..64, 100 requests per level, SLO 2000 ms TTFT / 100 ms TPOT).

```json
{
  "name": "llama-3-8b-trial",
  "labels": { "gpu": "H100", "node_arch": "amd64", "quant": "fp8", "tp": "1" },
  "endpoint": {
    "type": "service",
    "name": "llama-predictor",
    "namespace": "my-models",
    "port": 80,
    "scheme": "http",
    "api_key": "",
    "verify_tls": true,
    "metrics_url": ""
  },
  "model": "llama-3-8b",
  "dataset": {
    "type": "synthetic",
    "input_tokens": 512,
    "input_std": 64,
    "output_tokens": 256,
    "output_std": 32,
    "shared_prefix_tokens": 0
  },
  "load": {
    "mode": "concurrency",
    "levels": [1, 2, 4, 8, 16, 32, 64],
    "requests_per_stage": 100,
    "warmup": 5,
    "timeout_s": 300
  },
  "ignore_eos": true,
  "slo": { "ttft_ms": 2000, "tpot_ms": 100 },
  "prometheus": {
    "enabled": true,
    "gpu_selector": "exported_namespace=\"my-models\""
  }
}
```

Note: the valid values of `dataset.type` and `load.mode` (synthetic / ShareGPT / custom; concurrency / request rate) match the options in the UI. In request-rate mode, `levels` are req/s values; `max_concurrency` and `burstiness` apply only in this mode.

## OpenShift deployment

The tool runs on OpenShift behind OAuth as a single replica. The steps below go from nothing to a working install.

### Files in the repo

| File | Content |
|---|---|
| `openshift/kustomization.yaml` | namespace `inference-bench`, collects the resources below |
| `serviceaccount.yaml` | ServiceAccount with the OAuth redirect annotation |
| `rbac.yaml` | `inference-bench-resolver` ClusterRole (get/list on pods, services, routes, KServe inferenceservices; read only) + ClusterRoleBinding; binding to `cluster-monitoring-view`; `system:auth-delegator` for oauth-proxy |
| `pvc.yaml` | 2Gi, RWO. Run history lives here |
| `build.yaml` | ImageStream + BuildConfig (Binary source, Docker strategy) |
| `deployment.yaml` | `ibench serve` (8080) + oauth-proxy sidecar (8443); `Recreate`, 1 replica |
| `service.yaml` | 8443, serving cert from service-ca |
| `route.yaml` | reencrypt |
| `networkpolicy.yaml` | Only 8443 is reachable; the unauthenticated 8080 stays pod-local |
| `job-run.yaml` | Optional, not in the kustomization: ConfigMap + `ibench run` Job (section 9 below) |
| `demo-mock.yaml` | Optional: Deployment + Service `ibench-mock` (port 8000) running `ibench mock`, same image |
| `cronjob-run.yaml` | Optional: nightly `ibench run` CronJob (section 10) |
| `tekton-task.yaml` | Optional: Tekton Task `ibench-run` for pipelines (section 10) |
| `servicemonitor.yaml` | Optional example: ServiceMonitor + reader ServiceAccount for `GET /metrics` (section 11) |
| `rbac-sweep.yaml` | Optional, per model namespace: get + patch on InferenceServices/Deployments for `ibench sweep` with `runtime: openshift` |

The `Dockerfile` is multi-stage: build on ubi9 go-toolset, run on ubi9 ubi-micro. The image is about 40 MB and runs as a non-root arbitrary UID. `ENTRYPOINT ibench`, `CMD serve`.

### 0. Prerequisites

- The `oc` CLI, logged in (`oc login`).
- Cluster-admin once, for the ClusterRole and ClusterRoleBindings. An admin can do this for you; if you do not want to use cluster-admin, see [least privilege](#least-privilege) below.
- Clone this repo and enter it:

```bash
git clone <this-repo-url> inference-bench && cd inference-bench
```

### 1. Create the project

```bash
oc new-project inference-bench
```

### 2. Create the cookie secret

oauth-proxy needs this secret to sign the session cookie. The deployment expects the name `inference-bench-cookie` (key: `session_secret`). Do not commit it to the repo.

```bash
oc create secret generic inference-bench-cookie \
  --from-literal=session_secret="$(openssl rand -base64 24 | tr -d '\n')"
```

### 3. Apply the resources

```bash
oc apply -k openshift/
```

### 4. Build the image

Binary build: your local source is uploaded to OpenShift and built inside the cluster. Apart from the base images from `registry.access.redhat.com`, no internet access is needed.

```bash
oc start-build inference-bench --from-dir=. --follow
oc rollout status deploy/inference-bench
```

The deployment rolls out by itself when the build finishes, through the ImageStream trigger.

Notes:

- **Smaller upload:** `--from-dir=.` uploads everything in the directory (`.git`, the `ibench` binary in the root, `bin/`: about 80 MB). `.dockerignore` only applies during the build; it does not shrink the upload. To upload only the source (about 2.5 MB):
  ```bash
  git archive --format=tar.gz -o /tmp/ibench-src.tgz HEAD ':(exclude)bin' ':(exclude)docs'
  oc start-build inference-bench --from-archive=/tmp/ibench-src.tgz --follow
  ```
  `oc start-build --from-repo=.` also works, but the committed `bin/` (about 30 MB) is still uploaded.
- **Version:** the output of `ibench version` comes from the `VERSION` build arg in the BuildConfig (`build.yaml`; its default is the `VERSION` in the Makefile, so update both together; CI checks this). For one build: `oc start-build inference-bench --build-arg VERSION=0.3.1 ...`.
- **Namespace:** the image path in `deployment.yaml` (`.../inference-bench/inference-bench:latest`) and the `--openshift-sar` argument of oauth-proxy have the namespace `inference-bench` written in. The `namespace:` in `kustomization.yaml` does not rewrite them. If you use another namespace, change these two places (and the image path in `job-run.yaml`) by hand.

### 5. Open the UI

```bash
oc get route inference-bench -o jsonpath='{.spec.host}'
```

Open `https://<host>` and log in with your OpenShift account. To get in you need `get pods` in the `inference-bench` namespace (project admin, edit or view is enough).

### 6. Try it without a GPU

```bash
oc apply -n inference-bench -f openshift/demo-mock.yaml
```

In the UI choose endpoint type `Service`, name `ibench-mock`, namespace `inference-bench`, port `8000`, scheme `http`. Click "Test connection", then start.

### 7. A real model

- **OpenShift AI / KServe vLLM ServingRuntime:** the Service is usually named `<isvc-name>-predictor`. For RawDeployment the port is 80; check with `oc get svc -n <ns>`. Alternatively use the Route type and enter the Route name.
- **Token-protected endpoint:** put the token into the "API key" field. `oc create token <sa> -n <ns>` or the model's token secret both work.
- **Pick from the cluster:** "Kümeden seç" (pick from the cluster) in the form lists the InferenceServices (name, URL, ready), and the Services and Routes that look like model servers (names, labels, annotations or port names with `vllm`, `predictor`, `openai`, `kserve`, `llm`, `model`, `serving`) in the namespace of the form, or in every `IBENCH_NAMESPACES` namespace when it is empty. Choosing one fills the endpoint fields. API: `GET /api/discover?namespace=<ns>`. It works only in the pod (ServiceAccount token); a permission that is missing for one kind is a warning.
- **LiteLLM:** type `litellm`; enter url, model name and key. Server metrics do not come through LiteLLM; to get them, set "metrics URL" to `http://<vllm-svc>.<ns>.svc.cluster.local:<port>/metrics`.

### 8. GPU telemetry

- The NVIDIA GPU Operator must be installed and the DCGM exporter must be scraped by cluster monitoring (the GPU operator namespace needs the label `openshift.io/cluster-monitoring=true`).
- Check: in the console, go to Observe → Metrics and query `DCGM_FI_DEV_GPU_UTIL`.
- In the UI, fill the "GPU selector" field, for example `exported_namespace="my-models"` or `Hostname="gpu-node-1"`.
- DCGM is scraped every 15-30 s. Make each level last at least 60 s, otherwise the GPU chart will be empty or noisy.
- The app queries `thanos-querier.openshift-monitoring.svc:9091` with the ServiceAccount token; the `cluster-monitoring-view` binding is in `rbac.yaml`.
- The ServiceAccount token is sent only to that built-in Thanos address. A custom `prometheus.url` gets no token; for `ibench run` set `IBENCH_PROM_TOKEN` (never written to the run file).
- `endpoint.url`, `endpoint.metrics_url` and `prometheus.url` must not contain `user:password@` or `?token=`: addresses are written to the run file and the report.
- `api_key` and `endpoint.headers` are sent to `metrics_url` only when it is the same server as the endpoint (scheme, host, port). A LiteLLM key does not go to the `/metrics` of the vLLM behind it.

### Access control

| Env (`ibench serve`) | Effect |
|---|---|
| `IBENCH_BEHIND_PROXY=1` | Set in `deployment.yaml`. The run owner is taken from `X-Forwarded-User` (oauth-proxy `--pass-user-headers`) and shown in the history list. Only the owner, or a user in `IBENCH_ADMINS`, can stop or delete the run. A run without owner (local use) can be changed by anyone. Safe only because the Service and the NetworkPolicy expose the proxy port 8443 alone; do not expose 8080. |
| `IBENCH_ADMINS=a,b` | Users who can stop/delete any run. |
| `IBENCH_NAMESPACES=ns1,ns2` | `service`/`route`/`pod` endpoints only in these namespaces (UI and API). Empty = any namespace (old behaviour). A plain `url` is not limited. Also limits "Kümeden seç" (`/api/discover`). |
| `IBENCH_HOSTS=name1,name2` | Only without `IBENCH_TOKEN` and `IBENCH_BEHIND_PROXY`: the domain names that `serve` may be opened by (a port is not needed and is ignored). IP addresses, `localhost` and names without a dot (`http://ibench:8080`) always work; any other name gets `403`. This stops DNS rebinding: a malicious web page cannot point its own domain at this machine and read or delete runs. |
| `IBENCH_TOKEN=...` | Outside OpenShift: every `/api` request needs `Authorization: Bearer <token>`. In the browser, open `/?token=<token>` once (or enter it when the UI asks); it is kept in a cookie. |

`serve` prints a warning when it listens on a non-loopback address with neither `IBENCH_TOKEN` nor `IBENCH_BEHIND_PROXY`. Requests to link-local addresses (cloud metadata `169.254.169.254`, `fe80::/10`, `fd00:ec2::254`) are always refused, in `serve` and in `run`.

### 9. Headless run as a Job (optional)

You can run `ibench run` from the same image. Ready-made manifest: [`openshift/job-run.yaml`](openshift/job-run.yaml) (ConfigMap + Job). It is not in `kustomization.yaml`; you apply it by hand when you need it:

```bash
# 1. edit the endpoint, model and load in the ConfigMap inside openshift/job-run.yaml
oc apply --dry-run=client -f openshift/job-run.yaml   # syntax check
oc apply -f openshift/job-run.yaml
oc logs -f job/ibench-run
```

The manifest does these on purpose:

- `backoffLimit: 0`: a failed benchmark does not restart by itself. The default (6) would load a live model up to 7 times.
- `ttlSecondsAfterFinished: 86400`: the finished Job and pod are deleted after 1 day; the result stays on the PVC.
- `resources`: requests == limits for CPU and memory, so a noisy neighbour does not change the measured latency.
- The output goes to `/data/runs/ibench-run.json`. `ibench serve` lists only the files in `runs/`, and the file name must be the run id. `ibench run -o` uses the file name (without `.json`) as the run id, so the result shows in the UI. A file written to the PVC root, like `/data/run.json`, never shows in the UI.

To run again: `oc delete job ibench-run && oc apply -f openshift/job-run.yaml` (the result file is overwritten). To keep the old result, change the Job name and the `-o` file name.

For Service/Route/Pod name resolution the ServiceAccount needs the `inference-bench-resolver` permissions; the `serviceAccountName` in the manifest provides them. The PVC is `ReadWriteOnce`, so the Job pod must run on the same node as the serve pod; if not, the pod stays `Pending` (use a separate PVC then).

### 10. Nightly runs and pipelines (optional)

- [`openshift/cronjob-run.yaml`](openshift/cronjob-run.yaml): ConfigMap + CronJob (01:17 every night, `concurrencyPolicy: Forbid`, `backoffLimit: 0`). The output is `/data/runs/nightly-{id}.json`, so every night is its own run in the UI. Start one now: `oc create job --from=cronjob/ibench-nightly ibench-nightly-manual`.
- [`openshift/tekton-task.yaml`](openshift/tekton-task.yaml): Task `ibench-run` with workspaces `config` (config.json) and `output` (run file + report). The TaskRun fails with the exit code of `ibench run`: `0` done, `1` failed, `2` invalid config, `3` SLO capacity under the `fail-under` param. A second Task, `ibench-compare`, runs `ibench compare base.json new.json` and fails with exit code `3` on a regression against a baseline run.
- Check: `oc apply --dry-run=client -f openshift/cronjob-run.yaml` (the Tekton Task needs the Tekton CRDs on the cluster for the dry run).

### 11. Prometheus metrics (optional)

`ibench serve` exports the newest finished run per (name, model) on `GET /metrics` (Prometheus text format):

| Gauge | Value |
|---|---|
| `ibench_slo_capacity_level` | Highest load level within the SLO (0 = none) |
| `ibench_out_tok_per_s_at_slo` | Output tok/s at that level (0 = none) |
| `ibench_peak_out_tok_per_s` | Highest output tok/s |
| `ibench_ttft_p95_ms_at_slo` | TTFT p95 at that level (absent when no level is in the SLO) |
| `ibench_run_timestamp_seconds` | End time of the run |

Labels: `run` (id), `name`, `model` and the run labels (`config.labels`; characters other than `a-z A-Z 0-9 _` become `_`, a name that collides gets the prefix `label_`). One series per name + model keeps the cardinality bounded.

Access: like the API. With `IBENCH_TOKEN` set, send `Authorization: Bearer <IBENCH_TOKEN>`; without it (and without oauth-proxy) no token is needed. On OpenShift, Prometheus scrapes through oauth-proxy (8443) with a ServiceAccount token: add `--openshift-delegate-urls={"/metrics":{"namespace":"inference-bench","resource":"services","verb":"get"}}` to oauth-proxy (commented in `deployment.yaml`) and apply the example [`openshift/servicemonitor.yaml`](openshift/servicemonitor.yaml) (user workload monitoring must be on). Example alert: `ibench_slo_capacity_level{name="nightly"} < 16`.

### Least privilege

Delete the cluster-wide resolver binding and create RoleBindings only in the model namespaces:

```bash
oc delete clusterrolebinding inference-bench-resolver   # the name must match the one in rbac.yaml
oc create rolebinding inference-bench-resolver -n <model-ns> \
  --clusterrole=inference-bench-resolver \
  --serviceaccount=inference-bench:inference-bench
```

### NetworkPolicy (model namespace)

OpenShift AI model namespaces often have NetworkPolicies. Allow ingress from the `inference-bench` namespace to the model pods:

```yaml
apiVersion: networking.k8s.io/v1
kind: NetworkPolicy
metadata:
  name: allow-inference-bench
  namespace: <model-ns>
spec:
  podSelector: {}
  policyTypes: [Ingress]
  ingress:
    - from:
        - namespaceSelector:
            matchLabels:
              kubernetes.io/metadata.name: inference-bench
```

### crc / OKD and air-gapped notes

- **crc / OKD:** the `registry.redhat.io` image needs a pull secret. For a local setup, change the oauth-proxy image in `deployment.yaml` to `quay.io/openshift/origin-oauth-proxy:4.16`.
- **Air-gapped:** mirror the two base images (ubi9 go-toolset, ubi9 ubi-micro) and the oauth-proxy image into your internal registry. Nothing else is downloaded; ShareGPT is already in the binary.
- Deployment is `Recreate` with one replica: the PVC is RWO, and only one benchmark should run at a time.

### Troubleshooting

| Symptom | Cause / fix |
|---|---|
| "No permission (403)" | Make sure the ServiceAccount is bound to the resolver ClusterRole (ClusterRoleBinding, or a RoleBinding in the target namespace). The logged-in user also needs `get pods` in the `inference-bench` namespace. |
| "/metrics could not be read" | You are behind LiteLLM, or metrics are on another port. Put the vLLM `/metrics` address in the "metrics URL" field. |
| x509 / TLS error | Self-signed Route: turn off `verify_tls`, or use the Service URL instead of the Route. |
| "GPU telemetry off" | Check the DCGM selector and the monitoring integration (step 8). `DCGM_FI_DEV_GPU_UTIL` must show up in Observe → Metrics. |
| "connection refused" / timeout from the pod | NetworkPolicy in the model namespace; apply the example above. |
| OAuth loop (keeps returning to login) | Wrong cookie secret name/key (`inference-bench-cookie` / `session_secret`) or the OAuth redirect annotation on the ServiceAccount. |
| Test stuck at high concurrency | Raise `timeout_s` and check the server's `max_num_seqs`: requests may be waiting in the server queue. |

## Why Go?

Measured against a mock server with known truth (TTFT 200 ms, ITL 20 ms). The earlier single-process Python asyncio client added +35 ms to TTFT p99 at concurrency 64 and +145 ms at 256. Its ITL became meaningless above ~1000 streams because it is capped at one CPU core. The Go client, using multiple cores, stayed within about ±5 ms up to 2048 concurrent streams.

| c | Python TTFT p99 | Go TTFT p99 (warm) | Python ITL p99 | Go ITL p99 |
|---|---|---|---|---|
| 64 | 235 ms | 207 ms | 43.8 ms | 21.7 ms |
| 256 | 345 ms | 232 ms | 72.4 ms | 31.7 ms |
| 2048 | 1716 ms | 202-205 ms | 236.6 ms | 20.8 ms |

Truth: TTFT 200 ms, ITL 20 ms.

## Comparison with existing tools

| | `vllm bench serve` | NVIDIA AIPerf | Inference Bench |
|---|---|---|---|
| Client | Python, single-process asyncio | Python, multi-process (ZeroMQ workers) | Go, goroutines, single binary |
| Tokenizer needed | yes (HF) | yes by default (HF) | no (server usage + calibration) |
| Server metrics | only spec-decode counters | yes (vLLM, SGLang, TRT-LLM, Dynamo) | vLLM `/metrics` |
| GPU telemetry | no | DCGM / pynvml | DCGM via OpenShift monitoring |
| UI / history | no | terminal dashboard + plot command | web UI, run history, comparison |
| Kubernetes | no | operator / CRDs | OpenShift-native: resolve Service/Route/Pod names, OAuth |
| Report | JSON (+ optional plots) | JSON/CSV + PNG plots | single HTML with plain-language interpretation |

What AIPerf has that we do not: trace replay, multi-turn conversations, multimodal input, and support for many server types. If you need those, AIPerf is the better fit. Inference Bench has a narrower goal: measure a vLLM or OpenAI-compatible endpoint on OpenShift correctly and present the result in a readable way.

## Screenshots

All are demo data from `ibench mock`.

Three models measured with one config and compared with `comparisons` (see `comparisons.example.json`):

![All three models (comparison.html): same-prompts note, best per metric, per-level comparison, difference](docs/screenshots/comparison-3-models.png)

![Comparison: Llama vs Qwen](docs/screenshots/compare-llama-qwen.png)

![Comparison: chosen metrics only](docs/screenshots/compare-custom-metrics.png)

![Comparison: an older run file as baseline](docs/screenshots/compare-baseline.png)

![UI: comparison links in the history](docs/screenshots/ui-comparison-links.png)

**Web UI**

![Web UI](docs/screenshots/ui.png)

**Report (light)**

![Report, light theme](docs/screenshots/report.png)

**Report (dark)**

![Report, dark theme](docs/screenshots/report-dark.png)

**Model comparison**

![Model comparison](docs/screenshots/compare.png)

## Glossary

| Term | Meaning |
|---|---|
| TTFT | Time To First Token. Time from sending the request to the first token. What the user waits for before the answer starts. |
| TTFO | Time To First Output token. For reasoning models, the time to the first real output token after the thinking part. |
| TPOT | Time Per Output Token. Average time per token after the first; the inverse of per-user streaming speed. |
| ITL | Inter-Token Latency. Time between consecutive chunks; shows stalls. |
| Prefill / decode | Prefill: the prompt is processed in one pass; it determines TTFT. Decode: tokens are generated one by one; it determines TPOT. |
| Goodput | Share of requests that meet both the TTFT and TPOT SLO. A more honest capacity measure than raw throughput. |
| KV cache | Memory the model keeps for earlier tokens. When it fills up, new requests wait or running ones are preempted. |

## Project layout

- `main.go`: CLI
- `engine.go`: load generation and measurement
- `server.go`: HTTP API
- `server_ui.go`: the UI's history list (search, paging, cache), download, import and custom report routes
- `report.go`: HTML report
- `capacity.go`: capacity plan (replicas, GPUs, cost); `compare.go`: `ibench compare`, `-fail-under`, CSV export
- `mock.go`, `mock_pooled.go`: fake vLLM server (chat; embeddings and rerank)
- `embed.go`: embeddings and rerank benchmarks (`api`), `embeddings.example.json`: example config
- `multi.go`: multi-target runs (`targets`), `multi.example.json`: example config
- `session.go`: multi-turn chat sessions (`dataset.type: "multiturn"`), `multiturn.example.json`: example config; `inputsweep.go`: input-length sweep (`dataset.input_tokens_sweep`)
- `search.go`: SLO-driven capacity search (`load.search`), `search.example.json`: example config
- `workload.go`: request workload options (`extra_body`, `models` mix, `tools`, `dataset.images`), `tools.example.json`: example tools array
- `sweep.go`: server parameter sweep (`ibench sweep`), `sweep.example.json`: example config
- `sweep_openshift.go`: sweep runtime `openshift` (patch + rollout + restore through the Kubernetes API)
- `discovery.go`: model discovery for "Kümeden seç" (`/api/discover`)
- `exporter.go`: Prometheus `/metrics` of `ibench serve`
- `gpu_local.go`: local `nvidia-smi` GPU telemetry
- `nethealth.go`: network probe and client health (CPU, bytes, timer lag)
- `provenance.go`: labels, client info, vLLM version and cache config
- `quality.go`: measurement quality warnings
- `urls.go`: rules for the addresses in a config (secrets, which server gets the key)
- `.github/workflows/build.yml`: test + multi-platform binary build on every push
- `web/`: `index.html`, `report.html`, `plotly.min.js`
- `assets/sharegpt.jsonl`: embedded ShareGPT subset
- `openshift/`: OpenShift manifests
- `Dockerfile`: multi-stage image
- `bin/`: prebuilt Linux binaries (amd64, arm64) and the `ibench` wrapper that picks the architecture
- `AGENTS.md`: usage and development instructions for AI agents; `config.example.json`: the example config to copy; `base.json`: the reference measurement config for a localhost vLLM; `report.example.json`: an example custom report file
- `Makefile`: `make dist` rebuilds `bin/`
- `tools/prepare_sharegpt.py`: helper script that prepares the ShareGPT subset
