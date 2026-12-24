# Inference Bench

LLM inference endpoint'lerini (vLLM ve OpenAI uyumlu her sunucu) production'a çıkmadan önce ölçen benchmark aracı.

**Türkçe** · [English](README.en.md)

![Web arayüzü](docs/screenshots/ui.png)

![Rapor](docs/screenshots/report.png)

*Ekran görüntüleri `ibench mock` ile üretilen demo veridir, gerçek bir model ölçümü değildir.*

## Ne yapar?

- Bir endpoint'e kontrollü yük bindirir (eşzamanlılık veya istek hızı taraması) ve her yük seviyesinde TTFT, TPOT, ITL, E2E, throughput, goodput ölçer.
- vLLM `/metrics` ve DCGM exporter'dan sunucu ve GPU tarafını aynı zaman çizelgesine koyar. Böylece "nerede koptu" sorusunun yanında "neden koptu" cevabını da verir (KV cache doldu, sunucu kuyruğu, decode yavaşladı, preemption).
- Tek dosyalık, internet gerektirmeyen HTML rapor üretir. Rapor, SLO içinde taşınabilen en yüksek yük seviyesini (önerilen kapasite) düz bir dille anlatır.
- Tek statik Go binary'si: `ibench`. Sadece standart kütüphane, Python yok. Web arayüzü ve ShareGPT alt kümesi binary'nin içinde gömülü.
- OpenShift üzerinde OpenShift OAuth arkasında çalışır; Service, Route ve Pod adlarını Kubernetes API'den kendisi çözer.

Bir yapay zekâ ajanına (Copilot, Claude vb.) kullandıracaksan repoyu ver ve [AGENTS.md](AGENTS.md) dosyasını okumasını söyle: hazır binary ile ölçüm adımları, config alanları, çıkış kodları ve hata tablosu orada.

Aynı anda tek benchmark çalışır. Paralel çalıştırmalar birbirinin ölçümünü bozacağı için bilerek böyle.

## İçindekiler

