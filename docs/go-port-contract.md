# Go移植 contract v1

Status: superseded historical baseline  
Date: 2026-12-05

> Superseded by the amcore-hiro-ts migration: codec fallback, music-video support and the Python vendor adapter contract described below are no longer supported behavior. This document is retained only as migration history and is not the current deployment contract.

この文書は、現行Python hubのうち **Go版が再現しなければならない挙動**を固定する。対象はamdl_extend固有の `hub/` だけで、`AppleMusicDecrypt` と `wrapper` 自体の内部実装は対象外。vendor adapter protocolはPR #3で実装済みのものを起点にする。

この文書は設計願望ではなく現行挙動の記録である。Go移植中に意図的に変える場合は、ここへ先に差分を書く。

---

## 1. 全体不変条件

1. 永続化するのは `job` queueだけ。libraryの内容はDBに複製せず、毎回filesystemを見る。
2. active dedupeは `(adam_id, codec)`。`language`, `force`, `is_music_video` はdedupe keyに入らない。
3. `force` は同時実行を2件作る理由にはならない。execution時の再download判断だけに使う。
4. batch identityは `job.url`（Python名 `parent_url`）。`parent_id`は現行では使われない。
5. queue順は `id`昇順。`created_at`や`started_at`で並べ替えない。
6. `running` rowはungraceful停止後にboot時recoverする。放置しない。
7. wrapper API `12340`はloopback専用で公開しない。hub公開面は`8080`。
8. Apple credentialはimage/env/DB/logへ保存しない。wrapper login childのargvにだけ一時的に出る。
9. upstream clientのCWD/creart/task管理はPython adapter内に閉じ込める。Go側へ漏らさない。
10. API認証はsingle shared password + signed cookie。`/api/health`とlogin導線以外はsession必須。

---

## 2. HTTP surface

### 2.1 共通contract

- JSON errorは `{"detail": string, ...}`。追加keyは machine-readableなものだけ（例: `problem`, `retry_after`）。
- 予期しない `ResolveError`, `SupervisorError`, `RipperHostError` は502で、型名付きのmessageを返す。
- 全responseにsecurity headersを付ける。
  - `X-Content-Type-Options: nosniff`
  - `X-Frame-Options: DENY`
  - `Content-Security-Policy: default-src 'self'; frame-ancestors 'none'; base-uri 'none'; form-action 'self'`
  - `Referrer-Policy: no-referrer`
- static fileは`Cache-Control: no-cache`。
- `/static/app.css`と`/static/app.js`だけlogin画面表示のためpublic。他のstaticはsession必須。

### 2.2 認証・ページ

| method/path | auth | contract |
|---|---|---|
| `GET /api/health` | open | `{"status":"ok"}` だけ。状態を漏らさない。 |
| `POST /api/auth/login` | open | JSONまたはformの`password`。成功時 `{"authenticated":true}` とsigned cookie。失敗は同じmessageの401。rate limit時429 + `Retry-After` + `retry_after`。 |
| `POST /api/auth/logout` | required | session generationを進めて全sessionを失効させ、`{"authenticated":false}`。cookie削除は revocationではなくtidiness。 |
| `GET /api/auth/session` | required | `{"authenticated":true}`。 |
| `GET /login` | open | login HTML。 |
| `POST /login` | open | no-JS login form。成功303 `/`、失敗303 `/login?error=1`、rate limit時`retry` query。 |
| `POST /logout` | cookieがあれば | live sessionがある場合だけgenerationを進め、303 `/login`。cookie無しではgenerationを進めない。 |
| `GET /` / `GET /queue` | browser session | queue HTML。未認証は303 `/login`。 |

session cookie:

- nameは`hub.auth.COOKIE_NAME`の単一定義。
- `HttpOnly`, `SameSite=Lax`, `Path=/`。
- `Secure`はrequestがTLSの時だけ。
- tokenにはgenerationを含め、logout時のgeneration bumpで全tokenを無効化する。
- tokenは発行から12時間（43200秒）で期限切れにし、cookieの`Max-Age`も同じ値にする。
- rate limit keyはASGI peer address。`X-Forwarded-For`は読まない。

### 2.3 queue/job API

