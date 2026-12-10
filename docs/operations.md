# 運用（issue #4）

情報の保護・負荷の制御・追跡・監視と監査・変更の確認・リリースの方針をまとめる。障害の対応手順は [runbook.md](runbook.md)。
各項目の確認に使うテストを、項目ごとに書く（`go test -race ./...` で実行される）。

## 1. 情報の境界

| 出し先 | 出してよいもの | 既定では出さないもの |
|---|---|---|
| 応答（`errors`） | 公開エラー（`*Error`・ErrorMapper の結果）のメッセージ・コード・パラメータ・requestId | 内部エラーの詳細（`MaskInternalErrors` で `internal error`）、panic の値、DB のエラー、DSN |
| ログ（Handler） | request_id・trace_id・操作名・操作のハッシュ・テナント・outcome・ステータス・時間・計画の数値・Policy の判定・拒否したフィールドと規則・エラーのコード・バージョン・アプリの注釈 | クエリ本文・変数・エラーのメッセージ・認証の値（`Authorization`・JWT・Cookie）・主体の識別子 |
| ログ（panic） | 場所・名前・panic の型・指紋（値の SHA-256 の先頭）・スタック | panic の値（`Config.LogPanicValues` で出す） |
| トレース（otelgqllite） | 上と同じ識別子と数値、取得ごとの `error.type`（`gqllite.ErrorType`）・キーの数・行数・部分 | エラーのメッセージ（`WithRawErrors` で `RecordError`）、クエリ本文（`WithQuery`）、キーの値 |
| メトリクス | outcome・取得元の名前・error.type・エラーのコード | テナント・主体・操作の名前とハッシュ（系列の数が利用者の数に比例しないように） |
| 監査 | 主体（`PseudonymizeSubject` で指紋）・テナント・操作のハッシュ・outcome・判定・拒否・エラーのコード・バージョン | クエリ本文・変数・エラーのメッセージ・認証の値 |
| debug（`extensions.debug`） | 計画・取得・SQL の文・時間（`DebugEnabled`。本番の設定では `DebugRole` が無いと起動しない） | SQL のバインド値（`DebugBindValues` で出す） |
| readiness | 失敗した確認の名前 | 確認のエラー（DSN を含みうる。ログには `error_type` だけ） |

- `ErrorType(err)` はメッセージを読まずに分類する（公開エラーのコード・`TIMEOUT`・`CANCELED`・内部のコード）
- アプリの責務: ErrorMapper で出すパラメータ、`Annotate` の値、`AuditSink` の保管先、`Authenticator` が `Principal.Subject` に入れる値
- テスト: `TestNoSecretsInResponseLogsTracesAudit`（DSN・JWT・Cookie・引数の値・panic の値を入れて、応答・ログ・トレース・監査のどこにも出ないこと）、`TestPanicValueOptIn`、`TestErrorType`、`TestDebugExtension`（バインド値）、`TestRunbookSourceDown`（readiness）

## 2. 負荷の制御

```
リクエスト ─▶ [テナント／匿名の枠] ─▶ [プロセスの枠 MaxInFlight] ─▶ 実行（QueryTimeout）─▶ 取得元ごとの枠（SourceConcurrency / Concurrency）
                  超過: tenant_limit       満杯: 待ち行列 MaxQueued
                        anonymous_limit         （最大 MaxQueueWait）
                                                超過: queue_full / queue_timeout
```

| 設定 | 既定 | 意味 |
|---|---|---|
| `MaxInFlight` | 256 | プロセス全体で同時に実行するリクエスト |
| `MaxQueued`・`MaxQueueWait` | 256・2 秒 | 枠を待てる数と時間 |
| `MaxInFlightPerTenant` | 64 | 1 テナントの実行中＋待ち。1 テナントが枠を占有しない |
| `MaxInFlightAnonymous` | 16 | 匿名（テナントの無い主体）全体 |
| `SourceConcurrency(n)`・`Concurrency(n)` | 無制限 | 取得元・Batch をプロセス全体で同時に呼ぶ数（下流の接続プール・API の上限に合わせる） |
| `MaxResponseBytes` | 8 MiB | 応答（JSON）の上限。超えたら data を返さず `RESPONSE_TOO_LARGE` |
| `MaxValueListLength`・`MaxPageSize`・`MaxCost`・`MaxDepth`・`MaxAliases` | — | 要素数・ページ・コスト・深さ・エイリアス（実行の前に拒否） |

