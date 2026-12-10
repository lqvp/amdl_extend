# amdl_extend hub Go移植計画書 v1

Status: superseded historical design note  
Date: 2026-12-05

> Superseded by the amcore-hiro-ts migration: the current deployment removes the Python vendor adapter, `AppleMusicDecrypt`, `wrapper` and the Android rootfs entirely. This document is retained only as migration history and is not the current deployment contract.

## 0. scope

この計画の対象は **amdl_extend固有コード、つまり `hub/` のGo移植だけ**。

対象外:

- `AppleMusicDecrypt` — rewriteしない。Python upstreamとして残す
- `wrapper` / `wrapper-lite` — rewriteしない。C/C++ payloadとして残す

したがって最終形でも **Python runtime自体は残る**。消えるのは「amdl_extend固有のPython実装」であり、AppleMusicDecryptを動かすPythonまでは消えない。この点だけは最初に明確にしておく。

---

## 1. 結論

`hub/` はGo移植できるが、現在の `hub` は `AppleMusicDecrypt` をin-process importしているため、そのままではGo化できない。したがって、最初に次の境界を作る必要がある。

```text
Go hub
  ├─ HTTP/API/UI/auth
  ├─ SQLite job queue
  ├─ scheduler
  ├─ library scan / dedup
  ├─ wrapper supervisor / lane router
  └─ vendor client
        │ Unix socket or loopback HTTP + NDJSON/SSE
        ▼
Python vendor adapter  ← upstreamを動かすための薄い接着層
  └─ AppleMusicDecrypt upstream
```

### なぜPython adapterが必要か

`AppleMusicDecrypt` には、外部プログラム向けの構造化APIがない。あるのはTUI/REPL向けのinteractive shellで、進捗・成否・task outcomeを機械的に読む前提ではない。

現在の `ripper_host.py` がやっていることは単なるdownload起動ではなく、次を含む。

- upstream clientの初期化順制御
- `config.toml` / asset path解決のためのCWD制御
- `creart` singleton管理
- track単位のrip実行
- upstream `Task` outcomeの捕捉
- progress sampling
- music video分岐
- upstream errorの整形

Go processからPython objectへ直接触れることはできないので、このどれかを肩代わりする層が必要になる。

### adapterの位置づけ

このadapterは「アプリケーションロジックのPython実装」ではなく、**upstream Pythonを外部process化するための薄い境界**とする。

原則:

- queue / scheduler / state machine / dedup / auth / UI / wrapper管理は全部Go
- adapterはupstream objectを触るだけ
- adapterには業務判断を入れない
- adapterは将来upstream更新に追従しやすいよう小さく保つ

### adapterを置かない代替案

`main.py --legacy-ui` のREPLをsubprocessとして操作する方法もあるが、非推奨。

理由:

- 出力が人間向けで構造化されていない
- task outcomeを確実に読めない
- progressを確実に読めない
- track単位の並行制御がしにくい
- cancel/shutdownのsemanticsが弱い
- upstreamの表示変更で壊れる

したがって、小さいstructured adapterを作る方が安全。

---

## 2. 現行 `hub/` の移植対象分解

production約13k行、test約23k行。移植対象は大きく7块。

| module群 | 代表file | 移植難度 | 方針 |
|---|---|---:|---|
| config/auth/session | `config.py`, `auth.py`, `api/auth.py` | 低 | 素直にGo化 |
| job store / state machine | `jobs.py` | 中 | SQLite schemaを維持してGo化 |
| library scan/dedup | `library_scan.py`, `normalize.py`, `dedup.py` | 中 | pure logicとして最優先移植 |
| HTTP API/UI | `api/*.py`, `app.py`, templates/static | 中〜高 | endpoint互換を保ちつつGo template化 |
| scheduler | `scheduler.py` | 高 | worker pool/park/retry/drainを慎重に移植 |
| wrapper管理 | `wrapper_supervisor.py`, `wrapper_pool.py`, `wrapper_router.py` | 高 | process管理とHTTP proxyをGo化 |
| vendor境界 | `ripper_host.py`, `vendor.py`, `resolver.py` | 高 | adapter protocol + Go resolverへ分離 |