| method/path | contract |
|---|---|
| `POST /api/jobs` | body `{urls[], codec, language?, force?}`。`urls`は1回最大500件、bodyは128KiBまで。超過時は413。各URLを独立にexpandし、1件の失敗で他URLを捨てない。応答は `{created[], skipped[], deduplicated[], rejected[], problems?}`。`skipped`はenqueue時点では常に空。問題があり一部でもqueuedなら200、何もqueuedできず問題があるなら400で最初の`detail`/`url`を添える。 |
| `GET /api/jobs` | 通常はbounded queue window: `{jobs[], history_has_more, history_before_id, counts, active_has_more, active_after_id}`。`status`または`parent`指定時はunbounded list `{jobs[]}`。 |
| `GET /api/jobs/active` | active rowのid cursor page `{jobs[], has_more, after_id}`。limitは1..5000。 |
| `GET /api/jobs/counts` | `{counts}`。countsにはstatus別件数と`total`。 |
| `GET /api/jobs/history` | terminal rowのolder page `{jobs[], has_more, before_id}`。limit 1..500、default 100。 |
| `GET /api/jobs/lookup?ids=` | 指定idだけhydrate `{jobs[]}`。ids最大500。 |
| `GET /api/jobs/{id}` | 1件。無ければ404。 |
| `DELETE /api/jobs/{id}` | `running`は409。それ以外は現行実装ではstatusに関わらず`cancelled`にする。応答は更新後job。queued以外のterminal rowを再マークできる点は現行の緩さなので、Go移植時に狭めるなら deliberate changeとして記録する。 |
| `POST /api/jobs/{id}/retry` | terminal rowを`queued`に戻す。active rowは409。`error`はclearせず、次回claim時にclearされる。 |
| `POST /api/jobs/pause` | in-memory queue pause。`{"paused":true}`を返し`queue-control` frameをpublish。 |
| `POST /api/jobs/resume` | 同上`{"paused":false}`。 |
| `POST /api/jobs/requeue` | body `{scope:"failed"\|"unfinished", parent_url?}`。`{requeued[], refused[]}`。dedupe slot占有で入れなかったrowは`refused`に必ず出す。 |
| `POST /api/jobs/cancel` | body `{"parent_url":...}`必須。そのbatchのqueued/waitingをcancel。`{cancelled[], refused[]}`。runningは`refused`。未知groupなら両方空で200。 |
| `DELETE /api/jobs/finished?parent_url=` | terminal rowを削除。`{"deleted":n,"ids":[]}`。runningは残る。削除idのleaf registry entryを忘れ、`deleted` frameをpublish。 |
| `DELETE /api/jobs/pending` | queued/waiting rowを削除。runningは残る。応答と副作用はfinishedと同じ。 |
| `GET /api/jobs/export?kind=&format=` | `kind=queue\|history`, `format=csv\|json`。queueはactive id ASC、historyはterminal id DESC。CSVはBOM+UTF-8、RFC4180 quoting、attachment。 |

job JSON shapeは`Job` dataclassの`asdict`に`estimated_bytes`を加えたもの。`force`はbool。`is_music_video`は永続化されていないので **返さない**。

### 2.4 stats/library API

| method/path | contract |
|---|---|
| `GET /api/stats` | `{counts, throughput, per_minute, pool, lanes, disk, library}`。throughputは`done_1m/5m/15m`, `processed_1m/5m`。per_minuteはzero-filledな30分series。`pool={ripping,limit}`。`lanes={running,total}`。diskは`statvfs`、失敗時null。libraryはcached scanだけを見てwalkを起こさない。 |
| `GET /api/library/albums?q=` | `{roots[], degraded_roots[], per_root[], total_albums, search, albums[], artists[]}`。album entryは`{name,artist,root,relpath,path,tracks}`。 |
| `GET /api/library/artists?q=` | `{"artists":[]}`。 |
| `POST /api/library/scan` | cacheをforce refreshし、`{roots,degraded_roots,per_root,albums}`。 |
| `GET /api/library/duplicates` | `{roots,degraded_roots,warning,candidate_count,candidates[]}`。candidateは`{album_name,track_name,normalized_album,normalized_track,directories[],directory_count}`。read-onlyで削除しない。 |

### 2.5 wrapper API

endpoint一覧:

