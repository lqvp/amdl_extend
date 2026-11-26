# 上流ピンの根拠

このリポジトリは上流の2つのツリーをビルド時に clone する。どちらも `Dockerfile` の `ARG` が唯一の
ピンで、サブモジュールではない。この文書は、ピンがなぜ今の値なのかと、次に動かしてよい条件を
記録する。

## 1. ピンと上流の既定枝

`VENDOR_COMMIT=e1fc954b1dcbe300e2f731e8dc42899d050f22e2`、
`WRAPPER_COMMIT=c61dea9a09627300818a026879565a213be54b73` (`grep -nE '^ARG (VENDOR|WRAPPER)_COMMIT=' Dockerfile`)。
**`master` を「上流の最新」と読むと逆方向に動く。** 2つとも既定枝は `master` でも `main` でもない。

```
$ git ls-remote --symref https://github.com/WorldObservationLog/AppleMusicDecrypt HEAD
ref: refs/heads/v3	HEAD
e1fc954b1dcbe300e2f731e8dc42899d050f22e2	HEAD
$ git ls-remote --symref https://github.com/itouakirai/wrapper HEAD
ref: refs/heads/lite	HEAD
a64a0d43f7c6d664d243e45c7b5e00b0148bcec4	HEAD
```

vendor 側の `master` は 2025-11-09 で止まっている。旧ピンの `8b609df` (2026-09-09) は
`origin/v3` の祖先だが `origin/master` の祖先ではない (`git merge-base --is-ancestor 8b609df
origin/master` が非0で終わる)。`master` にはシームが import する `src/wrapper.py` と
`src/logger.py` が無い (`git ls-tree --name-only origin/master src/wrapper.py src/logger.py` が
空)。だから「master に上げる」は更新ではなく、シームの前提ごと消える後退になる。既定枝を
`git ls-remote --symref` で確かめずに上流を読むと、ここで必ず間違える。wrapper 側の既定は
`lite` で、`main` は `lite` の祖先 (`git merge-base --is-ancestor origin/main origin/lite` が成功)。

## 2. vendor ピンを動かした理由と代価

`8b609df` (2026-09-09) から `e1fc954` (`v3` の tip) へ動いた。旧ピンは既定枝の tip から10コミット
後ろ (`git rev-list --count 8b609df..e1fc954` が `10`)。連れてきたのは依存の変化と MV のスキップ移転。

### 依存: 手で持つ一覧の代価

新しいピンは `pyplayready` と `textual` を要求し `prompt-toolkit` を落とした (両端の
`pyproject.toml` を `git show` して比べると分かる)。`hub/pyproject.toml` は `pyplayready>=0.8.5`、
`textual>=8.2,<9`、`rich>=13.0` を追加して `prompt-toolkit` を削除し、`hub/uv.lock` を再生成している。

`rich` が罠の中心にある。上流の `src/logger.py:8` はモジュールスコープで
`from rich.console import Console` を実行し、その `src/logger.py` はシームが起動時に最初に import
するもの (`ripper_host.py` の `_install_creators` の先頭が `from src.logger import LoggerCreator`)。
ところが上流の `pyproject.toml` は `rich` を一度も名指ししない。`textual` の依存として入るだけ
なので、依存リストの突き合わせでは見つからない。欠けていることを教えるはずの3つの門も通る。

- `uv sync --frozen` は hub の宣言と lock の一致しか見ない。
- `hub/deploy/build_gate.py` は `hub.*` を import し `src.*` を import しないので、イメージは build も boot もする。
- テストも上流を import しないかぎり落ちない。

**最初の症状は、ジョブがキューに入った後の `RipperHost.start()` の `ModuleNotFoundError`。
テストではなく起動が落ちる。** これを赤いテストに戻すために、
`test_deployment.py::test_the_hub_environment_can_import_every_module_the_vendor_imports` が上流の
全 `*.py` を AST で読み、現れた import 名を `find_spec` で存在確認する。名前の比較でなく性質を
assert するのは、`bs4`、`Crypto`、`google.protobuf` のような推移的依存を取りこぼさないため。