---

## 3. 目標アーキテクチャ

### 3.1 process構成

```text
container
└─ amd-hub-go                    # Go single binary
   ├─ HTTP server :8080
   ├─ queue scheduler
   ├─ wrapper-lite lane 0..n     # 既存どおりchild process管理
   ├─ wrapper lane router        # Go内蔵reverse proxy
   └─ vendor adapter child       # Python process
      └─ AppleMusicDecrypt
```

基本は現行どおりone container / one entrypointの形を維持する。`vendor adapter` はGo hubがchild processとして起動・監視する。

### 3.2 adapterをchild processにする理由

- upstreamのCWD制約をadapter process内に閉じ込められる
- `creart`のprocess-global状態もadapter内に閉じ込められる
- adapter crash時にGo hub側だけ生き残れる
- upstream更新で壊れた時にhub全体ではなくadapterだけ再起動できる
- Go hub側のworking directoryを汚さない

### 3.3 通信方式

推奨は **Unix socket + HTTP + NDJSON stream**。

理由:

- container内だけなのでportを消費しない
- 外部露出しない
- Go/Python両方で実装しやすい
- progressをstreamで返せる

candidate protocol:

```text
GET  /health
POST /v1/catalog/album-info
POST /v1/catalog/album-tracks
POST /v1/catalog/playlist-info-tracks
POST /v1/catalog/playlist-tracks
POST /v1/catalog/artist-albums
POST /v1/catalog/song-info
POST /v1/catalog/real-url
POST /v1/rips
POST /v1/rips/{id}/cancel
GET  /v1/rips/{id}/events
```

`GET /v1/rips/{id}/events` は NDJSON で次を流す。

```json
{"type":"progress","adam_id":"...","bytes_done":123,"bytes_total":456,"fraction":0.27}
{"type":"terminal","adam_id":"...","status":"done"}
{"type":"terminal","adam_id":"...","status":"failed","error":"..."}
```

### 3.4 resolverの責務

`resolver.py` はhub固有コードなのでGoへ移植する。そのために、adapterは「expand済みleafを返す」ではなく、upstream `WebAPI` の薄いpass-throughに近いcatalog primitiveを返す。

Go側が担当するもの:

- Apple URL parse / validation
- storefront/language/codecの引き回し
- pagination
- album/playlist/artist/songのleaf展開
- `Leaf`生成
- music video判定
- duration/title/artist/album metadata整形

adapter側が担当するもの:

- upstream `WebAPI` method呼び出し
- upstream object/JSONのpass-through
- upstream `Ripper`起動
- upstream `Task` outcomeの取得

これにより、Python側に業務ロジックが残るのを最小化できる。

---

## 4. 移植順序

### Phase 0: 挙動固定

目的: 移植中に「同じ」を判定できるようにする。

作業:

- API endpoint一覧とresponse shapeを固定
- job state machineを固定
  - `queued|waiting|running|done|failed|skipped|cancelled`
  - active dedupe対象
  - retry/cancel/requeue/deleteの遷移
- SQLite schema/index/migrationを固定
- normalize/dedupのgolden caseをPython testから抽出
- wrapper failure taxonomyを整理
  - no account
  - device limit
  - disabled/locked account
  - child exit
  - port conflict
  - readiness timeout
- progress/result semanticsを整理
- WebSocket frame shapeを整理
- UIの重要操作をacceptance testとして列挙

成果物:

- [`docs/go-port-contract.md`](./go-port-contract.md) — API/state/schema/adapter/frontend acceptanceのbaseline
- golden fixture集 — 実装フェーズでcontract文書Section 11の抽出順に従って追加する
- module別porting checklist — contract文書末尾で管理する

### Phase 1: Python vendor adapter設計・実装

目的: Go移植の前にupstream境界を作る。

作業:

- adapterを `vendor_adapter/` などへ実装
- 既存 `ripper_host.py` の初期化知識をadapter側へ移す
- upstream `WebAPI` pass-through endpointを実装
- rip実行endpointを実装
- task outcome captureを実装
- progress streamを実装
- structured error mappingを実装
- adapterのunit testをPythonで作る