- `POST /api/wrapper/start|stop|restart`
- `POST /api/wrapper/login`
- `POST /api/wrapper/login/2fa`
- `GET /api/status`
- `GET /api/wrapper/lanes`
- `POST /api/wrapper/lanes/{index}/start|stop|restart`
- `POST /api/wrapper/lanes/{index}/login`
- `POST /api/wrapper/lanes/{index}/login/2fa`

固定すべき挙動:

- wrapper全体とlane APIは同じ語彙を使う。lane entryには少なくとも running/ready/problem/reason/detail/device id相当の状態が必要。
- `/api/status`はhub側の総合状態で、wrapperが答えるraw `/status`ではない。
- login/2FAはlane 0だけでなく指定laneへ送れる。
- no-accountとready未達を区別する。`problem`はmachine key。
- device-limit/account-disabledはApple側fatalとしてlatchし、自動restart loopにしない。
- login credentialと2FA codeはresponse/logへ出さない。
- wrapper stdout/stderrをstreamへ流す時はsecret scrubが必要。

---

## 3. WebSocket `/api/jobs/ws`

1. cross-origin handshakeは4403でclose。session無効は4401。接続中もwaitごとにsessionを再確認し、無効になった場合はreason `authentication expired`で4401 close。
2. 最初のframeは`kind:"snapshot"`。
3. snapshot keys: `jobs`, `history_has_more`, `history_before_id`, `counts`, `queue_paused`, `log`。
4. live frameは1 channel `jobs`から順序付きで流す。job eventとwrapper logを別channelにしない。
5. heartbeatは`{"kind":"heartbeat"}`。固定tickerではなく、eventが20秒無かった時だけ送る。messageごとにidle waitをrestartするので、busy streamではheartbeatが出ないことがある。
6. subscriber backlog超過は1013 `event backlog exceeded`でclose。
7. reconnect後はsnapshotが正であり、broker backlog replayでstateを再構築しない。

主要frame kind:

- `snapshot`
- `batch` — `{url,created[],deduplicated[]}`。per-URLであり、request全体の累計ではない。
- `job` — 更新後job rowを載せる。
- `deleted` — `{ids[]}`。
- `queue-control` — `{paused:boolean}`。
- `pool` — `{ripping,limit}`。pool occupancyが変わった時だけ送る。
- `log` — `{line,seq}`。`seq`はRecentLog内の連番で、reconnect時の重複排除に使う。

---

## 4. JobStore / SQLite contract

### 4.1 schema

`job` columns:

```text
id INTEGER PRIMARY KEY
url TEXT NOT NULL
url_type TEXT NOT NULL       -- song|album|artist|playlist|music-video
adam_id TEXT
title TEXT
codec TEXT NOT NULL
language TEXT
force INTEGER NOT NULL DEFAULT 0
status TEXT NOT NULL
skip_reason TEXT
parent_id INTEGER REFERENCES job(id)
progress REAL
bytes_done INTEGER
bytes_total INTEGER
duration_ms INTEGER
error TEXT
created_at TEXT NOT NULL
started_at TEXT
finished_at TEXT
```

indexes:

```sql
CREATE UNIQUE INDEX IF NOT EXISTS job_active_dedupe
  ON job(adam_id, codec)
  WHERE status IN ('queued', 'waiting', 'running');

CREATE INDEX IF NOT EXISTS job_status ON job(status, id);
```

connection pragmas:

- `busy_timeout = 5000`
- `foreign_keys = ON`
- `journal_mode = WAL`
- `synchronous = NORMAL`
- Python側はautocommit相当。Goでもトランザクション境界を明示し、dedup failure後にconnectionを poisonしないこと。

`duration_ms`は既存DBへの`ALTER TABLE ADD COLUMN` migrationを維持する。

### 4.2 status vocabulary

- active: `queued`, `waiting`, `running`
- terminal: `done`, `failed`, `skipped`, `cancelled`

`waiting`は「wrapper/token待ちでparked」で、dedupe slotを保持する。terminalはslotを解放する。

### 4.3 state transition

固定ルール:

- `claim_next`は最古の`queued`を1 statementで`running`にする。read-then-writeにしない。
- `claim_next`は`started_at`を書き、`error`をclearする。
- terminal -> activeは禁止。唯一の復帰は`queued`へのrequeue/retry。
- `mark`で`finished_at`はstatusから導出する。terminalならnow、activeならNULL。
- `mark`が書ける追加fieldは`progress,bytes_done,bytes_total,skip_reason,error`だけ。
- late progressでterminal rowをactiveへ戻してはいけない。遷移違反としてdropする。
- `resume_waiting`は全`waiting`を`queued`に戻す。errorは残す。
- `switch_codec`は`running` rowだけを別codecの`queued`へ戻す。fallback用。started/progress/errorをclearする。
- `recover_interrupted`はungraceful停止で残った`running`を`waiting`に戻し、`started_at`をclearする。

### 4.4 create/dedupe

- `create_batch`はinsertを試し、partial unique indexの`IntegrityError`でdedupe判定する。SELECT-firstしない。
- dedupe衝突時は新rowを作らず、holder active job idを`deduplicated`へ入れる。
- holder lookupはindex predicateと同じ `status IN ('queued','waiting','running')` を使い、finished rowではなく現役holderを返す。
- `adam_id`または`codec`が空白ならinsertしない。NULL/空白keyはdedupe不能なので拒否。
- batchはall-or-nothingではない。途中のleafで拒否されても、それまでに入ったrowは残し、`BatchRefused`相当でcreated/deduplicated/rejectedを正確に返す。
- 同一batch内で同じkeyが2回出た場合、2件目は1件目へfoldする。

### 4.5 reads/windows/stats

- active queue windowは最古500件。`active_after_id`/`active_has_more`を返す。
- terminal windowは最新100件。`history_before_id`/`history_has_more`を返す。
- active pageはid昇順、history pageはid降順のcursor pagination。
- countsはSQL `GROUP BY status`で全tableを数える。
- statsのrateはclient frameではなく`finished_at`から計算する。`done`と`processed(done+skipped+failed)`を分ける。
- per-minute seriesはUTC `YYYY-MM-DDTHH:MM` keyで30分zero-filled。

### 4.6 timestamps/display補助

- `created_at`などはUTC offset付き、millisecond precision。browser `new Date()`がparseできる形式。
- `duration_ms`はapproximate size表示専用。dedup/download判断に使わない。
- estimated rate: ALAC 120k B/s、AAC/legacy 32k B/s、Atmos/AC3/EC3 96k B/s。codec文字列はsubstring判定。

---

## 5. normalize / library scan / dedup contract

### 5.1 normalize

Goへ移植する前にPython fixtureからgolden testを作る。少なくとも以下を固定する。

- Unicode/case folding、空白整理、記号/装飾の扱い。
- track prefix strippingはtitle/artist側で有効。strict dedupでは両artist値にもprefix strippingありの`normalize()`を使い、例えば`429 & nyankobrq`と`& nyankobrq`を一致させる。
- album keyは`normalize(name, strip_track_prefix=False)`。
- `normalize`は非冪等。二度適用するとkeyが変わりうるので、scan保存済みkeyを再度normalizeしない。
- audio extension判定と`.part` leftover除外。

### 5.2 library scan

- filesystemが唯一の真実。永続indexを作らない。
- rootはresolveしない。ユーザーが渡したpath spellingを保持する。
- unreadable rootは失敗で全体を止めず、`degraded`として positional slotを残す。
- rootがaudio fileを直接持つ場合、そのroot自体はalbum scopeとして`albums`には出るが、`by_name`には入れない。
- 「directoryが直接audio fileを持つ」ものをalbum scopeとする。tagは読まない。
- artistはdirectory構造からbest effortで導出し、unknownは`None`。
- `AlbumDir`: `{root_index,relpath,name,artist,track_keys,track_names,track_display}`。
- `LibraryScan`: `{roots,reachable,albums,by_name}`。`degraded`と`per_root`は導出。
- scan cacheはmemory内だけ。queue critical pathや5秒stats pollが新規walkを起こさない。ただしschedulerの各`run_pool` passでは、最初にdedupが必要なjobでfresh walkを1回行い、そのpass内のworkerだけで共有する。passを超えて持ち越さない。

### 5.3 dedup