### 挙動: 既存 MV のスキップ

`ad4027c` 以降、`MVRipper.rip` は `force_save` を読む (`git show e1fc954:src/mv.py | grep -nE
'force_save =|if not force_save'` が 149 行目の `force_save = bool(flags and flags.force_save)` と
178 行目の `if not force_save and final_path.exists():` を返す)。

旧ピンでは `git show 8b609df:src/mv.py | grep -c force` が 0 を返す。以前の MV 経路は `force` を
無視して常に取り直していた。いまは最終パスにファイルがあれば上流が `logger.already_exist()` を
呼んでスキップする。hub 側は MV のファイルシステム重複判定を持たない (MV は単一のフラットな
`mv.saveDir` に置かれ、比較すべきアルバム範囲が無いため) ので、このスキップは上流の status として
通常の完了になる。ディスクにある MV を再キューしても `force` を付けない限り取り直さない、に変わった。

## 3. wrapper ピンを動かさなかった理由

`WRAPPER_COMMIT` は `c61dea9` のまま。これは `v3.0.0~8`、tip は `a64a0d43` (`v3.0.4`)。
`git rev-parse v3.0.0~8` が `c61dea9...` を、`git describe --tags --contains c61dea9` が `v3.0.0~8` を
返す。`--contains` が要る。ピンより後ろにタグがあるので `git describe --tags c61dea9` は「No tags
can describe」で失敗する (describe は祖先タグしか使わない)。根拠は4つ。

(1) 追跡ペイロードが1バイトも変わらない。 `rootfs/` はピンと tip で同一。変わるのは、ビルドで
コンパイルされる `lite` だけ (`rootfs/system/bin/lite` は上流でも gitignore された生成物)。

```
$ git diff --stat c61dea9 origin/lite -- rootfs          # 出力なし
$ git rev-parse c61dea9:rootfs origin/lite:rootfs        # 7caa6863...(両方同じ)
$ git ls-tree -r --name-only origin/lite rootfs | wc -l          # 101
$ git ls-tree -r --name-only origin/lite rootfs | grep -c '\.so$' # 98
```

101 のうち `.so` は 98 で、残りは `.gitkeep`、`linker64`、`tzdata`。以前このリポジトリの複数箇所が
「101 個の .so」と書いていたのは誤り。追跡ペイロードのデータが変わらないので、再ピンで得るものは無い。

(2) tip はランチャーを消している。 `82d6126` が `wrapper-lite-rootless.c` と CMake の
`BUILD_HOST_LAUNCHERS` を削除し (`git show --stat 82d6126` では 156 行の削除)、ホスト側を Rust に
移した。tip の `CMakeLists.txt` が
`add_executable` するのは `lite` だけで、ランチャーのターゲットは無い。このイメージはその
ランチャーを `wrapper-build` ステージでビルドし、`test -x ./wrapper-lite-rootless` で存在を assert
している。CMake は知らない `-D` を警告するだけで configure を失敗させない (`cmake -S . -B b
-DBUILD_HOST_LAUNCHERS=ON` は `CMake Warning (unused-cli)` を出して終了コード 0)。だから素朴に
上げると `-DBUILD_HOST_LAUNCHERS=ON` は使われないまま configure が通り、NDK を落とし切った後に
`test -x ./wrapper-lite-rootless` で落ちる。その NDK の大きさは
`curl -sIL https://dl.google.com/android/repository/android-ndk-r23b-linux.zip` の `content-length` が
`725122099`、725,122,099 バイト (691.5 MiB)。間違ったピンは高くつく。早くは落ちない。

