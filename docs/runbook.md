# ランブック（issue #4）

障害ごとに「見える信号 → 確かめること → 対応 → 戻し」を書く。それぞれの障害は手元と CI で再現できる（`再現` のテスト）。
信号の項目名は [operations.md](operations.md) の追跡・監視の項目と同じ。

| # | 障害 | 主な信号 | 再現 |
|---|---|---|---|
| R1 | 過負荷 | HTTP 503・`OVERLOADED`・`outcome=rejected` | `TestRunbookOverload`、`TestAdmission*` |
| R2 | 取得元が遅い | `TIMEOUT`・`queue.wait` の上昇・取得のスパンの時間 | `TestRunbookSlowSource`、`TestOutcomeClassification` |
| R3 | 部分的な失敗が 200 に隠れる | `outcome=partial`（WARN）・`source.calls{error.type}` | `TestRunbookPartialFailure`、`TestPartialSuccessIsVisible` |
| R4 | DB・取得元の停止 | readiness 503（`failed: [名前]`）・`INTERNAL_SERVER_ERROR` | `TestRunbookSourceDown`（メモリ・MySQL・PostgreSQL） |
| R5 | 監査の送り先の障害 | `audit events lost` の警告・`AuditStats().Dropped`・`kind: gap` | `TestAuditBufferNeverDropsSilently` |
| R6 | 破壊的なスキーマの変更 | CI の `schema-diff` の BREAKING、クライアントの `GRAPHQL_VALIDATION_FAILED` の増加 | `TestRunbookBreakingSchemaChange`、`schemadiff.TestDiff` |
| R7 | 秘密の漏洩の疑い | ログ・トレース・監査に値が見つかった報告 | `TestNoSecretsInResponseLogsTracesAudit` |

付録: Trusted Documents の移行と戻しは `TestRunbookTrustedDocuments`（operations.md §8）。

---

## R1 過負荷

- 信号: HTTP 503、`errors[0].extensions.code = OVERLOADED`、`reason`（`queue_full`・`queue_timeout`・`tenant_limit`・`anonymous_limit`）、ログの `outcome=rejected`、`LoadStats().Rejected`
- 確かめる: `reason` の内訳。`tenant_limit` が特定のテナントに偏るなら、そのテナントの利用（`tenant` と `operation_hash`）。`queue_timeout` が多いなら実行が遅い（R2 を見る）
- 対応: 下流に余裕があれば `MaxInFlight`・`MaxQueued` を上げる。1 テナントの過剰な利用なら `MaxInFlightPerTenant` を据え置き、利用者に連絡する。高コストの操作（`cost`）が原因なら `MaxCost`・`MaxPageSize` を見直す
- 戻し: 設定値を戻して再起動する。gqllite は再試行しないので、拒否が下流の負荷を増やすことはない

## R2 取得元が遅い

- 信号: `TIMEOUT` のエラー（その位置だけ null）、`gqllite.request.duration` と `queue.wait` の上昇、取得のスパン（`gqllite.fetch <name>`・`gqllite.batch <name>`）の時間
- 確かめる: どの取得元か（スパンの名前・`source.calls{source}`）。`SourceConcurrency` の待ちなのか、取得元そのものが遅いのか（スパンの開始の遅れ）
- 対応: 取得元に `SourceTimeout`・`Timeout` を付けて、遅い取得元だけを打ち切る（他のフィールドは返る）。下流の上限に合わせて `SourceConcurrency` を絞る（全体の枠を使い切らないように）
- 戻し: 期限・同時実行数の設定を戻す

## R3 部分的な失敗が HTTP 200 に隠れる

- 信号: `application/json` の応答は 200 のまま。ログの `outcome=partial`（WARN）、`gqllite.requests{outcome="partial"}`、`gqllite.source.calls{error.type≠""}`
- 確かめる: `error_codes` と、エラーの `path`（応答）。取得元ごとの失敗の割合。ErrorMapper が公開コードに変換しているか（`INTERNAL_SERVER_ERROR` ばかりなら変換の漏れ）
- 対応: 失敗している取得元を直す。クライアントには `application/graphql-response+json`（部分的な成功は 294）を勧める
- 戻し: —（信号を消すのではなく原因を直す）

## R4 DB・取得元の停止

- 信号: `/readyz` が 503（`failed: ["fleet-db"]`）、ログの `readiness check failed`（`error_type` だけ）、応答の `INTERNAL_SERVER_ERROR`（原因は出ない）
- 確かめる: DB・下流のサービスの状態。readiness が 503 の間、ロードバランサーはこのインスタンスを外す
- 対応: DB を復旧する。readiness は確認が通れば自動で 200 に戻る（再起動は不要）
- 戻し: —

## R5 監査の送り先の障害

- 信号: `audit events lost` の警告（理由: `buffer full`・`sink failed: <分類>`）、`AuditStats().Dropped`・`Failed` の増加。送り先には復旧後に `kind: "gap"`・`dropped: N` が届く
- 確かめる: 送り先の状態。`Pending` がバッファの上限に張り付いていないか
- 対応: 送り先を復旧する。欠落の期間（gap の時刻と件数）を記録し、必要ならアプリのログ（request_id）から補う
- 戻し: —（リクエストの処理は監査の障害で止まらない。止めたい場合は送り先の前に永続的なキューを置く）

## R6 破壊的なスキーマの変更

- 信号: PR の CI（`schema-diff`）の BREAKING。デプロイ後なら、クライアントの `GRAPHQL_VALIDATION_FAILED` の増加、`schema_hash` の変化
- 確かめる: `gqllite diff` の出力。削除・型の変更を使っているクエリ（`operation_hash`、Trusted Documents の許可リスト）
- 対応: `@deprecated` を付けて残し、利用が消えてから削除する（operations.md §7）
- 戻し: 前の版をデプロイする（`schema_hash` で確かめる）。スキーマだけを戻せない場合は、削除したフィールドを Nullable で復活させる

## R7 秘密の漏洩の疑い

- 信号: ログ・トレース・監査・応答に、トークン・Cookie・DSN・個人情報が見つかった
- 確かめる: どの出し先か（operations.md §1 の表）。既定で出さない設定が有効になっていないか（`LogPanicValues`・`DebugBindValues`・`WithRawErrors`・`WithQuery`・`MaskInternalErrors=false`・`DebugEnabled`）。ErrorMapper・`Annotate`・公開エラー（`NewError`）のメッセージにアプリが値を入れていないか
- 対応: 設定を既定に戻す。アプリのエラーのメッセージから値を除く。出し先のデータの保持期間・削除の手順に従う。漏れた資格情報は失効させる
- 戻し: —
- 再発の防止: 漏れた値の形を `TestNoSecretsInResponseLogsTracesAudit` の秘密の一覧に足す