- `find_duplicate`はpure function。cache/DB/filesystem readを持たない。
- 入力は`LibraryScan`、album名、artist名、rendered file name（`render_song_filename(leaf)`の結果）だけ。`leaf.title`は渡さない。
- loose scope: normalized album + rendered file name一致でcandidate。
- strict scope: 加えてnormalized artist一致必須。artist unknownはmatchしない。
- skip decisionはenqueue時ではなくexecution時。queued中にfileが消える可能性があるため。
- execution時の`track_title`は`Leaf.title`ではなく、upstream filename templateをrenderした出力file basename。`normalize`非冪等なのでここを取り違えると重複判定が変わる。
- music videoはhub側filesystem dedupの対象外。album scopeが無いためで、upstreamの既存final path short-circuitに委ねる。
- `skip_reason`にはevidenceとなるresolved pathをroot付きで残す。bare relpathだけにしない。
- force時はfilesystem dedupをバイパスしても、active dedupe indexはバイパスしない。

---

## 6. resolver/catalog contract

vendor adapter実装済みendpointを使う。Go側責務とadapter側責務を分ける。

### 6.1 Go側が持つ

- Apple Music URL parse/validation
- `music.apple.com`/`itunes.apple.com`以外の拒否、https必須
- storefront/language/codec引き回し
- song/album/playlist/artist/music-video expand
- pagination
- Leaf生成と必須field validation
- `parent_type_for`
- music video判定

### 6.2 Python adapterが持つ

- upstream `WebAPI` method呼び出し
- upstream object/JSONのpass-through
- rip実行、progress/terminal event、cancel
- filename render
- `stream_kind`
- wrapper statusのpass-through

### 6.3 adapter HTTP contract（実装済み）

- `GET /health` → `{ok, active_rips, region_language}`
- `GET /v1/region-language` → `{language}`
- `GET /v1/wrapper-status` → upstream wrapper statusのJSON pass-through
- `GET /v1/stream-kind/{adam_id}` → `{kind}`
- `POST /v1/catalog/real-url` body `{url}` → `{url}`
- `POST /v1/catalog/song-info` body `{song_id,storefront,lang}` → upstream object JSON
- `POST /v1/catalog/album-info` body `{album_id,storefront,lang}` → upstream object JSON
- `POST /v1/catalog/album-tracks` body `{album_id,storefront,lang,offset?}` → upstream object JSON
- `POST /v1/catalog/playlist-info-tracks` body `{playlist_id,storefront,lang}` → upstream object JSON
- `POST /v1/catalog/playlist-tracks` body `{playlist_id,storefront,lang,offset?}` → upstream object JSON
- `POST /v1/catalog/artist-albums` body `{artist_id,storefront,lang,offset?}` → upstream object JSON
- `POST /v1/render-song-filename` body `RipRequest + {track_number}` → `{filename}`
- `POST /v1/rips` body `RipRequest` → 202 `{rip_id}`。active duplicate `adam_id`は409。
- `GET /v1/rips/{rip_id}` → `{rip_id,adam_id,finished,last_event}`
- `GET /v1/rips/{rip_id}/events` → `application/x-ndjson`。history replay後にlive eventを流し、terminalでclose。
- `POST /v1/rips/{rip_id}/cancel` → `{cancelled,finished}`

`RipRequest` shape:

```json
{
  "adam_id": "...",
  "title": "...",
  "album_name": "...",
  "artist_name": "...",
  "codec": "alac",
  "language": "ja",
  "url": "https://music.apple.com/...",
  "storefront": "jp",
  "is_music_video": false,
  "duration_ms": 123456,
  "force": false
}
```

required fieldsは`adam_id,title,album_name,artist_name,codec,language,url,storefront`。`is_music_video=false`, `duration_ms=null`, `force=false`がdefault。extra fieldは拒否する。

NDJSON event shape:

```json
{"type":"progress","rip_id":"...","adam_id":"...","bytes_done":1,"bytes_total":2,"fraction":0.5}
{"type":"terminal","rip_id":"...","adam_id":"...","status":"done"}
{"type":"terminal","rip_id":"...","adam_id":"...","status":"failed","error":"..."}
```

progress historyはlatestだけを保持し、terminal historyは保持する。terminal statusは`done|already_exists|failed|cancelled`。

security/semantics already fixed:

- real-urlはApple hostのhttpsだけ。redirectは1 hopずつ検証し、off-hostへfollowしない。
- 非loopback TCP bindではBearer token必須。
- Unix socketは0600相当で事前bindし、SIGTERM/通常終了時にclose/unlinkする。
- NDJSON eventは`progress`と`terminal`。terminal statusは`done|already_exists|failed|cancelled`。
- duplicate active adam_idは409。
- finished record retentionはbounded。