- 拒否は `OVERLOADED`（`extensions.reason`・`retryAfterSeconds`）、HTTP 503 と `Retry-After: 1`（どちらのメディアタイプでも）
- 枠は `defer` で返す（panic・キャンセル・期限切れでも）。テナントの表は 0 になった項目を消すので、大きさは「実行中＋待ち」で上限が決まる（`LoadStats().Tenants`）
- **QueryTimeout の範囲**: `Execute` の中（計画の後の取得・計算・組み立て）だけ。枠の待ち（`MaxQueueWait`）・本文の読み込み・認証・応答の書き込みは含まない。それらは `http.Server` の `ReadHeaderTimeout`・`ReadTimeout`・`WriteTimeout` で制限する（`cmd/droneserver` の設定を参照）。取得元ごとの期限は `SourceTimeout`・`Timeout`
- **自動の再試行はしない**: gqllite は失敗した取得・リクエストを再試行しない（同じ取得を重ねて下流を悪化させない。冪等かどうかを gqllite は知らない）。再試行が要るなら取得元の中で、上限と待ち時間つきで行う。クライアントは `OVERLOADED` の `retryAfterSeconds` を待って再試行してよい
- テスト: `TestAdmissionQueueAndRejection`・`TestAdmissionTenantFairness`・`TestAdmissionAnonymousLimit`・`TestAdmissionNoPermitLeak`・`TestSourceConcurrency`・`TestResponseSizeLimit`・`TestOverloadHTTP`

## 3. 追跡

| 項目 | 内容 |
|---|---|
| リクエスト ID | `X-Request-ID`（英数字と `._:-` の 64 文字以内）を使い、それ以外は新しく作る。応答の `X-Request-ID` に返す。`WithRequestID`・`RequestIDFrom` |
| トレース ID | `traceparent`（W3C）を検証して使う（形式違い・0 の ID・version ff は使わない）。`WithTraceID`・`TraceIDFrom` |
| 操作 | `operation_hash`（本文の SHA-256。APQ・Trusted Documents のハッシュと同じ）と操作名。本文は出さない |
| バージョン | `gqllite.Version`・`Config.ServiceVersion`・`Engine.SchemaHash()`（ログ・トレース・監査・readiness） |
| 認可 | Policy の判定（`policy=all/keys/none/error` とキーの数）、拒否したフィールドと規則（`role:X`・`perm:Y`） |
| 取得 | 取得元・SQL・Batch ごとのスパン（キーの数・行数・要求した部分・`error.type`） |
| 再利用 | 計画の再利用（`plan_cached`）とデータの再利用（`memo_hits`。リクエストの中だけ）を分けて出す |
| アプリの注釈 | `gqllite.Annotate(ctx, key, value)`（16 個・64 文字まで）。ドローンは `snapshot.version.max`・`snapshot.stale` |
| 結果の分類 | `Outcome`: success・partial・request_error・unauthenticated・rejected・timeout・internal・data_null |

テスト: `TestTraceabilityStats`・`TestOutcomeClassification`・`TestRequestAndTraceIDs`。

## 4. 監視と監査

- **HTTP 200 の部分的な失敗を見落とさない**: `application/json` では部分的な失敗も 200。`outcome=partial` のログは WARN になり、メトリクス `gqllite.requests{outcome="partial"}` で数える（`TestPartialSuccessIsVisible`）。`application/graphql-response+json` なら 294
- **メトリクス**（`otelgqllite.Metrics`）: `gqllite.requests{outcome}`・`gqllite.request.duration{outcome}`・`gqllite.queue.wait`・`gqllite.source.calls{source,error.type}`・`gqllite.response.errors{code}`
- アラートの例: `rejected` の割合、`partial`＋`data_null` の割合、`source.calls{error.type!=""}` の取得元ごとの割合、`queue.wait` の p99、`LoadStats().Rejected`、`AuditStats().Dropped` の増加、readiness の失敗
- **監査**（`NewAuditor`）: 上限つきのバッファで非同期に送る。満杯・送り先の失敗で失ったイベントは数え（`Stats().Dropped`）、警告を出し、次に送れたバッチの先頭に `kind: "gap"`・`dropped: N` を入れる。黙ってすべてを捨てることはない。自動の再試行はしない（永続化・再送は送り先の責務）。`Close(ctx)` で残りを送る（`TestAuditBufferNeverDropsSilently`）

## 5. 稼働の確認と停止

- `/healthz`（liveness）: プロセスが応答できれば 200
- `/readyz`（readiness）: `AddReadyCheck` の確認（2 秒で打ち切り）がすべて通れば 200。停止の準備中・確認の失敗は 503
- 停止の手順（`cmd/droneserver`）: SIGTERM → `Handler.Drain()`（readiness が 503。届いたリクエストは処理する）→ ロードバランサーが外すまで待つ（`DRONE_DRAIN_DELAY`）→ `http.Server.Shutdown`（処理中のリクエストを待つ）→ `Auditor.Close`
- テスト: `TestHealthAndDrain`、手元の確認は `cmd/droneserver` を起動して SIGTERM を送る

