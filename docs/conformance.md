# 適合性の表（Query の互換性）

gqllite が従う仕様の版、各節の対応状況、実装とテストの場所、制限をまとめる（issue #5）。

## 採用している仕様の版

| 仕様 | 版 | 固定のしかた |
|---|---|---|
| GraphQL | **September 2025**（https://spec.graphql.org/September2025/） | 節番号はこの版のもの |
| GraphQL over HTTP | **Working Draft**、`graphql/graphql-over-http` のコミット `2fe5c32255e3aad27b313be6deda04191fa734e8`（2026-11-12、"Next working draft"）の `spec/GraphQLOverHTTP.md` | draft は変わるので、ステータスの規則はこのコミットの 5.4 に合わせる。更新するときはこの行とテストを一緒に変える |
| 参照実装 | **graphql-js 16.15.0**（`conformance/package.json` で完全一致に固定、`package-lock.json` も入れている） | CI の `conformance` ジョブで比べる |

## 参照実装との比較（自動）

`conformance/` に、同じスキーマ（`schema.graphqls`）・同じデータ・同じクエリ（`cases.json`）を置く。

1. `go test ./gqllite -run TestConformanceExport` が、gqllite ですべてのクエリと標準の introspection（`introspection.graphql` は graphql-js の `getIntrospectionQuery` の出力）を実行し、`GQLLITE_CONFORMANCE_OUT` に書く。
2. `node conformance/compare.mjs <出力>` が graphql-js で同じものを実行して比べる。比べるのは次のもの。
   - `data` の有無と値
   - エラーの件数・それぞれの `path`・`locations` の有無（順序は問わない。メッセージの文言は比べない）
   - introspection の結果。型とディレクティブは名前で並べ替えてから比べる（仕様は順序を決めていない）
   - introspection → `buildClientSchema` → `printSchema` が元の SDL と同じになること
3. 要求エラー（data なし）は、両方が data を返さずエラーを 1 件以上返せば一致とみなす（graphql-js は検証エラーをすべて列挙し、gqllite は最初の段階で止まることがあるため）。

ローカルで実行するには次のようにする。

```bash
cd conformance && npm ci && cd ..
GQLLITE_CONFORMANCE_OUT=$PWD/gqllite.json go test -count=1 -run TestConformanceExport ./gqllite
node conformance/compare.mjs gqllite.json
```

### 既知の差

| 差 | 理由 | 扱い |
|---|---|---|
| `__Directive.isDeprecated` / `__Directive.deprecationReason`、`__Schema.directives(includeDeprecated:)` | graphql-js 16.15 のメタスキーマにはあり、gqllite が使う gqlparser のメタスキーマには無い | `compare.mjs` で名前を挙げて除外し、`known` として出力する。これ以外の差はすべて失敗になる |
| 主体（テナント）が必要 | gqllite は入れ子のオブジェクトにもテナントのスコープを求める（設計） | 比較では主体を渡して実行する |

比較を作ったときに見つけて直した差: 参照されていない組み込みスカラー（`Float`・`ID`）を introspection に含めていた（仕様 3.5 に反する）、`String` の説明文の誤記（gqlparser 由来）。

## 仕様の節ごとの対応

「対応」は ✅ 対応、⚠️ 一部、❌ 未対応（拒否する）。