---

## 7. scheduler contract

Go版が再現すべき状態遷移:

1. queue pauseまたはapp stoppingなら新規claimしない。already claimedなjobは中断せず完了させる。
2. `rip_concurrency`を超えない。default 4。
3. 最古`queued`をatomic claimする。
4. 実行直前にlibrary scan/dedupする。hitなら`skipped`。
5. 同一`adam_id`が別codec含めてin-flightなら、そのjobはrunせず`queued`へ戻す。upstream task tableが`adam_id`単位なので2 codec同時実行すると後発が誤って`done`に見える。
6. wrapperがserve不能ならjobをfailさせず`waiting`にparkする。in-flight中にwrapperが落ちた場合も同じ。
7. park reasonは`no-account|unavailable|unreachable|fatal`。wrapperのobservable stateで決め、error文字列には依存しない。`fatal`はApple側conditionが必要。
8. wrapper復帰/login成功で`waiting`を`queued`へ戻す。復帰判定は2秒stableであること。
9. legacy-onlyと判定できたら一度だけ`aac-legacy`へcodec fallbackする。`stream_kind == "legacy"`の観測が必須で、marker textだけでは決めない。
10. progressは`adam_id`でjobへrouteする。track名を欠いたreadingだけsingle-worker fallbackとして`current_job`相当を使ってよい。
11. progress writeはcoalesceする。terminal writeは必ず行う。現行はfraction変化が1%未満かつ前回writeから0.5秒未満のreadingをsuppressする。
12. queueが空ならwrapper readinessをprobeしない。queued/waitingがある時だけ必要なprobeを行う。
13. shutdown時はin-flight完了を待つdrainを行う。現行上限300秒。drain timeoutでworkerをcancelした場合、そのjobは`cancelled`として終了し、boot-time interrupted recoveryや自動retryの対象にしない。boot recoveryはprocess interruption後に`running`のまま残ったrowだけを対象にする。
14. queue drain時のnotification webhookは任意。URLが空なら送らない。payloadは`{"event":"queue-idle","queue":counts}`で、timeout 5秒・1 retryまで。失敗はjob failureにしない。
15. adapter unavailableとwrapper unavailableを区別する。adapter unavailableをwrapper parkと混同しない。
16. restart後にleaf metadataが無いjobはparent URLを再expandする。`(parent_url, codec, language)`をkeyに expansionをcacheし、同一parentのconcurrent walkは1回にjoinする。失敗はcacheしない。

---

## 8. wrapper subsystem contract

固定すべき語彙:

- observation: `serving`, `no-account`, `down`, `unreachable`, `fatal`
- API machine key: `reason`
- user-facing parked message: scheduler側message

固定すべき挙動:

- wrapper readinessはlog signalと`/status`の両方を正しく扱う。device-limited laneは短時間`/status`を答えてもready扱いしない。
- `Device limit reached`は`device-limit`。
- `has been disabled` / `has been locked`は`account-disabled`。
- fatal latch後の自動再起動はしない。explicit start/retryだけ1回試す。
- lane数>1ではclientが見るportはrouter。lane iは`wrapper_port+1+i`。
- lane 0以外は永続化されたdevice id overrideを使う。login childにも同じoverrideを渡す。
- `/m3u8`, `/key`, `/lyrics`は同じtrackを同じlaneへaffinity routingする。
- lane router `/status`はlite-shapedで、wrapper-managerと誤認させるfieldを返さない。
- `AMD_RIP_CONCURRENCY`はhubのworker数。lane数を自動で掛けない。
- `AMD_M3U8_CONCURRENCY=0`はauto `max(2, AMD_WRAPPER_LANES)`。有効値1..16。
- port conflict/child exit/no account/2FA wait/fatal log/secret scrubはfake wrapper testにする。

---

## 9. process / deployment contract

- 最終形もone container / one entrypoint。
- Go binaryがPython vendor adapter child processを起動・監視する。
- adapterはUnix socket優先。外部公開しない。
- wrapper buildは現行C/C++ pipelineを維持する。
- `PYTHONPATH=/app/hub`相当、vendor checkout layout、`config.toml`位置はadapter lifecycleの前提。
- adapter crash時はin-flight ripを失敗またはunknownとしてretry可能にし、backoff付きで再起動する。
- Go版とPython版を同じDB/libraryに同時実行しない。

