// Package drone は DB を持たない読み取り専用のドローン API のサンプル。
//
// 値はすべてフリートのサービス（fleet）から一括取得の API で取る。gqllite の取得元（RootValue・ItemSource・
// ListSource）、リソース単位の認可（Policy）、フィールドの権限（RequirePermission）、リクエスト内の再利用
// （スナップショットを 1 回だけ取る）、エラーの変換（ErrorMapper）を使う。
//
//	graph/      … 登録（スキーマとサービスの対応）
//	fleet/      … メモリ上のサービス（実際には別モジュール・外部サービス）
//	authz/      … アプリの主体・Guard・権限表
//	apperr/     … アプリのエラー
//	cognito/    … Cognito の ID トークンを gqllite.Authenticator にする
//	domain/     … 純粋な判断（stale・バッテリーの段階など）
package drone

import _ "embed"

// Schema は公開スキーマ。
//
//go:embed schema.graphqls
var Schema string