(3) tip は特権モデルを要求する。 `1098bce` は、root かつ `CAP_SYS_ADMIN` を持つコンテナに
mount + PID namespace の特権サンドボックスを選ばせ (`crates/agent/src/sandbox.rs::prefers_privileged`)、
上流の `compose.yaml` に `cap_add: [SYS_ADMIN]` を足した。この配備は `cap_add` を持たないことが
不変条件で、`test_deployment.py::test_both_security_opts_are_present_and_no_capability_is_added` が
`"cap_add" not in service` を assert する。しかも `compose.yaml` は次の測定を記録している。
`seccomp + cap_add SYS_ADMIN  -> mount proc failed: EPERM   FAILS`。`/proc` の over-mount は可視性の
問題で特権の問題ではない。tip に上げることは、既に効かないと測られている特権モデルを採用することになる。

(4) 動かして得られるものは小さい。 `lite/playback.cpp` の `shared_ptr` リーク修正 (`9c273b9`) と
任意の `--code-timeout`。ピンにはこのフラグが無く、待ち時間は `lite/auth.cpp` の 20×3 秒ループで
60 秒固定。tip では同じループが `g_code_timeout` 秒 (既定 60) になる。リークがこの配備の稼働時間で
効くかは**測っていない**。

**動かさないのは保守的だからではなく、安全だから。** hub が依存する面は2つのピンで変わっていない。
エンドポイントは `/key` と `/webplayback` (ピン `lite/lite_main.cpp:658,660`)、エンベロープは
`{"code":0,"msg":"SUCCESS","data":...}`、2FA は `<base-dir>/2fa.txt` に `"<password><code>"` を書いて
読んだら削除 (ピン `lite/auth.cpp:62,70,100`)、ログイン argv は `--login user:pass --code-from-file
...` (ピン `cmdline.c:45`、`lite_main.cpp:508,516`)。tip も同じ (`crates/agent/src/lite.rs:108-113`)。
tip で変わるのは待ち時間のループだけで、`lite/auth.cpp` のパス・書式・読後の削除はそのまま。シームが
読む面が動いていないので、将来動かすときに `hub/` 側の変更は要らない。

## 4. 再評価のトリガ

意向ではなく、観測できたら再評価する条件として書く。

1. 上流が rootless ランチャーを戻した。 `git ls-tree -r --name-only origin/lite | grep -q
   '^wrapper-lite-rootless.c$'` が成功し、`git grep -n BUILD_HOST_LAUNCHERS origin/lite` が一致を返す。
   両方揃って初めて (2) の障壁が消える。
2. hub が上流の Rust ホスト層を採用し、`wrapper-lite-rootless` をやめた。 `AMD_WRAPPER_BINARY` が
   ランチャーを指さなくなり、`wrapper_supervisor` の「2つの rootfs ランチャー専用」という前提が
   外れたとき。(2) は無関係になり、(3) の特権モデルだけが残る。
3. `playback.cpp` のリークが長時間運用で効くと測れた。 測り方: lite プロセスの RSS を一定リップ
   数ごとに採取し (コンテナ内の `/proc/<pid>/status` の `VmRSS`)、キー取得回数に対して単調増加する
   かを見る。再起動でしか戻らない増加が数日単位の稼働で観測できたら、初めて tip を採る理由になる。

## 5. 確認できていないこと

- `playback.cpp` のリークがこの配備の稼働時間で実害になるか。稼働試験はしていない (§4-3 は提案で
  あって、結果ではない)。
- tip に上げたビルドが実際に `test -x ./wrapper-lite-rootless` で落ちること。ビルドを回して観測した
  のではなく、tip の `CMakeLists.txt` にランチャーのターゲットが無いことと assert の存在から導いた
  結論。NDK を含むビルドは 691.5 MiB のダウンロードを伴うため、この判断のための実測はしていない。
- MV のスキップは上流のソースを読んで確認した。この配備で実際のリップとして観測したわけではない。
- `rich` 欠落時の初回症状そのもの (ジョブ投入後の `ModuleNotFoundError`) は実リップでは観測して
  いない。ただしガードが噛むことは確認済み: `hub/.venv/.../site-packages/rich` を一時的に退避して
  `test_the_hub_environment_can_import_every_module_the_vendor_imports` を走らせると、
  `[('rich', 'src/logger.py')]` を名指しして落ち、戻すと緑に返る。