---

## 10. frontend acceptance operations

frontend自体はVite/Vue等へ丸ごと置き換えてよいが、操作面は以下を失わない。

1. login/logout
2. Apple Music URL paste enqueue
3. codec/language/force指定
4. queue pause/resume
5. active queue表示とlarge queueのincremental load
6. terminal history pagination
7. job retry/cancel/delete
8. batch cancel
9. finished/pending bulk delete
10. queue/history export CSV/JSON
11. wrapper login/2FA/start/stop/restart
12. multi-lane表示とlane個別操作
13. library album/artist search
14. manual library rescan
15. duplicate candidate表示
16. progress dashboard、disk free、lane状態、ETA/throughput表示
17. websocket切断後のsnapshot復帰
18. no-JS loginだけは維持するか、 deliberate decisionとして記録する

---

## 11. golden fixture / contract testの抽出順

1. `normalize` key cases。特に非冪等case、feat表記、数字prefix、Unicode/casefold。
2. `scan_roots` fixture。multi-root、degraded root、root直属file、symlink spelling、`.part`、empty root。
3. `dedup.find_duplicate` fixture。loose/strict、artist unknown、album名prefix保持、path evidence。
4. SQLite schema fixture。既存DBをopen、`duration_ms` migration、index presence/predicate、WAL/synchronous。
5. JobStore operation fixture。concurrent claim、dedupe fold、BatchRefused、late progress guard、requeue refusal、recover interrupted。
6. queue API black-box fixture。endpointごとのstatus/keys/error shape。
7. WebSocket fixture。snapshot frame、auth close codes、batch/job/deleted/queue-control frame。
8. fake adapter fixture。catalog pagination、rip progress/terminal、already_exists、cancel、adapter死亡。
9. fake wrapper fixture。readiness、fatal taxonomy、2FA、lane affinity、port conflict、log scrub。
10. scheduler fixture。park/resume、dedup skip、legacy fallback、progress coalescing、graceful drain。

---

## 12. Go移植時の非互換を許す場所

- HTML/CSS/DOM構造
- template engine
- frontend build pipeline
- Python固有のimport/monkeypatch/test実装

## 13. 原則として維持する場所

- SQLite schemaとstate machine
- dedupe semantics
- API操作の意味論と安全側status code
- auth/session/security boundary
- wrapper failure taxonomy
- queue/window/paginationのscale挙動
- skip/error evidenceの可観測性
- adapter protocolの薄さ

---

## 14. module別 porting checklist

### Phase 3 pure domain

- [x] normalize golden tests
- [x] scan_roots golden tests
- [x] dedup golden tests
- [x] config loader validation
- [x] event broker/backlog semantics

### Phase 4 JobStore

- [x] schema DDL/index/pragmas互換
- [x] existing DB open/migration
- [x] create/dedupe/fold
- [x] atomic concurrent claim
- [x] transition guard
- [x] queue/history/window/stats/export

### Phase 5 wrapper

- [x] fake wrapper harness
- [x] supervisor lifecycle
- [x] failure taxonomy/latch
- [x] login/2FA secret handling
- [x] multi-lane identity/ports
- [x] router affinity/readiness

### Phase 6 resolver/vendor client

- [x] adapter client timeout/error taxonomy（長時間streamはclient timeoutを置かずcontextで制御）
- [x] URL validation/SSRF guard
- [x] expand song/album/playlist/artist/music-video
- [x] pagination/Leaf validation
- [x] progress/terminal event mapping

### Phase 7 scheduler

- [x] worker pool/pause/stopping
- [x] execution-time dedup
- [x] park/resume
- [x] codec fallback
- [x] progress coalescing
- [x] drain/recover/notify（boot-time recovery本体はJobStore、配線はAPI compositionで行う）

### Phase 7.5 adapter process boundary

- [x] Unix socket transportとbearer authを持つadapter client
- [x] Python adapter child processの起動/停止/crash restart/backoff/log secret scrub

### Phase 8 API/frontend

- [x] auth/session/rate limit
- [ ] endpoint contract
- [ ] websocket contract
- [ ] Vue frontend build/embed
- [ ] browser acceptance operations
