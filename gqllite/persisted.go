package gqllite

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"strings"
)

// PersistedMode は Persisted Query の扱い。
type PersistedMode string

const (
	// PersistedOff: extensions.persistedQuery を無視し、毎回 query を必須にする。
	PersistedOff PersistedMode = ""
	// PersistedAPQ: Automatic Persisted Queries（Apollo 互換）。ハッシュだけ送られ、未登録なら PERSISTED_QUERY_NOT_FOUND を返す。
	// クライアントがハッシュと本文を送り直すと登録する（ハッシュが本文と一致することを確かめる）。任意のクエリは引き続き受け付ける。
	PersistedAPQ PersistedMode = "apq"
	// PersistedTrusted: Config.TrustedDocuments にあるクエリだけを受け付ける（許可リスト）。本番で任意のクエリを拒否したいとき。
	PersistedTrusted PersistedMode = "trusted"
	// PersistedTrustedReport: 移行の観測用。APQ と同じく任意のクエリを受け付けるが、TrustedDocuments に無いクエリには
	// Stats.UntrustedDocument を立て、ログ（WARN）・トレース・監査に出す。クライアントが送るクエリが許可リストに
	// そろったのを確かめてから PersistedTrusted に切り替える。問題があれば設定だけでこのモードに戻せる（docs/operations.md）
	PersistedTrustedReport PersistedMode = "trusted-report"
)

// Persisted Query のエラーコード（Apollo 互換）。
const (
	CodePersistedNotFound   = "PERSISTED_QUERY_NOT_FOUND"
	CodePersistedNotAllowed = "PERSISTED_QUERY_NOT_ALLOWED"
	CodePersistedMismatch   = "PERSISTED_QUERY_HASH_MISMATCH"
	CodePersistedOff        = "PERSISTED_QUERY_NOT_SUPPORTED"
)

// QueryHash はクエリ本文の SHA-256（小文字 16 進）。APQ と TrustedDocuments のキー。
func QueryHash(query string) string {
	sum := sha256.Sum256([]byte(query))
	return hex.EncodeToString(sum[:])
}

// persistedHash は extensions.persistedQuery から sha256Hash を取り出す（無ければ ""）。
func persistedHash(ext map[string]any) (string, *Error) {
	pq, ok := ext["persistedQuery"]
	if !ok || pq == nil {
		return "", nil
	}
	m, ok := pq.(map[string]any)
	if !ok {
		return "", NewError(CodeBadUserInput, "extensions.persistedQuery must be an object")
	}
	if v, ok := m["version"]; ok && fmt.Sprint(v) != "1" {
		return "", NewError(CodeBadUserInput, "unsupported persistedQuery version %v", v)
	}
	h, _ := m["sha256Hash"].(string)
	h = strings.ToLower(h)
	if len(h) != 64 {
		return "", NewError(CodeBadUserInput, "extensions.persistedQuery.sha256Hash must be a SHA-256 hex string")
	}
	return h, nil
}

// HasPersistedQuery はリクエストが Persisted Query のハッシュを持つか（HTTP で query の省略を許すかの判定に使う）。
func (r Request) HasPersistedQuery() bool {
	_, ok := r.Extensions["persistedQuery"]
	return ok
}

// resolveQuery は Persisted Query の設定に従って、実行するクエリ本文を決める。
func (e *Engine) resolveQuery(req Request) (string, *Error) {
	hash, err := persistedHash(req.Extensions)
	if err != nil {
		return "", err
	}
	switch e.cfg.PersistedQueries {
	case PersistedTrusted:
		if hash == "" {
			if req.Query == "" {
				return "", NewError(CodeBadUserInput, "query is required")
			}
			hash = QueryHash(req.Query)
		}
		q, ok := e.cfg.TrustedDocuments[hash]
		if !ok {
			return "", NewError(CodePersistedNotAllowed, "only trusted documents are accepted")
		}
		if req.Query != "" && req.Query != q {
			return "", NewError(CodePersistedMismatch, "query does not match sha256Hash")
		}
		return q, nil
	case PersistedAPQ, PersistedTrustedReport:
		if hash == "" {
			return req.Query, nil
		}
		if req.Query == "" {
			if q, ok := e.cfg.TrustedDocuments[hash]; ok {
				return q, nil
			}
			if q, ok := e.apq.get(hash); ok {
				return q, nil
			}
			return "", NewError(CodePersistedNotFound, "PersistedQueryNotFound")
		}
		if QueryHash(req.Query) != hash {
			return "", NewError(CodePersistedMismatch, "query does not match sha256Hash")
		}
		e.apq.put(hash, req.Query)
		return req.Query, nil
	default:
		if hash != "" && req.Query == "" {
			return "", NewError(CodePersistedOff, "PersistedQueryNotSupported")
		}
		return req.Query, nil
	}
}

// ParseTrustedDocuments は許可リストのマニフェスト（JSON）を読む。
// クエリ本文の配列（["query A", ...]）か、ハッシュ → 本文のオブジェクト（{"<sha256>": "query A"}）を受け付ける。
func ParseTrustedDocuments(r io.Reader) (map[string]string, error) {
	raw, err := io.ReadAll(r)
	if err != nil {
		return nil, err
	}
	out := map[string]string{}
	var list []string
	if err := json.Unmarshal(raw, &list); err == nil {
		for _, q := range list {
			out[QueryHash(q)] = q
		}
		return out, nil
	}
	var m map[string]string
	if err := json.Unmarshal(raw, &m); err != nil {
		return nil, fmt.Errorf("gqllite: trusted documents must be a JSON array of queries or an object of sha256 → query: %w", err)
	}
	for h, q := range m {
		if QueryHash(q) != strings.ToLower(h) {
			return nil, fmt.Errorf("gqllite: trusted documents: key %s is not the SHA-256 of its query", h)
		}
		out[strings.ToLower(h)] = q
	}
	return out, nil
}

// validatePersisted は TrustedDocuments のハッシュを起動時に確かめる。
func validatePersisted(c Config) error {
	switch c.PersistedQueries {
	case PersistedOff, PersistedAPQ, PersistedTrusted, PersistedTrustedReport:
	default:
		return fmt.Errorf("gqllite: config PersistedQueries %q is unknown (use \"\", \"apq\", \"trusted-report\" or \"trusted\")", c.PersistedQueries)
	}
	if (c.PersistedQueries == PersistedTrusted || c.PersistedQueries == PersistedTrustedReport) && len(c.TrustedDocuments) == 0 {
		return fmt.Errorf("gqllite: config PersistedQueries is %q but TrustedDocuments is empty", c.PersistedQueries)
	}
	for h, q := range c.TrustedDocuments {
		if QueryHash(q) != h {
			return fmt.Errorf("gqllite: config TrustedDocuments: key %s is not the SHA-256 of its query", h)
		}
	}
	return nil
}