重要な制約:

- adapterはupstream CWDで動かす
- adapterはsingle processで concurrent ripを扱えるようにする
- progress eventには必ず `adam_id`を含める
- terminal eventは必ず1回だけ返す
- adapterが死んだ場合、in-flight ripは失敗扱いにできる形にする

完了条件:

- adapter単体でcatalog primitiveを呼べる
- adapter単体で1曲downloadし、progress/terminal eventを読める
- 現在の `ripper_host.py` と同等のerror mappingができる

### Phase 2: Go foundation

目的: Go実装の土台を作る。

推奨技術:

- HTTP: 標準 `net/http`
- template: 標準 `html/template`
- static asset: `embed`
- SQLite: `modernc.org/sqlite`（`CGO_ENABLED=0`を維持しやすい）
- WebSocket: `github.com/coder/websocket`
- logging: `log/slog`
- TOML: `github.com/pelletier/go-toml/v2` 候補

作業:

- Go module作成
- `cmd/amd-hub` skeleton
- config loader
- health endpoint
- static/template embedding
- CIで `go test`, `go vet`, buildを実行
- DockerfileにGo build stage追加

完了条件:

- Go binaryが起動する
- `/api/health`が返る
- container image内にPython vendor環境とGo binaryが共存する

### Phase 3: pure domain移植

目的: 最もテストしやすい部分を先にGo化する。

対象:

- `normalize.py`
- `library_scan.py`
- `dedup.py`
- `config.py`
- `events.py`
- `state.py`のうちprocess-local state

作業:

- Python fixtureをJSON/golden test化
- Goのtable-driven testを作る
- multi-root / degraded root / symlink非resolve挙動を再現
- audio拡張子と `.part`除外を再現
- loose/strict artist scopeを再現

完了条件:

- Python版と同一fixtureで完全に同じhit/miss
- `skip_reason`に入れるresolved pathが同じ
- scanがlibrary rootをresolveしない

### Phase 4: JobStore移植

目的: 既存SQLite DBをそのまま使えるようにする。

対象:

- `JOB_TABLE_SQL`
- partial unique index
- status index
- `ALTER TABLE` migration
- busy timeout / WAL / synchronous
- `create_batch`
- `claim_next`
- `mark`
- `recover_interrupted`
- stats/count/history/window/export
- batch operation

重要な方針:

- **schema互換を維持する**
- 既存queue DBをmigrationなしまたは最小migrationで開けるようにする
- timestamp formatも現行互換にする
- state machineの非法遷移を同じにする

完了条件:

- Python版が作ったfixture DBをGo版が開ける
- Go版が作ったrowをPython版が読める
- dedupe index衝突の扱いが同じ
- active queue window/history/statsが同じ

### Phase 5: wrapper subsystem移植

目的: 最大の運用リスクを独立して検証する。

対象:

- `WrapperSupervisor`
- wrapper process起動/停止/restart
- login / 2FA file flow
- output pump / secret scrub
- readiness観測
- failure taxonomy
- crash backoff
- port選定
- multi-lane
- lane router / affinity
- `/m3u8`, `/key`, `/lyrics` proxy

作業:

- fake wrapper executableを作る
- port conflict/child exit/no account/2FA wait/fatal textの異常系をtest化
- routerのper-track affinity testを作る
- reverse proxyのbody streaming/header扱いを確認

完了条件:

- fake wrapperで主要異常系が再現できる
- 実wrapper 1 laneでlogin/start/status/restartできる
- multi-laneでtrack affinityが保たれる

### Phase 6: vendor client + Go resolver移植

目的: Go hubがcatalog展開とdownload実行をできるようにする。

作業:

- adapter clientをGo実装
- timeout/retry/adapter unavailable errorを定義
- `vendor.py`相当のURL parseをGo化
- `resolver.py`をGo化
- paginationとmetadata必須field validationを再現
- `Leaf` modelをGo struct化
- music video分岐を実装

完了条件:

- fake adapterでalbum/playlist/artist/songのexpandができる
- 実adapterで1 albumをexpandできる
- resolver errorが現行と同じ意味で表示できる

### Phase 7: scheduler移植