## 6. 変更の確認

| 対象 | 手段 | 使い方 |
|---|---|---|
| 公開スキーマの破壊的な変更 | `gqllite diff OLD NEW`（`gqllite/schemadiff`） | CI の `schema-diff` がベースのブランチと比べる。BREAKING があれば失敗。意図した変更は PR に `breaking-change` ラベル |
| 認可・機微な値の流れ | `Engine.Explain()` の golden（`testdata/explain.golden`） | 権限・Policy・計算の入力の流れが変わると差分が出る |
| 代表的なクエリの計画・I/O・コスト・認可 | `gqltest.QueryReport` の golden（`testdata/queries.golden`） | 主体ごとの I/O の回数・キーの数・部分・判定・拒否・エラーのコード |
| 入力の頑健さ | fuzz（`FuzzHTTPBody`・`FuzzQueryText`・`FuzzCursor`・`FuzzVariables`・`FuzzDroneCursor`） | `go test` は種だけ、CI は各 30 秒 |
| 依存の脆弱性 | govulncheck（CI の `vulncheck`） | 下の「脆弱性の確認」 |

golden の更新: `GQLLITE_UPDATE_GOLDEN=1 go test ./example/drone/graph -run TestGolden`。差分をレビューしてからコミットする。golden には値と時間を入れない（並びを固定した文字列）。

### 脆弱性の確認

CI は Go 1.26 の最新のパッチで `govulncheck@v1.7.0` を実行し、コードから呼ばれる脆弱性が `.github/govulncheck-allow.txt` に無い・見直し期限を過ぎていれば失敗する。すべての発見はジョブの要約に出る。

現状（2026-12-09）: 例外は無い。Go 1.25 が修正の対象外になったため、go.mod を `go 1.26.0`、otel を v1.48.0 に上げ、net/http・crypto/tls・crypto/x509 などの 12 件と otel の 1 件を解消した。

本番のバイナリは **Go 1.26 の最新のパッチ**（2026-12-09 時点で 1.26.12）でビルドする。標準ライブラリの修正はビルドに使った Go に入るので、go.mod の最小版（1.26.0）でビルドすると直らない。パッチが出たら作り直す。

## 7. バージョンと互換性の方針

- gqllite は `gqllite.Version`（Semantic Versioning）。0.x の間は、マイナーで API を変えうる（変更は README と design.md に書く）。1.0 以降、公開 API の削除・意味の変更はメジャーだけ
- 公開スキーマ（アプリのもの）は追加で進化させる: フィールド・型・任意の引数の追加は SAFE。削除・型の変更・必須の引数の追加は BREAKING で、`@deprecated` → 利用の消滅の確認（ログの `operation_hash`・Trusted Documents）→ 削除の順に行う
- DANGEROUS（列挙値・Union の型の追加、既定値の変更）は、クライアントの対応を確かめてから出す
- 応答の形（エラーのコード・`extensions` のキー・HTTP のステータス）は互換性の対象。コードの追加は SAFE、変更・削除は BREAKING として扱う
- Go の最小版は go.mod の `go` 行。セキュリティの修正のために上げる判断は上の「脆弱性の確認」

## 8. Trusted Documents への移行と戻し

1. `PersistedQueries = "apq"`（または off）で運用しながら、クライアントのビルドから許可リスト（`GQLLITE_TRUSTED_DOCUMENTS`）を作る
2. `trusted-report` にする: 任意のクエリを受け付けたまま、許可リストに無いクエリをログ（WARN・`untrusted_document: true`・`operation_hash`）・トレース・監査に出す
3. `untrusted_document` が出なくなる（古いクライアントが消える）のを確かめる
4. `trusted` にする: 許可リストに無いクエリは `PERSISTED_QUERY_NOT_ALLOWED`（HTTP 400）
5. 戻し: 問題があれば設定を `trusted-report` に戻す（コードの変更は要らない）。許可リストの追加は、マニフェストを更新して再起動する

テスト: `TestRunbookTrustedDocuments`。

## 9. 確かめていないこと

- 実際のロードバランサー・Kubernetes での停止の手順（readiness・preStop の組み合わせ）。手元の SIGTERM とテストだけ
- 本物の OTel のバックエンド・監査ログのサービスへの送信（インメモリのエクスポーターと関数の送り先で確認）
- 長時間の fuzz（CI では 30 秒ずつ）
- 負荷試験（同時実行数の既定値はサンプルの値。実際の値は下流の容量から決める）