| 節 | 内容 | 対応 | 実装 | テスト | 制限 |
|---|---|---|---|---|---|
| 2 Language | 構文 | ✅ | gqlparser | `conformance`（syntax error） | |
| 2.3 Operations | query | ✅ | `exec.go` | 全体 | mutation・subscription は起動時と実行時に拒否（`OPERATION_NOT_SUPPORTED`） |
| 2.8 Fragments | 名前付き・インライン | ✅ | `plan.go` collect | `TestErrorCompatibility`、`conformance` | |
| 3.5 Scalars | 出力の変換 | ✅ | `assemble.go` `complete`、`Registry.Scalar` | `TestValueListCompletion` | Int は 32 ビット、Float は有限のみ |
| 3.5 Scalars | 入力の変換（出力と別） | ✅ | `input.go`、`ScalarInput`（DateTime 組み込み） | `TestInputCoercion`、`TestInputRejectedBeforeIO` | 入力変換の無いカスタムスカラーを入力の位置で使うと起動時にエラー |
| 3.5 Scalars | 参照されない組み込みスカラーを introspection に含めない | ✅ | `introspection.go` | `conformance` | |
| 3.9 Enums | 出力・入力 | ✅ | `assemble.go`、`input.go` | `conformance` | |
| 3.10 Input Objects | Go の構造体へ。既定値・未指定 | ✅ | `input.go` | `TestInputCoercion` | 構造体と入力型のフィールドは起動時に 1 対 1 で照合 |
| 3.10.1 OneOf Input Objects | `@oneOf` | ✅ 強制 | `input.go` object | `TestInputRejectedBeforeIO` | フィールドが Non-Null・既定値ありの `@oneOf` は起動時にエラー |
| 3.11 List | 出力（4 種の null 許容性・入れ子） | ✅ | `assemble.go` `complete` | `TestValueListCompletion`、`conformance` | 1 つのリストの要素数は `MaxValueListLength`（既定 1000）まで。超えると `RESPONSE_TOO_LARGE` |
| 3.11 List | 入力（単一の値をリストに包む） | ✅ | `input.go` value | `TestInputCoercion`、`conformance` | |
| 3.13 Directives | `@skip` `@include` `@deprecated` `@specifiedBy` `@oneOf` | ✅ | `plan.go`、`introspection.go` | `conformance` | カスタムの実行ディレクティブは無い |
| 4 Introspection | 標準の introspection | ✅ | `introspection.go` | `conformance`（`buildClientSchema` との相互運用） | 本番の既定は無効（`IntrospectionEnabled`）。上の「既知の差」 |
| 5 Validation | 検証 | ✅ | gqlparser `validator.Validate` | `conformance`、`TestErrorCompatibility` | |
| 6.1.2 Coercing Variable Values | 変数の変換 | ✅ | gqlparser `VariableValues` + `input.go` `coerceVariables` | `TestInputRejectedBeforeIO` | 使われていない変数も型で検証する |
| 6.4.1 Coercing Field Arguments | 未指定・null・既定値の区別 | ✅ | `input.go` `coerceArgs`、`Optional[V]` | `TestInputCoercion`、`conformance` | 引数の変換エラーは実行前の要求エラー（data なし）にする。graphql-js もリテラルは検証エラー、変数は要求エラーにするので結果は同じ |
| 6.4.3 Value Completion | null の伝播・要素ごとの path | ✅ | `assemble.go` | `TestValueListCompletion`、`TestDataNullVersusOmitted`、`conformance` | |
| 6.4.4 Handling Execution Errors | 位置ごとに 1 件、重複しない | ✅ | `assemble.go` record | `TestErrorCompatibility`、`conformance` | `SummarizeErrors`（オプトイン）を有効にすると同じエラーを 1 件にまとめる（標準のクライアントは 2 件目以降の path を読めなくなる）。`MaxErrors`（既定 100）を超えた分は 1 件の `TOO_MANY_ERRORS` にまとめる |
| 7.1 Response Format | data の省略と `data: null` の区別 | ✅ | `exec.go` `Response.MarshalJSON` | `TestDataNullVersusOmitted`、`TestErrorCompatibility` | |
| 7.1.2 Errors | `message` `locations` `path` `extensions` | ✅ | `errors.go` | 全体 | 内部エラーは既定で `internal error` に置き換える（`MaskInternalErrors`） |

## GraphQL over HTTP の対応

| 節（draft、上のコミット） | 内容 | 対応 | 実装 | テスト | 制限 |
|---|---|---|---|---|---|
| 4.1 Request | POST + `application/json` | ✅ | `handler.go` | `TestHTTPRequestBody` | GET は受け付けない（405 と `Allow: POST, OPTIONS`）。draft では GET は任意 |
| 4.1 Request | 本文の型（query・operationName は文字列か null、variables・extensions はオブジェクトか null） | ✅ | `parseRequest` | `TestHTTPRequestBody` | 知らないキーは無視する |
| 4.1 Request | 末尾の JSON の拒否・末尾の空白の許可 | ✅ | `parseRequest` | `TestHTTPRequestBody` | |
| ― | バッチ（JSON の配列） | ❌ 明示的に拒否 | `parseRequest` | `TestHTTPRequestBody` | `400 BATCHING_NOT_SUPPORTED` |
| 4.2 Accept | `application/graphql-response+json` と `application/json` の交渉 | ✅ | `negotiate` | `TestHTTPAcceptNegotiation` | q 値に従う。同じ品質なら `graphql-response+json`。どちらも受け付けないなら 406。Accept が無ければ `application/json`（draft は任意の型でよいとしている） |
| 5.4 Status Codes（`graphql-response+json`） | data なし: 構文・本文・Persisted Query の誤りは 400、検証・operation の選択・変数と引数の変換・制限の超過は 422、認証は 401、内部は 500。data とエラーの両方: 294。エラーなし: 200 | ✅ | `requestErrorStatus` | `TestHTTPAcceptNegotiation`、`TestHTTPPersistedContract` | |
| 5.4（`application/json`） | GraphQL の応答は常に 200 | ✅ | `serveGraphQL` | `TestHTTPAcceptNegotiation` | 本文が不正なときは 4xx |
| ― | 応答の JSON 化に失敗 | ✅ | `writeJSON` | `TestHTTPEncodeFailure` | 書く前に全体を JSON にし、失敗したら 500 と安全なエラー |
| ― | APQ・Trusted Documents | ✅ | `persisted.go` | `TestHTTPPersistedContract` | 本文の検証とステータスの規則は通常の経路と同じ |

## 対応しない機能

`docs/design.md` §15 を参照（Mutation・Subscription・`@defer`・`@stream`・カスタムの実行ディレクティブ）。