- [Hızlı başlangıç (lokal)](#hızlı-başlangıç-lokal)
- [Hazır binary (OpenShift pod, amd64 / arm64)](#hazır-binary-openshift-pod-amd64--arm64)
- [CLI](#cli)
- [Özel rapor](#özel-rapor)
- [Kapasite planı, maliyet ve CI kapısı](#kapasite-planı-maliyet-ve-ci-kapısı)
- [Çok hedefli ölçüm](#çok-hedefli-ölçüm)
- [Çok turlu sohbet ve giriş uzunluğu taraması](#çok-turlu-sohbet-ve-giriş-uzunluğu-taraması)
- [Sunucu parametre sweep'i](#sunucu-parametre-sweepi)
- [Endpoint tipleri](#endpoint-tipleri)
- [Yük ve prompt ayarları](#yük-ve-prompt-ayarları)
- [Embedding ve rerank ölçümü](#embedding-ve-rerank-ölçümü)
- [Metrikler ve ölçüm yöntemi](#metrikler-ve-ölçüm-yöntemi)
- [Rapor](#rapor)
- [Config örneği](#config-örneği)
- [OpenShift kurulumu](#openshift-kurulumu)
- [Neden Go?](#neden-go)
- [Mevcut araçlarla karşılaştırma](#mevcut-araçlarla-karşılaştırma)
- [Ekran görüntüleri](#ekran-görüntüleri)
- [Sözlük](#sözlük)
- [Proje yapısı](#proje-yapısı)

## Hızlı başlangıç (lokal)

```bash
make ibench            # make yoksa: go build -o ibench .  (sürüm "dev" görünür)
./ibench mock -addr :8001 &
./ibench serve         # http://localhost:8080 → URL: http://localhost:8001
go test ./...          # yerleşik mock'a karşı uçtan uca test
```

`ibench serve` açıldıktan sonra tarayıcıda `http://localhost:8080` adresine git, endpoint tipi olarak `url` seç, `http://localhost:8001` yaz, "Bağlantıyı test et" ile doğrula ve başlat. GPU gerekmez.

## Hazır binary (OpenShift pod, amd64 / arm64)

Derleme gerekmez: `bin/` altında statik (CGO'suz, bağımlılıksız) Linux binary'leri repoda durur. Pod'da Go, Python veya paket kurulumu gerekmez.

| Dosya | Node mimarisi |
|---|---|
| `bin/ibench-linux-amd64` | x86_64 (Intel / AMD) |
| `bin/ibench-linux-arm64` | aarch64 (ARM) |
| `bin/ibench` | Küçük `sh` sarmalayıcı: `uname -m` ile doğru binary'yi seçer |

Pod'un içinde (git olan bir imajda):

```bash
git clone --depth 1 https://github.com/mustafacavusoglu/inference-bench.git && cd inference-bench
./bin/ibench version
./bin/ibench run -f config.json -o /tmp/run.json -html /tmp/report.html
```

Pod'da git yoksa binary'yi dışarıdan kopyala (mimariyi `oc get node -o wide` ya da pod'da `uname -m` ile gör):

```bash
oc cp bin/ibench-linux-arm64 <pod>:/tmp/ibench
oc exec <pod> -- /tmp/ibench run -f /tmp/config.json -o /tmp/run.json -html /tmp/report.html
oc cp <pod>:/tmp/report.html report.html
```

Dikkat edilecekler:

- OpenShift pod'larında çalışma dizini çoğunlukla yazılamaz. Çıktıları `/tmp` gibi yazılabilir bir yere ver; arayüz için `./bin/ibench serve -data /tmp/ibench-data`.
- İstemcinin kendi CPU'su ölçümü etkiler. amd64 ve arm64 node'ları karşılaştırırken model endpoint'i aynı kalsın, yalnızca istemci pod'unun node'u değişsin (ya da tersi); ikisini birden değiştirme.
- Binary'leri yeniden üretmek için: `make dist` (çıktı `bin/`). macOS ve Windows binary'leri repoda değil; GitHub Actions her push'ta artifact olarak, `v*` etiketinde Release olarak üretir.

## CLI

| Komut | Açıklama |
|---|---|
| `ibench serve [-addr :8080] [-data ./ibench-data]` | Web arayüzü + API. `DATA_DIR` ortam değişkeni de çalışır. Çalıştırmalar data dizininde JSON olarak saklanır (OpenShift'te PVC). |
| `ibench run -f config.json [-o run.json] [-html report.html] [-fail-under N]` | Arayüzsüz çalıştırma (CI veya OpenShift Job). Seviye başına özet tablo basar; config'te `plan` varsa altına kapasite planını da yazar. `-fail-under N`: SLO içi kapasite seviyesi N'in altındaysa çıkış kodu 3. |
| `ibench run -f multi.json [-o outdir]` | Config'te `targets` varsa: her hedef için bir run (sırayla ya da `"parallel": true` ile aynı anda), `summary.json` + `comparison.html`. Bkz. [Çok hedefli ölçüm](#çok-hedefli-ölçüm). |
| `ibench sweep -f sweep.json [-o outdir]` | Sunucuyu podman/docker ile her bayrak varyantı için başlat (ya da OpenShift InferenceService/Deployment argümanlarını yamala), her birini ölç, `comparison.html` + `summary.json` yaz. Bkz. [Sunucu parametre sweep'i](#sunucu-parametre-sweepi). |
| `ibench report [-o report.html] run1.json [run2.json ...]` | Tek rapor; birden fazla dosya verirsen karşılaştırma raporu. `-o` yoksa stdout'a yazar (`> report.html` da olur). |
| `ibench report -f report.json > report.html` | Özel rapor: hangi run dosyaları ve hangi metrikler. Bkz. [Özel rapor](#özel-rapor). |
| `ibench report -metrics` | `report.json` içinde kullanılabilen metrik adlarını listeler. |
| `ibench report -csv run1.json [run2.json ...] [-o x.csv]` | HTML yerine CSV: run × seviye başına bir satır. `-f report.json` ile birlikte kullanılırsa `metrics` listesi de sütun olur. |
| `ibench compare old-run.json new-run.json [-max-drop 10]` | İki run'ı karşılaştırır (vLLM/model yükseltmesi sonrası CI için). SLO kapasitesi veya SLO'daki tok/s %N'den fazla düşerse çıkış kodu 3. |
| `ibench mock [-addr :8000] [-model mock-model] [-speed 1]` | Sahte vLLM sunucusu: streaming, batching yavaşlaması, KV cache, `/metrics`. GPU olmadan aracı denemek için. |
| `ibench version` (`-v`, `--version`) | Sürüm. |
| `ibench help` (`-h`, `--help`) | Kullanım özeti, çıkış kodu 0. |

`ibench run` çıkış kodları: `0` bitti, `1` ölçüm başarısız/durduruldu veya sonuç dosyası (`-o`, `-html`) yazılamadı, `2` config eksik/geçersiz ya da çıktı dosyası baştan yazılamıyor (hiç istek gönderilmez), `3` ölçüm tamam ama `-fail-under` kapısı geçilemedi (çok hedefli config'te herhangi bir hedef eşiğin altındaysa). Öncelik: `1` ve `2`, `3`'ten önce gelir.

`-o` dosya adındaki `{id}` yeni bir run id'si olur (`20261222-011700-ab12`): `-o /data/runs/nightly-{id}.json` her zamanlanmış çalıştırmada yeni bir dosya yazar ve dosya adı `ibench serve`'ün listelediği run id'sidir.

## Özel rapor

Raporu özelleştirmek için run dosyalarını ve görmek istediğin metrikleri bir JSON dosyasına yaz (örnek: `report.example.json`):

```json
{
  "title": "Llama 8B ↔ Qwen 7B (H100)",
  "runs": [
    { "file": "results/run-llama.json", "name": "Llama 8B" },
    "results/run-qwen.json"
  ],
  "metrics": ["out_tok_per_s", "ttft.p95", "tpot.p95", "goodput_pct", "server.kv_cache_max_pct"]
}
```

```bash
./ibench report -f report.json > report.html
./ibench report -metrics        # geçerli metrik adları
```

- `runs`: 1–8 run dosyası. Düz dosya adı ya da `{"file", "name"}`; `name` rapordaki etiketi değiştirir. Göreli yollar `report.json`'ın klasörüne göredir.
- `metrics`: her metrik için yüke göre bir grafik (her model bir çizgi) ve seviye bazında tabloda bir sütun. TTFT/TPOT yüzdeliklerinde SLO çizgisi çizilir, p95 SLO'yu aşarsa tabloda kırmızı görünür. Boş bırakırsan standart rapor/karşılaştırma çıkar (yalnız başlık ve etiketler değişir).
- `sections`: özel raporun hangi bölümleri hangi sırayla göstereceği: `summary`, `charts`, `table`, `insights`, `timeline`, `kpis` (örneğin `["kpis", "insights", "charts", "timeline"]` tek run için KPI kutularını, yorumları ve zaman çizelgesini geri getirir). Yazılmazsa `summary`, `charts`, `table`.
- Hiçbir testin hiçbir seviyesinde olmayan metrik (örneğin vLLM `/metrics` erişilemediyse `server.*`, Prometheus yoksa `gpu.*`) üstte bir uyarı kutusunda listelenir ve grafiği çizilmez.
- Bilinmeyen alan, bilinmeyen ya da tekrarlanan metrik veya bölüm hata verir (çıkış kodu 2).
- Testlerin SLO'ları farklıysa karşılaştırma ve özel rapor grafikleri her testin kendi SLO çizgisini kendi renginde çizer.
- Her tablonun "CSV indir" (UTF-8 BOM'lu) ve "Markdown kopyala" düğmeleri var. Tarayıcıda, ağsız çalışır; yazdırırken gizlenir.

## Kapasite planı, maliyet ve CI kapısı

**Kapasite planı.** Config'e (veya `report.json`'a) `plan` yazarsan SLO içi kapasiteden (`recommend()`: SLO'yu sağlayan en yüksek yük seviyesi; `concurrency` kipinde eşzamanlı kullanıcı, `rate` kipinde istek/s) hedef yük için replika, GPU ve maliyet hesaplanır. Tüm alanlar isteğe bağlıdır:

```json
"plan": { "target_users": 500, "target_rps": 0, "gpus_per_replica": 1, "gpu_hour_cost": 2.5, "currency": "USD" },
"gpus": 1
```

- Gereken replika = `ceil(hedef / replika başına SLO kapasitesi)` (`concurrency` kipinde `target_users`, `rate` kipinde `target_rps` kullanılır). GPU = replika × `gpus_per_replica`.
- GPU/replika sırası: `plan.gpus_per_replica`, sonra `config.gpus`, sonra `resolved.gpus` (DCGM/nvidia-smi), sonra 1. `config.gpus`, DCGM sayı vermediğinde ölçülen replikanın GPU sayısını elle verir.
- 1M çıkış token maliyeti = `gpu_hour_cost × gpus_per_replica / (SLO noktasındaki tok/s × 3600) × 1e6`. Saatlik maliyet = GPU × `gpu_hour_cost`.
- Hiçbir seviye SLO'yu sağlamıyorsa plan "SLO'yu sağlayan yük seviyesi yok" der; sıfıra bölme olmaz.
- `ibench run` tablonun altına "Kapasite planı" yazar. Raporda (tek run, karşılaştırma ve özel rapor) "Kapasite planı" bölümü çıkar. `report.json` içindeki `plan`, run'ların kendi `config.plan` değerinin yerine geçer.

**CSV.** `ibench report -csv run1.json run2.json -o sonuc.csv`: sütunlar `run, mode, level, slo_capacity` ve ana metrikler (`requests, ok, errors, req_per_s, out_tok_per_s, steady_out_tok_per_s, ttft.p50, ttft.p95, tpot.p50, tpot.p95, e2e.p95, goodput_pct`). `-f report.json` ile `metrics` listesindeki metrikler de eklenir (adlar `ibench report -metrics` ile aynı). Veri yoksa hücre boş kalır.

**CI kapıları** (çıkış kodu 3):

```bash
./bin/ibench run -f config.json -o run.json -fail-under 32          # SLO kapasitesi 32'nin altındaysa (ya da hiç seviye SLO'da değilse) çıkış 3
./bin/ibench compare old-run.json run.json -max-drop 10               # vLLM / model yükseltmesi sonrası gerileme kontrolü
```

`compare`, taban ve yeni run için SLO içi kapasite seviyesini, SLO'daki tok/s'yi, tepe tok/s'yi ve ortak seviyelerdeki TTFT p95 ile TPOT p95 değerlerini yan yana ve yüzde değişimle basar. SLO kapasitesi veya SLO'daki tok/s `-max-drop` yüzdesinden (varsayılan 10) fazla düşerse (yeni run'da hiç SLO içi seviye kalmaması dahil) çıkış kodu 3 olur; gecikme satırları bilgi içindir. Yük kipleri farklıysa ya da dosya okunamazsa çıkış kodu 2.

## Çok hedefli ölçüm

Bir config dosyası birden fazla hedef (model / endpoint) ölçebilir. Ortak ayarlar bir kez yazılır, her hedef kendi alanlarını üstüne koyar (örnek: `multi.example.json`):

```json
{
  "name": "Q1 kapasite",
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

- Aynı endpoint'i birkaç giriş uzunluğunda ölçmek için `targets` yerine `dataset.input_tokens_sweep` yazın; bkz. [Çok turlu sohbet ve giriş uzunluğu taraması](#çok-turlu-sohbet-ve-giriş-uzunluğu-taraması).
- Hedefte yazılabilen alanlar: `name`, `endpoint` (zorunlu), `model`, `models`, `slo`, `dataset`, `load`, `ignore_eos`, `extra_body`, `seed`. Başka alan hata verir. Böylece aynı modeli ör. düşünme açık/kapalı iki hedef olarak karşılaştırabilirsiniz (`"extra_body": {"chat_template_kwargs": {"enable_thinking": false}}`). Nesneler alan alan birleşir: yukarıdaki Qwen hedefinin `slo.tpot_ms` değeri ortak config'ten gelir. Diziler (`load.levels`) tümüyle değişir. Ortak `endpoint.headers` veya `verify_tls` her hedefe eklenir.
- En fazla 8 hedef (karşılaştırma raporunda 8 seri rengi var). Adı olmayan hedef `hedef-N` olur. Hedef adları tekrar edemez.
- `"parallel": false` (varsayılan): hedefler sırayla ölçülür. `"parallel": true`: hepsi aynı anda ölçülür; paylaşılan GPU'larda veya ortak bir gateway'de hedeflerin birbirine etkisini ve toplam kapasiteyi görmek için. Bu kipte istemcinin CPU'su ve ağı da paylaşılır; her run dosyasında bir uyarı olur.
- **Her hedefe aynı promptlar** (`"same_prompts": true`, varsayılan; yalnız ortak config'te). Karşılaştırma adil olsun diye tüm hedefler aynı prompt metinlerini alır: grubun tek bir seed'i (ortak `seed`, yoksa grup için çekilen) her promptun içeriğini belirler (sentetik kelimeler, ShareGPT/özel veri satır sırası, çok turlu oturum metinleri, görüntüler). Sentetik promptun kelime sayısı tek bir kalibrasyondan, ilk hedefinkinden gelir (aynı anda kipinde diğer hedefler birkaç saniye onu bekler); her modelin gerçek giriş token sayısı yine sunucunun `usage` bilgisinden gelir (`in_tokens_mean`) ve tokenizer'a göre değişir. Çıkış uzunlukları eskisi gibi `ignore_eos`/`max_tokens` ile aynıdır. Hedefe göre değişen tek şey nonce'tur (her kullanıcı mesajının başındaki birkaç rastgele kelime): hedefe özel bir kaynaktan gelir (grup seed'i + hedef sırası), böylece aynı sunucudaki iki hedef (ör. düşünme açık/kapalı aynı model) birbirinin promptlarından vLLM prefix cache isabeti almaz; nonce'tan sonraki metin ise aynıdır. Kendi `seed`'ini (ortak olandan farklı) yazan hedef kendi promptlarını alır. `"same_prompts": false` her hedefe ayrı seed verir (ortak `seed` yazılmadıysa). Her run dosyasında `group.same_prompts` ve `group.prompt_seed` vardır; karşılaştırma raporu "Tüm modellere aynı promptlar gönderildi (seed X)" der.
- `-o` bir klasördür (varsayılan `multi-<id>/`). İçine her hedef için `<hedef-adı>.json` (normal run dosyası; `group` alanında grup kimliği, kip ve hedef adları), her hedef için `<hedef-adı>.html` (o hedefin normal tek run raporu), `summary.json` (hedef başına durum, SLO içi kapasite, o seviyedeki tok/s, tepe tok/s, hata sayısı) ve `comparison.html` (karşılaştırma raporu) yazılır. `-html` bu kipte kullanılmaz.
- Eşzamanlı grubun raporu başlıkta "aynı anda koşuldu" der ve her yük seviyesinde hedeflerin toplam çıkış tok/s tablosunu gösterir (seviyeler eşleşiyorsa).
- Çıkış kodu: `0` yalnız tüm hedefler `done` ise, `1` en az bir hedef başarısız/durduruldu, `2` config geçersiz, `3` hedeflerden biri `-fail-under` eşiğinin altında ya da bir karşılaştırmanın üyesi `baseline`'a göre `max_drop`'tan fazla düştü (hepsi `done` iken). Ctrl+C tüm hedefleri durdurur; başlamamış hedefler `stopped` olarak kaydedilir.
- `ibench serve`: `POST /api/runs` aynı config'i kabul eder. Her hedef ayrı bir kayıtlı run olur (kimlik `<grup>-1`, `<grup>-2`, ...), sıradakiler geçmişte "sırada" görünür. Grup bitene kadar yeni test başlatılamaz; gruptaki herhangi bir testi durdurmak tüm grubu durdurur. `IBENCH_NAMESPACES` her hedef için kontrol edilir. Geçmişte grup adı ve "Grubu karşılaştır" bağlantısı görünür. Arayüzdeki form da grup başlatır (bir sonraki bölüm).

### Adlı karşılaştırmalar (`comparisons`)

Aynı config hem modelleri ölçüp hem de seçilen modeller arasında birkaç adlı karşılaştırma raporu üretebilir (örnek: `comparisons.example.json`):

```json
"comparisons": [
  { "name": "Llama ↔ Qwen", "targets": ["llama-8b", "qwen-7b"] },
  { "name": "Gecikme", "targets": ["llama-8b", "qwen-7b", "mistral-7b"], "metrics": ["ttft.p95", "tpot.p95"], "sections": ["summary", "charts", "table"] },
  { "name": "Llama: geçen ay ↔ bugün", "targets": ["llama-8b"], "files": ["results/llama-kasim.json"], "baseline": "results/llama-kasim.json", "max_drop": 10 }
]
```

- 1–16 karşılaştırma. `name` zorunlu, en fazla 100 karakter, tekrar edemez; raporun başlığıdır.
- `targets`: `targets[]` içindeki hedeflerin adları (birebir; adsız hedef `hedef-N`, giriş uzunluğu taramasında `giriş 8192`). `files`: eski run dosyaları (yalnız CLI; göreli yol config dosyasının klasörüne göredir). Toplam üye (targets + files) 2–8, tekrar edemez.
- `metrics`, `sections`, `plan`: `report.json` ile aynı alanlar ve aynı doğrulama.
- `baseline`: bir üye (hedef adı ya da bu karşılaştırmanın bir dosyası). Diğer her üye `ibench compare` gibi baseline ile karşılaştırılır; SLO kapasitesi veya SLO'daki tok/s `max_drop` yüzdesinden (varsayılan 10) fazla düşerse çıkış kodu 3 (yalnız başka hata yoksa; `-fail-under` ile aynı öncelik). `max_drop` yalnız `baseline` ile yazılır. Baseline ile üyelerin API türü ve yük kipi aynı olmalı. Baseline tamamlanmazsa (ör. giriş taramasında atlandıysa) kontrol yapılamaz ve bu da çıkış kodu 3 sayılır.
- Her şey ölçüm başlamadan doğrulanır: bilinmeyen hedef, tekrarlı üye, olmayan ya da run olmayan dosya, bilinmeyen metrik/bölüm, üye olmayan baseline, bilinmeyen alan → çıkış kodu 2 ve karşılaştırmayı adlandıran hata.
- Tüm hedefler bitince her karşılaştırma için `<çıktı>/compare-<ad>.html` yazılır (ad dosya adına uygun hale getirilir: `Llama: geçen ay ↔ bugün` → `compare-Llama-gecen-ay-bugun.html`). `done` olmayan hedef dışarıda bırakılır (not düşülür); 2'den az üye kalırsa karşılaştırma atlanır. Tüm hedeflerin `comparison.html`'i yine yazılır.
- `summary.json`: `comparisons: [{name, file, members, skipped, note, gate: {baseline, max_drop, failed, note}}]`. Komut sonunda üretilen karşılaştırma dosyalarının kısa listesi basılır.
- `ibench serve`: `POST /api/runs` `comparisons` kabul eder, ama `files` (dolayısıyla dosya baseline'ı) 400 ile reddedilir: sunucu kullanıcının verdiği dosya yolunu okumaz. Karşılaştırmalar gruptaki her run'da (`group.comparisons`) saklanır; geçmişte grup satırında her biri için "Karşılaştır: <ad>" bağlantısı çıkar (`GET /api/groups/{grup}/compare/{sıra}`, gruptaki `done` hedeflerden rapor). Baseline eşiği yalnız CLI'dadır; sunucu `baseline`/`max_drop`'u saklar ama kontrol etmez.

## Çok turlu sohbet ve giriş uzunluğu taraması

**Çok turlu sohbet** (`dataset.type: "multiturn"`, örnek: `multiturn.example.json`). Her işçi bütün oturumlar koşar: tur k, önceki turların tüm kullanıcı mesajlarını ve **gerçekten alınan** asistan yanıtlarını, ardından yeni kullanıcı mesajını gönderir. Böylece geçmiş uzadıkça TTFT'nin nasıl büyüdüğü ve vLLM prefix cache'in ne kadar yardım ettiği görülür.

```json
"dataset": { "type": "multiturn", "turns": 4, "think_time_ms": 2000, "input_tokens": 256, "output_tokens": 256 }
```

- `turns` (varsayılan 4, 1–50): oturum başına tur. `think_time_ms` (varsayılan 0): bir yanıt bitince sonraki tur gönderilmeden önceki kullanıcı beklemesi. `input_tokens` / `output_tokens` (± `input_std` / `output_std`) **tur başınadır**: her turun yeni kullanıcı mesajı ve yanıt uzunluğu. `shared_prefix_tokens` her oturumun başına ortak bir system mesajı koyar.
- Önbellek bozucu rastgele kelimeler (nonce) yalnız 1. turdadır: oturumlar birbirinin önekini kullanamaz, ama sonraki turlar oturumun kendi geçmişini önbellekten meşru olarak kullanabilir.
- Eşzamanlılık modunda seviye = eşzamanlı oturum; hız modunda seviye = saniyede başlayan oturum (sonraki turlar düşünme süresinden sonra gelir; `max_concurrency` açık istekleri sınırlar).
- **Her tur bir istek sayılır**: `requests`, `req_per_s`, goodput, TTFT/TPOT dağılımları ve `requests_per_stage` turları sayar (oturum sayısı = istek / tur, yukarı yuvarlanır). Başarısız bir tur oturumunu bitirir (sonraki turun geçmişi eksik olurdu).
- `stages[].by_turn[]`: tur başına `turn`, `requests`, `ok`, `ttft` (p50/p95/...), `in_tokens_mean`. Rapor "Tur bazında TTFT" grafiğini (her yük seviyesi bir çizgi) ve "Tur bazında sonuçlar" tablosunu gösterir; tabloda aşamanın önek önbelleği isabeti (`stages[].server.prefix_hit_pct`, vLLM /metrics varsa) da vardır.
- `max_model_len` uyarısı son tura göre hesaplanır: `shared_prefix_tokens + turns × (input_tokens + output_tokens)`.
- ShareGPT alt kümesinde çok turlu konuşma yok; çok turlu mod sentetik metin kullanır.

**Giriş uzunluğu taraması** (`dataset.input_tokens_sweep`, yalnız sentetik). Aynı endpoint ve yükle her giriş uzunluğu için bir run koşar; KV cache'in tükendiği uzunluk (SLO kapasitesinin birden düştüğü yer) görünür.

```json
"dataset": { "input_tokens_sweep": [2048, 8192, 32768], "output_tokens": 256 }
```

- Config çok hedefli bir run'a açılır: her uzunluk bir hedef (`name` "giriş 8192", `dataset.input_tokens` değiştirilmiş ortak config), küçükten büyüğe sırayla ölçülür. Çıktılar çok hedefli run ile aynıdır: `-o` klasöründe `<hedef>.json`, `summary.json` (`sweep: "input_tokens"`, hedef başına `input_tokens`) ve `comparison.html`. Run dosyalarında `group.sweep: "input_tokens"` vardır.
- Karşılaştırma raporu "Giriş uzunluğu ↔ SLO kapasitesi / tok/s / TTFT p95" grafiğini ekler (x ekseni giriş uzunluğu).
- Giriş + çıkış `resolved.max_model_len`'e sığmayan uzunluk istek göndermeden **atlanır** (durum `skipped`, uyarı: `Giriş uzunluğu ... atlandı`); diğer uzunluklar koşar, çıkış kodu buna göre değişmez. Hepsi atlanırsa çıkış kodu `1`.
- En fazla 8 uzunluk, tekrar edemez. `targets` ile birlikte kullanılamaz. Arayüzde: veri seti "Sentetik" iken "Giriş uzunluğu taraması" alanı (virgülle).

## Web arayüzü: grup, geçmiş, özel rapor, içe aktarma

- **Grup başlatma.** Formda "Hedef ekle" ile hedef satırları eklenir (ad, tür, URL veya kaynak adı/namespace/port, API anahtarı, header'lar, model; en fazla 8 hedef). Formdaki endpoint 1. hedef olur ("Hedef 1 adı" alanı çıkar). Veri seti, yük, SLO ve etiketler ortaktır; "Test adı" grup adı olur. "Aynı anda" işaretliyse hedefler birlikte koşar. Form `targets`/`parallel` içeren config'i `POST /api/runs`'a yollar; API anahtarı ortak (üst) seviyeye yazılmaz, her hedefin kendi `endpoint`'indedir. "Aktif test" paneli grubu izler: hedef düğmeleri durumlarıyla görünür, çalışan hedef bitince panel sıradaki hedefe kendiliğinden geçer (bir hedefe veya geçmişteki bir teste tıklayınca takip durur). "Grubu durdur" tüm grubu durdurur.
- **Geçmiş satırı işlemleri.** "Aynı ayarla tekrar çalıştır": kayıtlı config'i yeniden yollar. API anahtarı ve header değerleri kaydedilmediği için küçük bir pencere bunları sorar (header adları hazır gelir, değeri yazın ya da satırı silin). "Forma kopyala": formu run'ın config'iyle doldurur (anahtar ve header değerleri boş kalır). "Rapor indir" (HTML) ve "JSON indir" (run dosyası) bağlantıları dosya olarak iner.
- **Arama ve sayfalama.** Arama kutusu ad, model, etiket (`anahtar=değer`), sahip, id ve grup adında arar. Liste sayfa başına 50 satırdır. Sunucu liste öğelerini dosya adı + değişiklik zamanı + boyuta göre bellekte tutar; 10 sn'lik yenilemede bütün run dosyaları yeniden okunmaz. Çalışan run bellekten okunur.
- **Özel rapor.** Geçmişte 1–8 test seçip "Özel rapor…" düğmesine basın: başlık, her test için rapordaki etiket ve metrik kataloğundan metrikler seçilir (hiç metrik seçilmezse varsayılan rapor). Rapor yeni sekmede açılır. `ibench report -f report.json` ile aynı doğrulama çalışır.
- **Run içe aktarma.** "Run içe aktar" CLI veya Job çıktısı bir run JSON'unu yükler (en fazla 20 MB). Dosya `Run` tipiyle okunur: `config` ve `stages` olmalı, sayısal alanda metin olamaz, `status` `done`/`failed`/`stopped`/`running`/`queued` olmalı. Dosya yeni bir id alır, sahibi yükleyen olur, `api_key` ve header değerleri silinir, grup bağlantısı kaldırılır. `running`/`queued` olan dosya `stopped` kaydedilir (uyarıyla).

Yeni API yolları (hepsi `IBENCH_TOKEN` ve aynı-site korumasının arkasındadır):

| Yol | Ne yapar |
|---|---|
| `GET /api/runs?q=&group=&limit=&offset=` | Liste. Her zaman JSON dizi; `X-Total-Count` sayfalamadan önceki eşleşme sayısıdır. `limit` yoksa hepsi gelir. |
| `GET /api/metrics` | Özel raporun metrik kataloğu (`ibench report -metrics` ile aynı adlar: `key`, `label`, `unit`, `digits`). |
| `POST /api/report` | `report.json` biçimi, dosya adı yerine run id'si: `{"title": "...", "runs": ["id", {"id": "...", "name": "etiket"}], "metrics": ["ttft.p95"]}`. Cevap rapor HTML'idir. Bilinmeyen/tekrarlı metrik, 0 veya 8'den çok run: 400. Bilinmeyen run: 404. |
| `GET /api/groups/{grup}/compare/{sıra}` | Grubun `comparisons` listesindeki karşılaştırmanın raporu (gruptaki `done` hedeflerden). En az 2 tamamlanmış hedef yoksa 409, bilinmeyen grup/sıra: 404. |
| `POST /api/runs/import` | Run JSON yükler (multipart `file` ya da ham gövde). Cevap `{"id": "..."}`. Geçersiz dosya: 400. |
| `GET /api/runs/{id}/download` | Run JSON'u dosya olarak (`Content-Disposition: attachment`). |
| `GET /api/runs/{id}/report?download=1` | Raporu HTML dosyası olarak indirir. |

## Sunucu parametre sweep'i

`ibench sweep` "bu GPU'ya hangi sunucu bayrakları uyar?" sorusunu cevaplar. Verdiğin her bayrak varyantı için vLLM konteynerini podman veya docker ile başlatır, `/v1/models` cevap verene kadar bekler, normal benchmark'ı koşar, konteyneri siler (böylece GPU sıradaki varyant için boşalır) ve sonunda her şeyi tek klasöre yazar:

- `<variant>.json`: biten her varyantın normal run dosyası
- `comparison.html`: tüm koşular yan yana (`ibench report` ile aynı karşılaştırma raporu)
- `summary.json`: varyant başına durum, başlangıç süresi, KV cache boyutu (sunucu logundan), SLO içi en yüksek seviye ve o seviyedeki throughput. `best`, SLO içinde en yüksek yükü taşıyan varyanttır; eşitlikte throughput belirler.

```bash
cp sweep.example.json sweep.json     # server.model_path'i ayarla (modelin host'taki klasörü)
./ibench sweep -f sweep.json -o results/sweep1
```

Örnek config için yukarıdaki İngilizce bölümdeki JSON'a ya da `sweep.example.json` dosyasına bak.

- `matrix` bayrak değerlerinin kartezyen çarpımını üretir (varyant adları `max-num-seqs=64` gibi olur); `variants` elle adlandırılmış varyantlar içindir. İkisi birlikte kullanılabilir. Toplamda en fazla 8 varyant (karşılaştırma raporunda 8 seri rengi var).
- Varyant argümanları `base_args`'tan sonra gelir; iki yerde de geçen bayrak varyantın değerini alır.
- `bench` normal bir `ibench` config'idir. Endpoint ve model otomatik doldurulur. İlk konteynerden önce doğrulanır.
- Model klasörü `/model` altına salt-okunur bağlanır. `runtime` `podman` (`--device nvidia.com/gpu=<gpus>`) ya da `docker` (`--gpus <gpus>`); ek `run` bayrakları `extra_run_args`'a yazılır.
- Başlamayan varyant (bellek yetmedi, port dolu, zaman aşımı) konteyner log sonuyla kaydedilir ve sweep devam eder. Ctrl+C sweep'i durdurur ve konteyneri siler.
- GPU'yu ya da portu tutan çalışan sunucuyu önce durdur. Sweep her başlangıçtan önce aynı `name`'li artık konteyneri siler.
- `ibench` GPU'nun bulunduğu makinede çalışmalı; böylece raporda yerel GPU telemetrisi de çalışır.
- `matrix` içindeki JSON boolean bir anahtardır: `{"--enable-prefix-caching": [true, false]}` → `--enable-prefix-caching` ve bayraksız bir varyant (bayrak `base_args`'tan da çıkarılır). vLLM bazı anahtarları varsayılan olarak açar (V1'de prefix caching); `server` içinde `"negate_false": true` ile `false`, `--no-enable-prefix-caching` olur. Elle yazılan varyant `"unset": ["--bayrak"]` ile `base_args`'tan bayrak çıkarabilir.
- Varyanttaki bayrak `base_args`'taki aynı bayrağın yerine geçer (`--bayrak=değer`, `--no-bayrak` ya da `_` ile yazılmışsa da).
- Çıkış kodu: `0` yalnız tüm varyantlar `done` ise; `1` bir varyant başarısız olduysa ya da durdurulduysa (OpenShift'te özgün argümanlar geri yüklenemediyse de); `2` geçersiz config.

### OpenShift runtime

`"runtime": "openshift"` ile sweep konteyner başlatmaz. Var olan bir InferenceService ya da Deployment'taki vLLM konteynerinin argümanlarını her varyant için yamalar, rollout'u bekler, `bench` içindeki endpoint'i ölçer ve sonunda özgün argümanları geri koyar (başarısız varyant, zaman aşımı ya da Ctrl+C sonrasında da).

```json
{
  "server": { "runtime": "openshift", "kind": "InferenceService", "name": "qwen", "namespace": "models",
              "ready_timeout_s": 900 },
  "matrix": { "--max-num-seqs": [64, 128], "--enable-prefix-caching": [true, false] },
  "bench": { "endpoint": { "type": "service", "name": "qwen-predictor", "namespace": "models", "port": 80 },
             "load": { "levels": [1, 16, 64] } }
}
```

- `kind`: `InferenceService` ya da `Deployment`. `container`: vLLM konteyneri. Varsayılan: InferenceService için `spec.predictor.model.args` (olağan ServingRuntime kurulumu) ya da `spec.predictor.containers` içindeki `kserve-container`; Deployment için tek konteyner (birden çoksa adını yaz).
- Argümanlar ServiceAccount token'ıyla Kubernetes API üzerinden JSON patch ile değişir (yalnız pod içinde). Patch önce konteyner adını doğrular, böylece başka bir konteyneri asla değiştirmez. `base_args` ve varyant argümanları kurulu argümanlardaki aynı bayrakların yerine geçer; diğer bayraklar kalır.
- Hazır olma: Deployment'ta yeni generation gözlenmiş, tüm replikalar güncel ve erişilebilir olmalı (`ProgressDeadlineExceeded` olursa hemen başarısız). InferenceService'te yeni generation'ın `Ready` koşulu `True` olmalı. Bekleme `ready_timeout_s` ile sınırlı.
- `bench.endpoint` zorunlu; `server.model_name` isteğe bağlı (varsayılan `bench.model` ya da `/v1/models`'taki ilk model). `IBENCH_API_KEY` ve header'lardaki `${VAR}`, `ibench run`'daki gibi çalışır.
- Özgün argümanlar başta log'a yazılır. Süreç sona gelmeden öldürülürse (SIGKILL, node kaybı) onları elle geri koy.
- Yetki: o tek kaynakta get + patch. Varsayılan RBAC'ta YOK; admin [`openshift/rbac-sweep.yaml`](openshift/rbac-sweep.yaml) dosyasını model namespace'inde uygular (tek kaynak için `resourceNames`) ve iş bitince siler. Sweep'i `inference-bench` namespace'inde o ServiceAccount ile bir Job olarak çalıştır.
- Her varyant modeli yeniden başlatır: canlı bir modelde kesinti süresini planla.

## Endpoint tipleri

Arayüzdeki form ve config'teki `endpoint.type` aynı tipleri kullanır.

| type | alanlar | çözümlenen adres |
|---|---|---|
| `litellm` | url, model (zorunlu), api_key | LiteLLM proxy base URL'i. Sunucu metrikleri yalnızca `metrics_url` verilirse gelir. |
| `service` | name, namespace, port, scheme | `http(s)://name.namespace.svc.cluster.local:port` |
| `route` | name, namespace | Host, Kubernetes API'den Route'tan okunur (TLS varsa https). |
| `pod` | name, namespace, port, scheme (veya ham IP url) | Pod IP'si Kubernetes API'den okunur. |
| `url` | url | OpenAI uyumlu herhangi bir base URL. |

- `api_key` Bearer olarak gönderilir (LiteLLM key'i veya OpenShift AI token'ı). Diske yazılmaz.
- Self-signed Route'lar için `verify_tls` kapatılabilir.
- `headers` ile endpoint'e giden her isteğe (`/v1/models`, `/metrics`, chat completions) ek HTTP header'ı eklenir. Ayrıntı: [Özel header'lar](#özel-headerlar).
- "Bağlantıyı test et" butonu modelleri, `max_model_len` değerini ve `/metrics`'in erişilebilir olup olmadığını gösterir.

### Özel header'lar

API gateway, tenant ayrımı, özel auth header'ı (`X-Api-Key`, `api-key` gibi) veya Host tabanlı ingress yönlendirmesi gereken endpoint'ler için config'te `endpoint.headers` kullanın:

```json
"endpoint": {
  "type": "url",
  "url": "https://gateway.example.com",
  "headers": {
    "X-Tenant-Id": "ekip-a",
    "X-Api-Key": "${GATEWAY_KEY}",
    "Host": "llm.internal.example.com"
  }
}
```

- Header'lar endpoint'e giden her isteğe eklenir: `/v1/models`, `/metrics`, ısınma ve ölçüm istekleri. Prometheus/thanos isteklerine eklenmez.
- `${DEGISKEN}` biçimi `ibench run` sırasında ortam değişkeninden okunur; gizli değerleri dosyaya yazmayın: `GATEWAY_KEY=... ./bin/ibench run -f config.json`. Değişken tanımlı değilse çalışma başlamaz (çıkış kodu 2). Web arayüzü bu açılımı yapmaz.
- `headers` içindeki bir header, `api_key`'den üretilen `Authorization` header'ını ezer. `Host` isteğin host adını değiştirir (TLS SNI ve bağlantı adresi `url`'den gelir).
- `Content-Type`, `Content-Length`, `Transfer-Encoding`, `Connection` gibi header'lar ayarlanamaz. En fazla 50 header.
- Değerler run dosyasına yazılmaz; run dosyası ve raporda yalnızca header adları görünür (değerler `***`).
- Web arayüzünde: "Ek HTTP header'ları" kutusuna her satıra bir `Ad: değer`. Bu kutu tarayıcıda saklanmaz.

## Yük ve prompt ayarları

**Yük**

- Eşzamanlılık taraması (closed loop): örneğin `1,2,4,…,64`.
- İstek hızı taraması: Poisson veya gamma varışlar (`burstiness` ile), isteğe bağlı `max_concurrency` üst sınırı.
- Warmup istekleri vardır. Her aşamadan önce istemci, eşzamanlı istek sayısı kadar bağlantıyı önceden açar; böylece TCP/TLS kurulumu TTFT'ye karışmaz.
- Eşzamanlılık modunda her seviye için: işçiler aynı anda değil, bir istek süresine (önceki seviyenin E2E p50'si, ilk seviyede kalibrasyon tahmini) yayılarak başlar; her işçinin ilk isteği seviye ısınmasıdır ve istatistiklere girmez (`stages[].warmup_requests`). Ölçülen istek sayısı `max(requests_per_stage, 4 × seviye)`.
- Her çalıştırma yeni bir rastgele tohumla (seed) başlar; değeri `resolved.seed`'e yazılır. Aynı istemleri tekrar göndermek için config'e `"seed": <değer>` yaz. Her yük seviyesinin istemleri seed'den ve seviyeden türetilir; bir seviye, öncesinde ne koşmuş olursa olsun aynı istemleri alır (çok hedefli grupta: aynı seviyedeki tüm hedefler). Her isteğin kullanıcı mesajı rastgele birkaç kelimeyle (nonce) başlar, böylece vLLM prefix cache önceki çalıştırma, seviye veya başka bir hedefin istemlerini yeniden kullanamaz. `shared_prefix_tokens` öneki bilerek ortaktır ve nonce'tan önce gelir. ShareGPT ve özel veri setleri bir seviye içinde tekrarsız (karıştırılmış sırayla) kullanılır; satırlar bitince yeniden karıştırılır.
- İstek başına timeout ayarlanabilir.
- **Otomatik kapasite araması** (`load.search`, `levels` yerine; ikisi birlikte doğrulama hatası verir): `"search": {"min": 1, "max": 256, "max_steps": 8, "confirm": true}` SLO'yu karşılayan en yüksek seviyeyi bulur. `min`'den başlar, SLO bozulana ya da `max`'a varana kadar seviyeyi ikiye katlar; sonra son iyi ile ilk kötü seviye arasını ikiye böler (eşzamanlılık modunda tam sayı, hız modunda 2 anlamlı basamak), aralık %10'a inene ya da `max_steps` aşama koşana kadar. "SLO içinde" kuralı raporun SLO kapasitesiyle aynıdır: p95 TTFT ≤ `slo.ttft_ms`, p95 TPOT ≤ `slo.tpot_ms`, hata ≤ %1. `confirm: true` bulunan seviyeyi 2× istekle bir kez daha ölçer; geçemezse sonuç bir alttaki geçen seviyeye iner. Her deneme normal bir aşamadır (`stages[]` çalışma sırasını korur; grafikler seviyeye göre sıralar). Run dosyasına `search: {found_level, probes: [{level, pass, confirm}], confirmed}` yazılır; CLI ve rapor yorumları bunu gösterir. Çok hedefli config'de her hedef kendi başına arar; hedefteki `search` ortak `levels`'ı (ve tersi) geçersiz kılar. Örnek: `search.example.json`.
- `load.min_duration_s` (varsayılan 0): aşama, `requests_per_stage` bittikten sonra da en az bu kadar saniye istek göndermeye devam eder. 15–30 sn'de bir toplanan Prometheus/DCGM ile her aşamada GPU örneği olsun diye ~60 verin.

**Prompt kaynağı**

- Synthetic: hedef girdi/çıktı token sayısı ± std. İsteğe bağlı ortak system-prompt öneki ile prefix caching test edilir. Uzunluklar sunucunun `usage` token sayılarına göre kalibre edilir, tokenizer indirmek gerekmez.
- ShareGPT: 3000 konuşmalık alt küme binary'nin içinde (vLLM bench'in kullandığı dataset).
- Custom JSONL yükleme: satır başına `{"prompt": "...", "max_tokens": 256}` veya `{"messages": [...]}`.
- Çok turlu sohbet (`multiturn`): sentetik metinle oturumlar, tur k tüm geçmişi gönderir. Bkz. [Çok turlu sohbet ve giriş uzunluğu taraması](#çok-turlu-sohbet-ve-giriş-uzunluğu-taraması).

`ignore_eos` + `min_tokens` çıktı uzunluğunu sabitler. Endpoint bunları reddederse uyarı verilip otomatik kapatılır.

**İstek yükü (örnekleme, LoRA karışımı, tool calling, görüntü)**

```json
{
  "extra_body": {"chat_template_kwargs": {"enable_thinking": false}, "temperature": 0, "top_p": 0.9, "seed": 1},
  "models": [{"name": "base", "weight": 3}, {"name": "sql-lora", "weight": 1}],
  "tools": [ ...OpenAI tools dizisi, bkz. tools.example.json... ], "tool_choice": "auto",
  "dataset": {"images": {"count": 1, "width": 512, "height": 512}}
}
```

- `extra_body` (nesne, ≤ 16 KB) her chat isteğine, kalibrasyon istekleri dahil, eklenir: Qwen3 düşünme kontrolü, örnekleme parametreleri, vLLM'in ek alanları. `model`, `messages`, `stream`, `stream_options`, `max_tokens`, `min_tokens`, `ignore_eos`, `n`, `best_of`, `max_completion_tokens` alanlarını ibench yönetir; bunlar doğrulama hatası verir. `extra_body` run dosyasına yazılır ve raporda görünür, bu yüzden `api_key`, `token`, `secret`, `password`, `authorization` adlı anahtarlar reddedilir: gizli bilgi için `endpoint.api_key` veya `endpoint.headers` kullanın. Rapor "Test ayarları" altında gösterir. Arayüzde: Gelişmiş → extra_body.
- `models`, `model` yerine kullanılır (ikisi birlikte hata): her istek ağırlığa göre (yok/0 = 1) bir model seçer; seçici run seed'i ile tohumlanır. Başlangıçta `/v1/models` listesinde olmayan her ad için uyarı verilir (vLLM yüklü LoRA adaptörlerini orada listeler; `--enable-lora` / `--lora-modules`). Her aşamada `by_model[]`: `model`, `requests`, `ok`, `errors`, `ttft`, `tpot`; raporda model başına küçük bir tablo. Çok hedefli config'te hedef `models` yazabilir; hedefin `model` ya da `models` alanı ortak olanın yerine geçer. Arayüzde: Gelişmiş → Model / LoRA karışımı (`ad=ağırlık` satırları).
- `tools` (JSON dizisi, ≤ 64 KB) ve `tool_choice` her isteğe eklenir. `stages[].tool_call_pct`, yanıtında `tool_calls` akan başarılı isteklerin oranıdır. Tool-call parçaları cevap token'ı sayılır; TTFT ilk içerik *ya da* tool-call token'ına kadardır. Hazır örnek: `tools.example.json`.
- `dataset.images` (`count` 1–8, `width`/`height` 16–2048 piksel, varsayılan 512; istek başına toplam en fazla 4 194 304 piksel, ör. 4 × 1024² ya da 1 × 2048²) her kullanıcı mesajını içerik parçalarına çevirir: metin, ardından `count` adet üretilmiş PNG data URL (run seed'inden rastgele renkli bloklar, her istekte farklı). Kalibrasyon (token/kelime) yalnız metindir; görüntülü isteklerde giriş token sayıları yalnız sunucunun `usage` bilgisinden gelir, `input_tokens` yalnız metin kısmını belirler.
- `ibench mock -lora sql-lora` ek model adları listeler; mock `tools` varken `tool_calls` döndürür ve görüntü parçalarını kabul eder.

## Embedding ve rerank ölçümü

RAG için embedding ve reranker modelleri de vLLM'de sunulur. `"api": "embeddings"` ya da `"api": "rerank"` yazarsanız `ibench` sohbet yerine bu uçları ölçer (varsayılan `"api": "chat"`). Örnek config: `embeddings.example.json`. `api` değerini kendiniz yazarsınız, otomatik algılanmaz.

| `api` | İstek | İstek başına öğe | Ayar |
|---|---|---|---|
| `embeddings` | `POST /v1/embeddings` `{model, input: [metinler]}` | `dataset.batch_size` metin (varsayılan 1) | Her metin `dataset.input_tokens` uzunluğunda |
| `rerank` | `POST /v1/rerank` `{model, query, documents: [...]}` | `dataset.documents` doküman (varsayılan 16) | Her doküman `dataset.input_tokens` uzunluğunda; sorgu kısa (en çok 32 token) |

- Yanıt akışsızdır: yalnızca uçtan uca süre (E2E) ölçülür. TTFT, TPOT ve ITL yoktur (run dosyasında `null`). Throughput: istek/s, **öğe/s** (`stages[].items_per_s`, metin ya da doküman) ve giriş token/s (`usage.prompt_tokens`; rerank'te `usage.total_tokens`, yoksa boş).
- **SLO** `slo.e2e_ms` (varsayılan 1000): p95 E2E bu değerin altında ve hata en çok %1 ise seviye SLO içindedir. `slo.ttft_ms` / `slo.tpot_ms` bu türlerde kullanılmaz. Rapor, `ibench compare`, `-fail-under`, kapasite planı ve `load.search` aynı kuralı kullanır.
- Yanıt doğrulanır: `data[].embedding` boş olmayan sayı dizileri ve sayısı `batch_size`'a eşit olmalı; rerank'te `results[]` sayısı `documents`'a eşit, `index` değerleri geçerli ve tekrarsız olmalı. Uyuşmazlık hatalı istek sayılır.
- Her metin/doküman rastgele kelimelerle başlar (nonce), böylece prefix cache işi atlayamaz. `dataset.type` yalnızca `synthetic` olabilir. `ignore_eos`, `output_tokens` ve `shared_prefix_tokens` bu türlerde etkisizdir.
- Kalibrasyon: sohbet kalibrasyonu (`max_tokens`, `ignore_eos`) atlanır. İki küçük embedding/rerank isteğinin `usage` değerinden token/kelime oranı bulunur; usage yoksa 1.3 varsayılır ve uyarı verilir.
- Rapor: KPI'lar (SLO içi kapasite, SLO'da öğe/s, tepe öğe/s, tek kullanıcı E2E p50), öğe/s, E2E p50/p95/p99 (SLO çizgisiyle), goodput ve E2E dağılımı grafikleri, seviye tablosu. TTFT/TPOT/ITL grafikleri yoktur. CLI tablosunda `öğe/s` ve `E2E` sütunları vardır.
- `ibench compare` iki run'ın `api` türü farklıysa ya da run'lardan yalnız biri 0.4.1 öncesi sürümle ölçüldüyse (öğe/s eskisinde düşük) karşılaştırmaz (çıkış kodu 2); `baseline` için de aynısı geçerlidir. Özel raporda `items_per_s` metriği kullanılabilir.
- Web arayüzünde "API türü" seçimi (Sohbet / Embedding / Rerank) batch/doküman sayısını ve E2E SLO alanını açar.
- `ibench mock` bu uçları da sunar: gecikme batch boyutu ve yükle artar.

## Metrikler ve ölçüm yöntemi

**İstemci tarafı (seviye başına)**

- TTFT, TTFO (reasoning modellerde ilk reasoning-dışı token), TPOT, ITL (chunk aralıklarının birleşik dağılımı), E2E: ortalama / p50 / p90 / p95 / p99.
- Output, input ve toplam tok/s; steady-state output tok/s (ilk token akmaya başladıktan son ölçülen isteğin gönderilmesine kadar olan pencere; ramp-up ve kuyruk hariç); requests/s. Pencereye taşan ısınma istekleri istek/s'ye, giriş ve çıkış tok/s'ye pencerenin içinde kalan paylarıyla sayılır (sunucu o sırada onlarla da uğraşır). Bu yüzden bir satırda istek/s × ortalama token ≈ tok/s (normalde ~%1 fark; TTFT yanıt süresinin büyük kısmını kaplıyorsa tok/s %10 kadar yüksek çıkar, çünkü istek süresine eşit yayılır, token'ları ise ilk token'dan sonra sayılır) ve kararlı yükte eşzamanlılık / E2E ≈ istek/s olur. Embedding/rerank'te öğe/s de aynı kuralla hesaplanır.
- Rapor, CLI tablosu, CSV, `summary.json` ve kapasite planındaki throughput hep aşama ortalamasıdır (`out_tok_per_s`). Kararlı bölümün değeri (`steady_out_tok_per_s`) grafikte ayrı bir çizgi, seviye tablosunda ayrı bir sütundur.
- 0.4.1 öncesi sürümler ısınma isteklerini istek/s, giriş tok/s, goodput istek/s ve öğe/s'ye saymıyordu; yüksek eşzamanlılıkta bu değerler %20'ye kadar düşüktür. O run'ları yeni run'larla bu metriklerde karşılaştırma. TTFT ve çıkış tok/s etkilenmez; TPOT ve E2E yalnız `ignore_eos` kapalıyken biraz düşüktür (kısa yanıtlarda daha çok). Rapor böyle bir run'ı uyarıyla gösterir.
- Goodput: hem TTFT hem TPOT SLO'sunu karşılayan isteklerin yüzdesi.
- İstek hızı modunda istemci tarafı kuyruk süresi (`client_queue`, max_concurrency yuvası beklenirken geçen süre). Coordinated omission olmasın diye TTFT, TTFO ve E2E bu modda planlanan varış anından sayılır; bu bekleme onlara dahildir. SLO, goodput ve öneri kullanıcının gördüğünü kullanır.
- Akış `[DONE]` ya da bir `finish_reason` gelmeden kapanırsa istek hatadır ("akış yarıda kesildi"). `ignore_eos` açıkken sunucu `usage`'da `max_tokens`'tan az token bildirirse istek de hatadır ("ignore_eos uygulanmadı"). Kalibrasyon isteği bu yüzden başarısız olursa `ignore_eos` kapatılır ve uyarı verilir.

**Sunucu tarafı (vLLM `/metrics`)**

Her saniye scrape edilir, aşama sınırlarında counter farkları ayrıca tam olarak hesaplanır: queue / prefill / decode süresi, KV cache kullanımı, running/waiting istek sayısı, prefix cache hit oranı, preemption sayısı (sunucu bu metriği vermiyorsa `null`). Bir seviyede `vllm:e2e_request_latency_seconds_count` farkı gönderilen istek sayısından %10'dan (en az 2 istek) fazla saparsa metrikler büyük olasılıkla birden çok pod'dan ya da başka trafikten geliyordur: uyarı verilir ve o seviyenin sunucu kırılımı atlanır.

**GPU (DCGM exporter, OpenShift monitoring üzerinden)**

thanos-querier'a ServiceAccount token'ı ile gidilir: utilization, bellek, güç, token/joule, GPU başına tok/s. DCGM örnekleri Prometheus'a gecikmeli ulaştığı için tüm seviyelerin GPU değerleri son seviyeden 45 sn sonra sorgulanır. `gpu_selector` boşsa ve 8'den fazla GPU serisi varsa sorgu kümenin tüm GPU'larını kapsar: uyarı verilir ve GPU başına tok/s hesaplanmaz.

**GPU (yerel, `nvidia-smi`)**

Prometheus/DCGM yoksa (tek makine, docker/podman, WSL, dizüstü) `ibench`, çalıştığı makinede saniyede bir `nvidia-smi` örnekler ve aynı değerleri üretir: GPU'lar üzerinden ortalama utilization, toplam bellek ve güç. Varsayılan açıktır (`"local_gpu": true` ya da arayüzdeki onay kutusu) ve yalnızca Prometheus etkin değilse kullanılır. `nvidia-smi` `PATH`'te olmalı ve `ibench` GPU'nun bulunduğu makinede çalışmalı (başka makinedeki endpoint ölçülmez). Bellek, GPU'da kullanılan toplamdır; diğer süreçler de dahildir. Utilization "bir kernel çalışıyordu" demektir, doygunluk göstermez.

**Ağ ve istemci sağlığı**

- Yük başlamadan önce `ibench`, endpoint'e 10 küçük `GET /v1/models` isteğiyle sıcak bir bağlantı üzerinden RTT ölçer (`resolved.network`: `rtt_ms_min`, `rtt_ms_p50`, `rtt_ms_p95`) ve yeni bir bağlantının TCP + TLS kurulma süresini (`connect_ms`, 3 ölçümün medyanı) bulur. Bant genişliği ölçümü değildir. `HTTPS_PROXY` tanımlıysa bağlantı süresi proxy'ye kadar olan süredir.
- İstemci saniyede bir kendini örnekler (`timeseries[].cpu_pct`, `rx_bps`, `tx_bps`, `lag_ms`):
  - `cpu_pct`: `ibench` sürecinin CPU süresi (`getrusage(RUSAGE_SELF)` farkı / geçen süre), kullanılabilir çekirdeklerin yüzdesi olarak (`NumCPU` ile `GOMAXPROCS`'un küçüğü; Go 1.25+ ile CPU sınırı olan bir konteynerde sınır `GOMAXPROCS`'tur).
  - `rx_bps`, `tx_bps`: saniyede alınan ve gönderilen tel **bit**'i, TLS yükü dahil. Yük istemcisinin soketlerindeki baytlar sayılır (sarmalanmış `net.Conn`; soket okuma/yazma başına bir atomik toplama). `/metrics` scrape'i aynı istemciyle yapıldığı için o da sayılır.
  - `lag_ms`: o saniyedeki 100 ms'lik bir zamanlayıcının en kötü gecikmesi. Doygun bir istemci zamanlayıcılarını geç uyandırır.
- `stages[].client` aşamanın maksimumlarını verir: `cpu_pct_max`, `rx_mbps_max`, `tx_mbps_max` (saniyede megabit) ve `lag_ms_p99`. Bir aşamada ortalama istemci CPU'su %85 ve üstündeyse ya da `lag_ms_p99` 50 ms'yi aşarsa seviye adıyla uyarı eklenir: "istemci doyuma ulaştı, sonuçlar istemci sınırlı olabilir". Bir saniyeden kısa aşamada istemci örneği olmayabilir (`client` `null`).
- `stages[].network_ms`: TTFT'nin vLLM dışında (ağ, Route/gateway, proxy) geçen kısmı = istemci TTFT ortalaması − sunucu TTFT ortalaması (`server.ttft_ms`, `/metrics`'ten), en az 0. İstemci ortalaması gerçek gönderim anından sayılır; yani istek hızı modunda `client_queue` beklemesi ağ sayılmaz. Sunucu TTFT'si yoksa `null`. Sunucu ortalamasına ısınma istekleri de girer, istemci ortalamasına girmez.

**Kaynak ve etiketler**

- `config.labels`: serbest etiketler, örneğin `{"gpu": "H100", "node_arch": "arm64", "quant": "fp8", "tp": "2"}`. En fazla 20 anahtar; anahtar `[a-z0-9_.-]` ile 1-40 karakter; değer en fazla 120 karakter. Etiketler raporda (config bloğu ve karşılaştırma tablosu) ve arayüzdeki geçmişte görünür. Arayüz formunda `anahtar=değer` yazılan bir metin kutusu vardır.
- `resolved.ibench_version`, `resolved.client` (`os`, `arch`, `cpus`, `hostname`), `resolved.server_version` (vLLM `GET /version`, yanıt verirse) ve `resolved.cache_config` (`vllm:cache_config_info` etiketleri: `block_size`, `num_gpu_blocks`, `gpu_memory_utilization` gibi; varsa).

**Zamanlama**

- Monotonic clock kullanılır.
- TTFT = isteğin gönderilmesi (istek hızı modunda planlanan varış anı) → ilk boş olmayan content/reasoning chunk'ı. Yalnızca role içeren ve usage chunk'ları sayılmaz.
- E2E son content chunk'ında biter; model yanıtı kendisi bitirdiyse `finish_reason` chunk'ında. Yanıtı bitiren token'ın metni yoktur ama `usage` onu sayar, süresi alınmazsa TPOT düşük çıkar.
- Token sayıları sunucunun `usage` alanından alınır.

**Ölçüm kalitesi uyarıları**

Sayılar doğru olsa da koşullar okuyanı yanıltacaksa run dosyasına ve rapora uyarı yazılır:

- **Prefix cache:** ortak önek istenmediği halde istemler vLLM prefix cache'inden geliyor. Prefill atlandığı için TTFT olduğundan düşüktür. En sık nedeni aynı `seed` ile tekrar ölçmektir: `seed`'i kaldır ya da vLLM'i yeniden başlat.
- **Kısa istek/s aşaması:** istekler bir isteğin süresinin 3 katından kısa bir süre boyunca gönderildi. Aşırı yüklü bir sunucu bile bu sürede SLO içinde görünebilir: `load.min_duration_s` ver.
- **Kapasitenin altında SLO dışı seviye:** önerilen seviyeden daha düşük bir seviye SLO'yu karşılamadı; ölçüm gürültülü olabilir.
- **Başarısız ısınma istekleri:** hata sayısına girmedikleri için ayrıca yazılır.

## Rapor

Tek HTML dosyası; plotly gömülü olduğu için air-gapped ortamda da açılır. Açık/koyu tema düğmesi vardır. En fazla 8 çalıştırma yan yana karşılaştırılabilir.

- KPI kutuları: SLO içindeki en yüksek yük seviyesi (önerilen kapasite), o noktadaki throughput, tepe throughput, tek kullanıcı TTFT'si, kullanıcı başına tok/s, hata oranı, GPU.
- "Ne anlama geliyor" bölümü: kopma noktası ve nedeni (KV cache doldu, sunucu kuyruğu, decode yavaşlaması, preemption) düz dille.
- Grafikler:
  - Yük eksenli çizgiler: throughput, TTFT, TPOT/ITL, E2E. SLO'yu karşılamayan yük seviyeleri hafif kırmızı bantla ("SLO dışı") işaretlenir. Ölçü p95'tir: yalnız p99 SLO çizgisini geçerse bant çıkmaz.
  - SLO haritası: her yüzdelik (p50/p90/p95/p99) ve her yük seviyesi için değerin SLO'nun kaç katı olduğu. Mavi hedefin altında, gri sınırda, kırmızı üstünde.
  - TTFT ve TPOT dağılım eğrileri (kümülatif): her yük seviyesinde isteklerin yüzde kaçının SLO'yu tuttuğu doğrudan okunur.
  - Girdi uzunluğu ↔ TTFT: her nokta bir istek; eğim prefill maliyetini, dikey yayılma kuyruğu gösterir.
  - Throughput - kullanıcı başına hız dengesi (SLO sınırı işaretli), goodput, queue/prefill/decode dağılımı.
  - Zaman çizelgesi: açık istek ve sunucu kuyruğu, saniye saniye canlı çıkış tok/s, KV cache, GPU ve `ibench`'in kendi CPU'su.
  - Karşılaştırma raporunda ek olarak kapasite özeti (SLO noktasında ve tepe tok/s, çalıştırma başına bir çubuk) ve yük eksenli, model başına bir çizgili grafikler: tok/s, istek/s, TTFT p50/p95, TPOT p50/p95, ITL p99, E2E p50/p95, goodput, hata oranı, kullanıcı başına çıkış tok/s.
- Karşılaştırma tabloları (birden çok run, `metrics` yok): "Metrik başına en iyi" (SLO noktasında ve tepe noktada en yüksek tok/s, en düşük TTFT/TPOT p95, en yüksek SLO kapasitesi, en düşük hata oranı ve GPU sayısı biliniyorsa GPU başına en yüksek tok/s hangi modelde), "Uçtan uca süre (E2E) ve dağılımı" (her yükte model başına kuyruk/prefill/decode çubukları, üstünde ortalama E2E), "Seviye bazında karşılaştırma" (her yük seviyesi × tok/s, istek/s, TTFT p50/p95, TPOT p50/p95, E2E p95, goodput, hata, giriş/çıkış token: model başına bir alt sütun, en iyi değer kalın, modelin SLO'sunu aşan p95 kırmızı; embedding/rerank: öğe/s ve E2E) ve "Fark" (tok/s, TTFT p95 ve TPOT p95'te ilk modele, adlı karşılaştırmada `baseline`'a göre yüzde fark; yeşil daha iyi, kırmızı daha kötü). `same_prompts` ile koşulan çok hedefli grupta tüm modellere aynı promptların gönderildiği yazılır.
- "Gecikme ekseni: log / lineer" düğmesi TTFT, E2E ve dağılım grafiklerinin eksenini değiştirir. Varsayılan log; düşük yükteki 60 ms ile aşırı yükteki 10 sn aynı grafikte okunur.
- Seviye tablosu (sunucu TTFT'si biliniyorsa "Ağ/proxy ms" sütunuyla), config (etiketler, sürümler, ağ ölçümü) ve sözlük.
- "Ne anlama geliyor" bölümü TTFT'nin hangi payının vLLM dışında geçtiğini söyler. Karşılaştırma tablosunda etiket sütunu vardır.

## Config örneği

**Referans ölçüm: `base.json`.** Aynı makinedeki vLLM (`http://localhost:8000`) için hazır config: synthetic, 512 giriş / 256 çıkış token (sapmasız), 1-64 eşzamanlı istek, seviye başına 100 istek, SLO 2000 ms TTFT / 100 ms TPOT. Model adı boştur, `/v1/models`'taki ilk model ölçülür.

```bash
./bin/ibench run -f base.json -o base-run.json -html base-report.html
```

Sonuçlar birbiriyle ancak aynı token sayıları, seviyeler ve SLO ile karşılaştırılabilir; bu yüzden değerleri değiştirme, farklı bir senaryo için dosyayı kopyala. Port farklıysa `endpoint.url` ile `endpoint.metrics_url`'i birlikte değiştir. `seed` bilerek yazılmamıştır: sabit seed ikinci ölçümü prefix cache'ten geçirir.

`ibench run -f config.json` için. Burada yalnızca önemli alanlar var; gerisi varsayılanla gelir (synthetic 512/256 token, seviyeler 1..64, seviye başına 100 istek, SLO 2000 ms TTFT / 100 ms TPOT).

```json
{
  "name": "llama-3-8b-deneme",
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

Not: `dataset.type` ve `load.mode` için geçerli değerler (synthetic / ShareGPT / custom; eşzamanlılık / istek hızı) arayüzdeki seçeneklerle aynıdır. İstek hızı modunda `levels` req/s değerleri olur; `max_concurrency` ve `burstiness` bu modda geçerlidir.

## OpenShift kurulumu

Araç OpenShift'te OAuth arkasında, tek replika olarak çalışır. Aşağıdaki adımlar sıfırdan kuruluma kadar gider.

### Repodaki dosyalar

| Dosya | İçerik |
|---|---|
| `openshift/kustomization.yaml` | namespace `inference-bench`, aşağıdaki kaynakları toplar |
| `serviceaccount.yaml` | OAuth redirect annotation'lı ServiceAccount |
| `rbac.yaml` | `inference-bench-resolver` ClusterRole (pods, services, routes, KServe inferenceservices için get/list; yalnız okuma) + ClusterRoleBinding; `cluster-monitoring-view` bağlantısı; oauth-proxy için `system:auth-delegator` |
| `pvc.yaml` | 2Gi, RWO. Run geçmişi burada durur |
| `build.yaml` | ImageStream + BuildConfig (Binary source, Docker strategy) |
| `deployment.yaml` | `ibench serve` (8080) + oauth-proxy sidecar (8443); `Recreate`, 1 replika |
| `service.yaml` | 8443, service-ca ile serving cert |
| `route.yaml` | reencrypt |
| `networkpolicy.yaml` | Sadece 8443 erişilebilir; kimlik doğrulaması olmayan 8080 pod'un içinde kalır |
| `job-run.yaml` | İsteğe bağlı, kustomization'da değil: ConfigMap + `ibench run` Job'u (aşağıda 9. bölüm) |
| `demo-mock.yaml` | İsteğe bağlı: `ibench mock` çalıştıran Deployment + Service `ibench-mock` (port 8000), aynı imaj |
| `cronjob-run.yaml` | İsteğe bağlı: her gece `ibench run` CronJob'u (10. bölüm) |
| `tekton-task.yaml` | İsteğe bağlı: pipeline'lar için Tekton Task `ibench-run` (10. bölüm) |
| `servicemonitor.yaml` | İsteğe bağlı örnek: `GET /metrics` için ServiceMonitor + okuyucu ServiceAccount (11. bölüm) |
| `rbac-sweep.yaml` | İsteğe bağlı, model namespace'i başına: `runtime: openshift` ile `ibench sweep` için InferenceService/Deployment üzerinde get + patch |

`Dockerfile` çok aşamalı: ubi9 go-toolset ile derleme, ubi9 ubi-micro ile çalışma. İmaj yaklaşık 40 MB, root olmayan rastgele UID ile çalışır. `ENTRYPOINT ibench`, `CMD serve`.

### 0. Ön koşullar

- `oc` CLI kurulu ve cluster'a giriş yapılmış (`oc login`).
- ClusterRole ve ClusterRoleBinding'ler için bir kereliğine cluster-admin gerekir. Admin'e yaptırabilirsin; cluster-admin vermek istemiyorsan aşağıdaki [en az yetki](#en-az-yetki) bölümüne bak.
- Bu repoyu clone'la ve dizine gir:

```bash
git clone <bu-repo-url> inference-bench && cd inference-bench
```

### 1. Proje oluştur

```bash
oc new-project inference-bench
```

### 2. Cookie secret'ı oluştur

oauth-proxy oturum cookie'sini imzalamak için bu secret'a ihtiyaç duyar. Deployment `inference-bench-cookie` adını bekler (anahtar: `session_secret`). Repoya commit etme.

```bash
oc create secret generic inference-bench-cookie \
  --from-literal=session_secret="$(openssl rand -base64 24 | tr -d '\n')"
```

### 3. Kaynakları uygula

```bash
oc apply -k openshift/
```

### 4. İmajı derle

Binary build: yerel kaynak OpenShift'e yüklenir ve cluster içinde derlenir. Base imajlar için `registry.access.redhat.com` dışında internet gerekmez.

```bash
oc start-build inference-bench --from-dir=. --follow
oc rollout status deploy/inference-bench
```

Deployment, ImageStream tetikleyicisi sayesinde build bitince kendiliğinden yeniden başlar.

Notlar:

- **Küçük yükleme:** `--from-dir=.` dizindeki her şeyi yükler (`.git`, kökteki `ibench` binary'si, `bin/` ile yaklaşık 80 MB). `.dockerignore` yalnızca build sırasında işler, yüklemeyi küçültmez. Yalnızca kaynağı (yaklaşık 2,5 MB) yüklemek için:
  ```bash
  git archive --format=tar.gz -o /tmp/ibench-src.tgz HEAD ':(exclude)bin' ':(exclude)docs'
  oc start-build inference-bench --from-archive=/tmp/ibench-src.tgz --follow
  ```
  `oc start-build --from-repo=.` de olur ama commit'lenmiş `bin/` (yaklaşık 30 MB) yine yüklenir.
- **Sürüm:** `ibench version` çıktısı BuildConfig'teki `VERSION` build arg'ından gelir (`build.yaml`, varsayılan Makefile'daki `VERSION`; ikisini birlikte güncelle, CI kontrol eder). Tek build için: `oc start-build inference-bench --build-arg VERSION=0.3.1 ...`.
- **Namespace:** İmaj yolu (`deployment.yaml`, `.../inference-bench/inference-bench:latest`) ve oauth-proxy'nin `--openshift-sar` argümanı `inference-bench` namespace'ini sabit yazar. `kustomization.yaml`'daki `namespace:` bunları değiştirmez. Başka bir namespace kullanacaksan bu iki yeri (ve `job-run.yaml`'daki imaj yolunu) elle güncelle.

### 5. Arayüze gir

```bash
oc get route inference-bench -o jsonpath='{.spec.host}'
```

`https://<host>` adresini aç ve OpenShift hesabınla giriş yap. Girebilmek için `inference-bench` namespace'inde `get pods` yetkin olmalı (project admin, edit veya view yeterli).

### 6. GPU olmadan dene

```bash
oc apply -n inference-bench -f openshift/demo-mock.yaml
```

Arayüzde endpoint tipi `Service`, name `ibench-mock`, namespace `inference-bench`, port `8000`, scheme `http` seç. "Bağlantıyı test et" de, sonra başlat.

### 7. Gerçek model

- **OpenShift AI / KServe vLLM ServingRuntime:** Service adı genelde `<isvc-adı>-predictor`. RawDeployment'ta port 80'dir; emin olmak için `oc get svc -n <ns>`. Alternatif olarak Route tipini kullanıp Route adını yaz.
- **Token korumalı endpoint:** token'ı "API key" alanına yapıştır. `oc create token <sa> -n <ns>` veya modelin token secret'ı işe yarar.
- **Kümeden seç:** formdaki "Kümeden seç" düğmesi formdaki namespace'te (boşsa `IBENCH_NAMESPACES`'teki her namespace'te) InferenceService'leri (ad, URL, hazır mı) ve model sunucusuna benzeyen Service ve Route'ları (ad, label, annotation ya da port adında `vllm`, `predictor`, `openai`, `kserve`, `llm`, `model`, `serving` geçenler) listeler. Seçince endpoint alanları dolar. API: `GET /api/discover?namespace=<ns>`. Yalnız pod içinde çalışır (ServiceAccount token); bir tür için yetki yoksa uyarı verir.
- **LiteLLM:** tip `litellm`; url, model adı ve key'i gir. LiteLLM üzerinden sunucu metrikleri gelmez; almak için "metrics URL" alanına `http://<vllm-svc>.<ns>.svc.cluster.local:<port>/metrics` yaz.

### 8. GPU telemetrisi

- NVIDIA GPU Operator kurulu olmalı ve DCGM exporter cluster monitoring tarafından scrape edilmeli (GPU operator namespace'i `openshift.io/cluster-monitoring=true` label'ına sahip olmalı).
- Kontrol: konsolda Observe → Metrics altında `DCGM_FI_DEV_GPU_UTIL` sorgula.
- Arayüzde "GPU seçici" alanına örneğin `exported_namespace="my-models"` veya `Hostname="gpu-node-1"` yaz.
- DCGM 15-30 saniyede bir scrape edilir. Her seviyeyi en az 60 saniye sürecek şekilde ayarla, yoksa GPU grafiği boş veya gürültülü çıkar.
- Uygulama `thanos-querier.openshift-monitoring.svc:9091`'e ServiceAccount token'ı ile gider; `cluster-monitoring-view` yetkisi `rbac.yaml`'da bağlıdır.
- ServiceAccount token'ı yalnızca bu yerleşik Thanos adresine gönderilir. Özel bir `prometheus.url`'e token gitmez; `ibench run` için `IBENCH_PROM_TOKEN` ver (run dosyasına yazılmaz).
- `endpoint.url`, `endpoint.metrics_url` ve `prometheus.url` içinde `kullanıcı:parola@` ya da `?token=` kabul edilmez: adresler run dosyasına ve rapora yazılır.
- `api_key` ve `endpoint.headers`, `metrics_url`'e yalnızca adres endpoint ile aynı sunucuysa (şema, host, port) gönderilir. LiteLLM anahtarı arkadaki vLLM'in `/metrics`'ine gitmez.

### Erişim kontrolü

| Ortam değişkeni (`ibench serve`) | Etkisi |
|---|---|
| `IBENCH_BEHIND_PROXY=1` | `deployment.yaml`'da ayarlı. Testin sahibi `X-Forwarded-User` header'ından (oauth-proxy `--pass-user-headers`) alınır ve geçmiş listesinde görünür. Testi yalnızca sahibi veya `IBENCH_ADMINS` içindeki bir kullanıcı durdurabilir/silebilir. Sahibi olmayan testi (lokal kullanım) herkes değiştirebilir. Bu yalnızca Service ve NetworkPolicy sadece proxy portunu (8443) açtığı için güvenlidir; 8080'i dışarı açma. |
| `IBENCH_ADMINS=a,b` | Her testi durdurup silebilen kullanıcılar. |
| `IBENCH_NAMESPACES=ns1,ns2` | `service`/`route`/`pod` endpoint'leri yalnızca bu namespace'lerde (arayüz ve API). Boş = her namespace (eski davranış). Düz `url` sınırlanmaz. "Kümeden seç"i (`/api/discover`) de sınırlar. |
| `IBENCH_HOSTS=ad1,ad2` | Yalnızca `IBENCH_TOKEN` ve `IBENCH_BEHIND_PROXY` yokken: `serve`'in hangi alan adlarıyla açılabileceği (port yazmak gerekmez, yazılırsa dikkate alınmaz). IP adresleri, `localhost` ve noktasız adlar (`http://ibench:8080`) her zaman açıktır, başka bir ad `403` alır. DNS rebinding'i önler: kötü niyetli bir web sayfası kendi alan adını bu makineye yönlendirip testleri okuyamaz ya da silemez. |
| `IBENCH_TOKEN=...` | OpenShift dışında: her `/api` isteği `Authorization: Bearer <token>` ister. Tarayıcıda bir kez `/?token=<token>` aç (veya arayüz sorunca gir); cookie'de saklanır. |

`serve`, loopback dışı bir adreste `IBENCH_TOKEN` ve `IBENCH_BEHIND_PROXY` olmadan dinlerse uyarı yazar. Bağlantı-yerel adreslere (bulut metadata `169.254.169.254`, `fe80::/10`, `fd00:ec2::254`) istek `serve` ve `run` için her zaman reddedilir.

### 9. Arayüzsüz çalıştırma (Job, isteğe bağlı)

Aynı imajla `ibench run` çalıştırabilirsin. Hazır manifest: [`openshift/job-run.yaml`](openshift/job-run.yaml) (ConfigMap + Job). `kustomization.yaml`'a eklenmedi, ihtiyaç olunca elle uygulanır:

```bash
# 1. openshift/job-run.yaml içindeki ConfigMap'te endpoint, model ve yükü düzenle
oc apply --dry-run=client -f openshift/job-run.yaml   # sözdizimi kontrolü
oc apply -f openshift/job-run.yaml
oc logs -f job/ibench-run
```

Manifestte bilerek şunlar var:

- `backoffLimit: 0`: başarısız bir ölçüm kendiliğinden yeniden başlamaz. Varsayılan (6), canlı bir modele 7 kereye kadar yük bindirirdi.
- `ttlSecondsAfterFinished: 86400`: biten Job ve pod 1 gün sonra silinir, sonuç PVC'de kalır.
- `resources`: CPU ve bellek için requests == limits; ölçülen gecikmeye komşu pod etkisi karışmaz.
- Çıktı `/data/runs/ibench-run.json` dosyasına gider. `ibench serve` yalnızca `runs/` dizinindeki dosyaları listeler ve dosya adı run id'si olmalıdır. `ibench run -o` dosya adını (`.json` olmadan) run id'si yapar, bu yüzden sonuç arayüzde görünür. `/data/run.json` gibi PVC köküne yazılan dosya arayüzde görünmez.

Tekrar çalıştırmak için: `oc delete job ibench-run && oc apply -f openshift/job-run.yaml` (sonuç dosyasının üzerine yazılır). Eski sonucu saklamak için Job adını ve `-o` dosya adını değiştir.

Service/Route/Pod adı çözümlemesi için ServiceAccount'un `inference-bench-resolver` yetkisi olması gerekir; manifestteki `serviceAccountName` bunu sağlar. PVC `ReadWriteOnce` olduğu için Job pod'u serve pod'uyla aynı node'da çalışmalıdır; değilse pod `Pending` kalır, gerekirse ayrı PVC kullan.

### 10. Gece çalıştırmaları ve pipeline (isteğe bağlı)

- [`openshift/cronjob-run.yaml`](openshift/cronjob-run.yaml): ConfigMap + CronJob (her gece 01:17, `concurrencyPolicy: Forbid`, `backoffLimit: 0`). Çıktı `/data/runs/nightly-{id}.json`, böylece her gece arayüzde ayrı bir run olur. Hemen bir tane başlat: `oc create job --from=cronjob/ibench-nightly ibench-nightly-manual`.
- [`openshift/tekton-task.yaml`](openshift/tekton-task.yaml): `config` (config.json) ve `output` (run dosyası + rapor) workspace'li Task `ibench-run`. TaskRun, `ibench run`'ın çıkış koduyla başarısız olur: `0` bitti, `1` başarısız, `2` geçersiz config, `3` SLO kapasitesi `fail-under` parametresinin altında. İkinci Task `ibench-compare`, `ibench compare base.json new.json` çalıştırır ve baseline'a göre gerilemede `3` koduyla başarısız olur.
- Kontrol: `oc apply --dry-run=client -f openshift/cronjob-run.yaml` (Tekton Task'ın dry-run'ı için kümede Tekton CRD'leri gerekir).

### 11. Prometheus metrikleri (isteğe bağlı)

`ibench serve`, (ad, model) başına en yeni biten run'ı `GET /metrics` üzerinde verir (Prometheus metin formatı):

| Gauge | Değer |
|---|---|
| `ibench_slo_capacity_level` | SLO içindeki en yüksek yük seviyesi (0 = yok) |
| `ibench_out_tok_per_s_at_slo` | O seviyedeki çıkış tok/s (0 = yok) |
| `ibench_peak_out_tok_per_s` | En yüksek çıkış tok/s |
| `ibench_ttft_p95_ms_at_slo` | O seviyedeki TTFT p95 (hiçbir seviye SLO içinde değilse yok) |
| `ibench_run_timestamp_seconds` | Run'ın bitiş zamanı |

Label'lar: `run` (id), `name`, `model` ve run etiketleri (`config.labels`; `a-z A-Z 0-9 _` dışındaki karakterler `_` olur, çakışan ada `label_` öneki gelir). Ad + model başına tek seri, kardinaliteyi sınırlı tutar.

Erişim: API gibi. `IBENCH_TOKEN` varsa `Authorization: Bearer <IBENCH_TOKEN>` gönder; yoksa (ve oauth-proxy de yoksa) token gerekmez. OpenShift'te Prometheus, oauth-proxy (8443) üzerinden bir ServiceAccount token'ıyla çeker: oauth-proxy'ye `--openshift-delegate-urls={"/metrics":{"namespace":"inference-bench","resource":"services","verb":"get"}}` ekle (`deployment.yaml`'da yorum satırı olarak duruyor) ve örnek [`openshift/servicemonitor.yaml`](openshift/servicemonitor.yaml) dosyasını uygula (user workload monitoring açık olmalı). Örnek alarm: `ibench_slo_capacity_level{name="nightly"} < 16`.

### En az yetki

Cluster genelindeki resolver bağlantısını silip, yalnızca model namespace'lerinde RoleBinding oluştur:

```bash
oc delete clusterrolebinding inference-bench-resolver   # adı rbac.yaml'daki ile aynı olmalı
oc create rolebinding inference-bench-resolver -n <model-ns> \
  --clusterrole=inference-bench-resolver \
  --serviceaccount=inference-bench:inference-bench
```

### NetworkPolicy (model namespace'i)

OpenShift AI model namespace'lerinde çoğunlukla NetworkPolicy vardır. `inference-bench` namespace'inden model pod'larına girişe izin ver:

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

### crc / OKD ve air-gapped notlar

- **crc / OKD:** `registry.redhat.io` imajı için pull secret gerekir. Lokal ortamda `deployment.yaml` içinde oauth-proxy imajını `quay.io/openshift/origin-oauth-proxy:4.16` yap.
- **Air-gapped:** iki base imajı (ubi9 go-toolset, ubi9 ubi-micro) ve oauth-proxy imajını iç registry'ye mirror'la. Başka bir şey indirilmez; ShareGPT zaten binary'nin içinde.
- Deployment `Recreate` + tek replika: PVC RWO olduğu için ve aynı anda tek benchmark çalışsın diye.

### Sorun giderme

| Belirti | Neden / çözüm |
|---|---|
| "Yetki yok (403)" | ServiceAccount'un resolver ClusterRole'üne bağlı olduğundan emin ol (ClusterRoleBinding veya hedef namespace'te RoleBinding). Giriş yapan kullanıcının da `inference-bench` namespace'inde `get pods` yetkisi olmalı. |
| "/metrics okunamadı" | LiteLLM arkasındasın veya metrikler başka portta. "metrics URL" alanına vLLM'in `/metrics` adresini yaz. |
| x509 / TLS hatası | Self-signed Route: `verify_tls`'i kapat veya Route yerine Service URL'i kullan. |
| "GPU telemetrisi kapalı" | DCGM seçicisini ve monitoring entegrasyonunu kontrol et (bölüm 8). Observe → Metrics'te `DCGM_FI_DEV_GPU_UTIL` görünmeli. |
| Pod'dan "connection refused" / timeout | Model namespace'indeki NetworkPolicy; yukarıdaki örneği uygula. |
| OAuth döngüsü (sürekli login'e dönüyor) | Cookie secret adı/anahtarı (`inference-bench-cookie` / `session_secret`) veya ServiceAccount'taki OAuth redirect annotation'ı yanlış. |
| Yüksek eşzamanlılıkta test takılıyor | `timeout_s`'i artır, sunucunun `max_num_seqs` değerine bak: istekler sunucu kuyruğunda bekliyor olabilir. |

## Neden Go?

Bilinen gerçek değerli bir mock sunucuya karşı ölçüldü (TTFT 200 ms, ITL 20 ms). İlk sürümdeki tek işlemli Python asyncio istemcisi, eşzamanlılık 64'te TTFT p99'a +35 ms, 256'da +145 ms ekledi. ITL ise tek CPU çekirdeğiyle sınırlı olduğu için ~1000 stream üzerinde anlamsızlaştı. Go istemcisi birden fazla çekirdek kullanarak 2048 eşzamanlı stream'e kadar yaklaşık ±5 ms içinde kaldı.

| c | Python TTFT p99 | Go TTFT p99 (warm) | Python ITL p99 | Go ITL p99 |
|---|---|---|---|---|
| 64 | 235 ms | 207 ms | 43.8 ms | 21.7 ms |
| 256 | 345 ms | 232 ms | 72.4 ms | 31.7 ms |
| 2048 | 1716 ms | 202-205 ms | 236.6 ms | 20.8 ms |

Gerçek değerler: TTFT 200 ms, ITL 20 ms.

## Mevcut araçlarla karşılaştırma

| | `vllm bench serve` | NVIDIA AIPerf | Inference Bench |
|---|---|---|---|
| İstemci | Python, tek işlem asyncio | Python, çok işlemli (ZeroMQ worker'lar) | Go, goroutine'ler, tek binary |
| Tokenizer gerekir mi | evet (HF) | varsayılan olarak evet (HF) | hayır (sunucu `usage` + kalibrasyon) |
| Sunucu metrikleri | yalnızca spec-decode counter'ları | var (vLLM, SGLang, TRT-LLM, Dynamo) | vLLM `/metrics` |
| GPU telemetrisi | yok | DCGM / pynvml | OpenShift monitoring üzerinden DCGM |
| Arayüz / geçmiş | yok | terminal dashboard + plot komutu | web arayüzü, run geçmişi, karşılaştırma |
| Kubernetes | yok | operator / CRD'ler | OpenShift-native: Service/Route/Pod adı çözümleme, OAuth |
| Rapor | JSON (+ isteğe bağlı grafikler) | JSON/CSV + PNG grafikler | düz dille yorum içeren tek HTML |

AIPerf'te olup bizde olmayanlar: trace replay, multi-turn konuşmalar, multimodal girdi ve çok sayıda sunucu tipi desteği. Bu özelliklere ihtiyacın varsa AIPerf daha uygundur. Inference Bench daha dar bir işe odaklanır: OpenShift'teki bir vLLM/OpenAI uyumlu endpoint'i doğru ölçmek ve sonucu okunur biçimde sunmak.

## Ekran görüntüleri

Hepsi `ibench mock` demo verisidir.

Tek config'le üç model ölçülüp `comparisons` ile karşılaştırıldı (örnek config: `comparisons.example.json`):

![Üç modelin karşılaştırma tabloları (comparison.html): aynı promptlar notu, metrik başına en iyi, seviye bazında karşılaştırma, fark](docs/screenshots/comparison-3-models.png)

![Karşılaştırma: Llama ↔ Qwen](docs/screenshots/compare-llama-qwen.png)

![Karşılaştırma: yalnız seçilen metrikler](docs/screenshots/compare-custom-metrics.png)

![Karşılaştırma: eski sonuç dosyası baseline](docs/screenshots/compare-baseline.png)

![Arayüz: geçmişte karşılaştırma bağlantıları](docs/screenshots/ui-comparison-links.png)

**Web arayüzü**

![Web arayüzü](docs/screenshots/ui.png)

**Rapor (açık tema)**

![Rapor, açık tema](docs/screenshots/report.png)

**Rapor (koyu tema)**

![Rapor, koyu tema](docs/screenshots/report-dark.png)

**Model karşılaştırması**

![Model karşılaştırması](docs/screenshots/compare.png)

## Sözlük

| Terim | Anlamı |
|---|---|
| TTFT | Time To First Token. İstek gönderilmesinden ilk token'a kadar geçen süre. Kullanıcının "cevap başladı mı" diye beklediği süre. |
| TTFO | Time To First Output token. Reasoning modellerde, düşünme kısmından sonraki ilk gerçek çıktı token'ına kadar süre. |
| TPOT | Time Per Output Token. İlk token'dan sonra token başına ortalama süre; kullanıcı başına akış hızının tersi. |
| ITL | Inter-Token Latency. Ardışık chunk'lar arasındaki süre; takılmaları gösterir. |
| Prefill / decode | Prefill: prompt'un tek seferde işlendiği, TTFT'yi belirleyen aşama. Decode: token'ların tek tek üretildiği, TPOT'u belirleyen aşama. |
| Goodput | Hem TTFT hem TPOT SLO'sunu karşılayan isteklerin oranı. Ham throughput'tan daha dürüst bir kapasite ölçüsü. |
| KV cache | Modelin önceki token'lar için tuttuğu bellek. Dolduğunda yeni istekler bekler veya mevcutlar preempt edilir. |

## Proje yapısı

- `main.go`: CLI
- `engine.go`: yük üretimi ve ölçüm
- `server.go`: HTTP API
- `server_ui.go`: arayüzün geçmiş listesi (arama, sayfalama, önbellek), indirme, içe aktarma ve özel rapor uçları
- `report.go`: HTML rapor
- `capacity.go`: kapasite planı (replika, GPU, maliyet); `compare.go`: `ibench compare`, `-fail-under`, CSV dışa aktarma
- `mock.go`, `mock_pooled.go`: sahte vLLM sunucusu (sohbet; embedding ve rerank)
- `embed.go`: embedding ve rerank ölçümü (`api`), `embeddings.example.json`: örnek config
- `multi.go`: çok hedefli ölçüm (`targets`), `multi.example.json`: örnek config
- `session.go`: çok turlu sohbet oturumları (`dataset.type: "multiturn"`), `multiturn.example.json`: örnek config; `inputsweep.go`: giriş uzunluğu taraması (`dataset.input_tokens_sweep`)
- `search.go`: otomatik kapasite araması (`load.search`), `search.example.json`: örnek config
- `workload.go`: istek yükü seçenekleri (`extra_body`, `models` karışımı, `tools`, `dataset.images`), `tools.example.json`: örnek tools dizisi
- `sweep.go`: sunucu parametre sweep'i (`ibench sweep`), `sweep.example.json`: örnek config
- `sweep_openshift.go`: sweep runtime `openshift` (Kubernetes API ile patch + rollout + geri yükleme)
- `discovery.go`: "Kümeden seç" için model keşfi (`/api/discover`)
- `exporter.go`: `ibench serve`'ün Prometheus `/metrics` çıktısı
- `gpu_local.go`: yerel `nvidia-smi` GPU telemetrisi
- `nethealth.go`: ağ ölçümü ve istemci sağlığı (CPU, bayt, zamanlayıcı gecikmesi)
- `provenance.go`: etiketler, istemci bilgisi, vLLM sürümü ve cache ayarı
- `quality.go`: ölçüm kalitesi uyarıları
- `urls.go`: config'teki adreslerin kuralları (gizli bilgi, anahtarın gideceği sunucu)
- `.github/workflows/build.yml`: her push'ta test + çok platformlu binary build
- `web/`: `index.html`, `report.html`, `plotly.min.js`
- `assets/sharegpt.jsonl`: gömülü ShareGPT alt kümesi
- `openshift/`: OpenShift manifest'leri
- `Dockerfile`: çok aşamalı imaj
- `bin/`: hazır Linux binary'leri (amd64, arm64) ve mimari seçen `ibench` sarmalayıcısı
- `AGENTS.md`: yapay zekâ ajanları için kullanım ve geliştirme talimatları; `config.example.json`: kopyalanacak örnek config; `base.json`: localhost vLLM için referans ölçüm config'i; `report.example.json`: örnek özel rapor dosyası
- `Makefile`: `make dist` ile `bin/` altını yeniden üretir
- `tools/prepare_sharegpt.py`: ShareGPT alt kümesini hazırlayan yardımcı betik