目的: queue実行系をGoへ移す。

対象:

- worker pool
- `rip_concurrency`
- claim loop
- park原因の判定
- filesystem dedup
- wrapper readiness guard
- progress routing/coalescing
- legacy codec retry
- notification webhook
- graceful drain
- shutdown時recover

設計メモ:

- goroutine数は設定値に一致させる
- cancellationはjob単位で伝えるが、現行以上に強引なkillはしない
- progress writeは現行どおりcoalesceする
- adapter失敗とwrapper失敗を区別する
- `running` row recoverはboot時に行う

完了条件:

- fake vendor adapterでqueue drainできる
- wrapper停止時にparkする
- wrapper復帰後に再開する
- shutdown時にin-flight完了またはtimeoutまで待つ

### Phase 8: HTTP API/UI移植

目的: ユーザー操作面を揃える。

対象:

- 44 endpoint
- WebSocket `/api/jobs/ws`
- login/logout/session
- queue page
- library page
- duplicates report
- wrapper/lane操作
- stats/progress dashboard
- export/retry/cancel/delete/requeue

方針:

- user-end frontendは丸ごと書き換えてよい。Jinja/現行CSS/現行DOM互換には縛られない
- 推奨はVite + Vue + TypeScriptのSPAで、build成果物をGo binaryへembedする
- API response shapeは移行期間の比較容易さのため現行互換を優先するが、新frontendに合わせた整理は許容する
- server-side rendering構造の維持は不要

完了条件:

- browserで現行同等の操作ができる
- API contract testが通る
- large queueでもpageが重くなりすぎない

### Phase 9: Docker/compose移行

目的: 実運用できる形にする。

作業:

- Go binary build stage追加
- frontend build stageを追加し、Vite/Vue成果物をGo binaryまたはruntime imageへ同梱
- Python adapterとAppleMusicDecrypt runtimeを維持
- wrapper buildは現行維持
- one container / one entrypointのまま、Go binaryがadapter child processを起動・監視する形へ切替
- `AMD_*` envの互換性確認
- `compose.yaml`更新
- healthcheck/start_period調整
- first boot時間を再測定

完了条件:

- `docker compose up -d --build`で起動
- 初回loginからdownloadまで通る
- restart/stopが現行同等

### Phase 10: salmon切替

手順:

1. salmonで現行DBと `.env` をbackup
2. 現行amdl_extendを停止
3. 同じDBのcopyでGo版を起動
4. queue画面/stats/historyが見えることを確認
5. library scan結果を確認
6. test album 1件をenqueue
7. 既存曲がskipされることを確認
8. 新規1曲をdownloadして音/tag/pathを確認
9. 問題なければ本番DBで切替

禁止事項:

- Python版とGo版を同時に同じDBへ書かせない
- 同じlibraryへ同時downloadさせない

---

## 5. module mapping

| 現行Python | Go側 |
|---|---|
| `config.py` | `internal/config` |
| `auth.py`, `api/auth.py` | `internal/auth` |
| `events.py` | `internal/events` |
| `jobs.py` | `internal/jobs` |
| `library_scan.py` | `internal/library` |
| `normalize.py` | `internal/library/normalize.go` |
| `dedup.py` | `internal/library/dedup.go` |
| `library_cache.py` | `internal/library/cache.go` |
| `scheduler.py` | `internal/scheduler` |
| `state.py` | `internal/app/state.go` |
| `wrapper_supervisor.py` | `internal/wrapper/supervisor.go` |
| `wrapper_pool.py` | `internal/wrapper/pool.go` |
| `wrapper_router.py` | `internal/wrapper/router.go` |
| `resolver.py` | `internal/catalog/resolver.go` |
| `ripper_host.py` | `internal/vendorclient` + Python adapter |
| `vendor.py` | `internal/catalog/url.go` |
| `api/*.py` | `internal/api` |
| `app.py` | `cmd/amd-hub`, `internal/app` |

---

## 6. API/protocol設計メモ

### 6.1 adapter rip request

```json
{
  "adam_id": "123",
  "title": "track",
  "album_name": "album",
  "artist_name": "artist",
  "codec": "alac",
  "language": "ja",
  "url": "https://music.apple.com/jp/song/.../123",
  "storefront": "jp",
  "is_music_video": false,
  "duration_ms": 123456,
  "force": false
}
```

### 6.2 adapter terminal status

最低限必要なstatus:

- `done`
- `already_exists`
- `failed`
- `cancelled`（現行で実際に使えるかは要確認）

errorはupstream messageを保持しつつ、hub側でoperation向け文言へ変換する。

### 6.3 adapter failure semantics

adapter processが死んだ場合:

- そのadapter上のin-flight ripは全部失敗または不明
- Go schedulerは対象jobをretry可能なfailedにする
- adapterはbackoff付きで再起動
- wrapperが生きていてもdownloadはparkしない。vendor unavailableとして明示する

---

## 7. 既存test資産の扱い

23k行のPython testは非常に有用だが、全部を移植する必要はない。

分類:

| 種類 | 扱い |
|---|---|
| normalize/dedup/library scan | golden testへ変換して最優先移植 |
| job store/state machine | SQLite fixtureとoperation testへ変換 |
| API contract | HTTP black-box testへ変換 |
| wrapper failure taxonomy | fake wrapper testへ変換 |
| scheduler timing/park | 主要pathのみGo testへ移植 |
| FastAPI/Jinja/python import依存 | 移植しない |
| deployment assertion | Dockerfile/composeを読むGo版またはCI scriptへ置換 |

---

## 8. 主要risk

| risk | 内容 | 対策 |
|---|---|---|
| adapter protocolが太くなりすぎる | Python側に業務logicが残る | catalog primitiveは薄くし、resolverはGoへ置く |
| adapterが薄すぎる | upstream内部知識がGo側へ漏れる | `Ripper`/`Task`/creart関連はadapter内に閉じる |
| wrapper supervisor移植ミス | download不能やdevice slot消費 | fake wrapper異常系を先に作る |
| SQLite互換ミス | queue破壊 | schema固定とcopy DB検証 |
| scheduler timing差 | queue停止や二重実行 | contract testとstate machine先行 |
| template移行漏れ | UI操作喪失 | endpoint操作matrixを作る |
| upstream更新 | adapterだけ壊れる | adapter境界testをCI化 |

---

## 9. open questions

1. **Python adapterを「upstream実行のための接着層」として許容するか。** → 許容。adapter実装は承認済み。
2. **既存SQLite queue DBを引き継ぐことを必須にするか。** 推奨はschema互換で引き継ぐ。未決。
3. **Web UIは現行デザイン/APIをほぼそのまま再現するか。** → 再現不要。frontendは丸ごと書き換えてよく、Vite/Vue等を使ってよい。
4. **wrapper lane運用は現行の自前supervisor/routerを忠実移植するか。** それとも別dependencyのwrapper-managerを検討してよいか。基本計画は自前移植。未決。
5. **adapterを同じcontainer内child processにするか、別containerにするか。** → 最終的にはDockerで丸ごと動かす。推奨どおり同container child processとする。

---

## 10. 最初の実施単位

review通過後の最初の作業は次がよい。

1. Phase 0: contract整理
2. Phase 1: Python vendor adapter設計・実装
3. Phase 2: Go foundation
4. Phase 3: normalize/library scan/dedup移植

この順なら、いきなりwrapperやschedulerの高risk部分へ入らずに、Go化の土台と境界を確実に作れる。

---

## 11. 補足: AMDL-Web既存Go実装について

調査中に `AMDL-Web/apple-music-downloader` / `amcore-go` / `wrapper-manager` を見つけた。これらはAppleMusicDecrypt相当機能までGo化しているが、今回のscopeでは **AppleMusicDecryptはrewriteしない**ため、採用前提にはしない。

ただし参考にはなる。

- Goでqueue/download pipelineを持つ設計例
- pure Go SQLite/HTTP/SSE構成
- wrapper-managerの運用例
- Go側でのprocess管理例

特に `wrapper-manager` は、将来「自前wrapper supervisorを維持したくない」となった場合の代替候補にはなる。ただし本計画のbaselineにはしない。
