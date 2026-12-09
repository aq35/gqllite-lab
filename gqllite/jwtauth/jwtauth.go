// Package jwtauth は Authorization: Bearer <JWT> を検証して gqllite.Principal を作る Authenticator。
//
//	auth, err := jwtauth.New(jwtauth.Config{
//	    Issuer:   "https://auth.example.com/",
//	    Audience: "gqllite",
//	    JWKSURL:  "https://auth.example.com/.well-known/jwks.json",
//	})
//	h := gqllite.NewHandler(eng, auth, logger)
//
// 検証すること: 署名（許可したアルゴリズムと鍵だけ。"none" は常に拒否）、exp（必須）・nbf・iat、iss、aud。
// テナントはトークンのクレームからだけ取る（ヘッダーなどクライアントが書き換えられる値は見ない）。
package jwtauth

import (
	"context"
	"crypto"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rsa"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"math/big"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/golang-jwt/jwt/v5"

	"github.com/aq35/gqllite-lab/gqllite"
)

// Config は検証の設定。鍵は HMACSecret・PublicKeys・JWKSURL のどれか 1 つ以上を指定する。
type Config struct {
	Issuer   string // 期待する iss（必須）
	Audience string // 期待する aud（必須）

	HMACSecret []byte                      // HS256/384/512
	PublicKeys map[string]crypto.PublicKey // kid → RSA・ECDSA の公開鍵（kid が無いトークンは "" で引く）
	JWKSURL    string                      // JWKS（RSA・EC）。定期的に取り直し、知らない kid が来たら取り直す

	// Algorithms は受け付けるアルゴリズム。省略時は鍵の種類から決める（HMAC → HS256、公開鍵・JWKS → RS256 と ES256）。
	Algorithms []string

	TenantClaim  string // 既定 "tenant_id"
	RolesClaim   string // 既定 "roles"（文字列の配列、またはカンマ・空白区切りの文字列）
	SubjectClaim string // 既定 "sub"

	Leeway      time.Duration // 時刻の許容誤差（既定 30 秒）
	JWKSRefresh time.Duration // JWKS を取り直す間隔（既定 10 分）
	HTTPClient  *http.Client  // JWKS の取得に使う（既定はタイムアウト 5 秒）

	// AllowAnonymous なら、Authorization ヘッダーが無いリクエストを匿名（nil, nil）として通す。
	// 偽のトークン・期限切れのトークンは常に 401。
	AllowAnonymous bool

	// Claims は検証済みのクレームから Principal を仕上げる（アプリの主体を Principal.Data に入れる、
	// token_use などアプリ固有のクレームを検査する）。エラーを返すと 401。署名・期限・iss・aud の検証の後に呼ぶ。
	Claims func(claims map[string]any, p *gqllite.Principal) error

	now func() time.Time // テスト用
}

// ErrNoToken は Authorization ヘッダーが無い（AllowAnonymous が false のとき）。
var ErrNoToken = errors.New("jwtauth: missing bearer token")

// New は Authenticator を作る。設定の誤りはここで返す。
func New(cfg Config) (gqllite.Authenticator, error) {
	v, err := newVerifier(cfg)
	if err != nil {
		return nil, err
	}
	return v.authenticate, nil
}

type verifier struct {
	cfg    Config
	parser *jwt.Parser
	jwks   *jwksCache
}

func newVerifier(cfg Config) (*verifier, error) {
	if cfg.Issuer == "" || cfg.Audience == "" {
		return nil, errors.New("jwtauth: Issuer and Audience are required")
	}
	if len(cfg.HMACSecret) == 0 && len(cfg.PublicKeys) == 0 && cfg.JWKSURL == "" {
		return nil, errors.New("jwtauth: set HMACSecret, PublicKeys or JWKSURL")
	}
	if len(cfg.HMACSecret) > 0 && len(cfg.HMACSecret) < 32 {
		return nil, errors.New("jwtauth: HMACSecret must be at least 32 bytes")
	}
	if cfg.TenantClaim == "" {
		cfg.TenantClaim = "tenant_id"
	}
	if cfg.RolesClaim == "" {
		cfg.RolesClaim = "roles"
	}
	if cfg.SubjectClaim == "" {
		cfg.SubjectClaim = "sub"
	}
	if cfg.Leeway == 0 {
		cfg.Leeway = 30 * time.Second
	}
	if cfg.JWKSRefresh == 0 {
		cfg.JWKSRefresh = 10 * time.Minute
	}
	if cfg.HTTPClient == nil {
		cfg.HTTPClient = &http.Client{Timeout: 5 * time.Second}
	}
	if cfg.now == nil {
		cfg.now = time.Now
	}
	algs := cfg.Algorithms
	if len(algs) == 0 {
		if len(cfg.HMACSecret) > 0 {
			algs = append(algs, "HS256")
		}
		if len(cfg.PublicKeys) > 0 || cfg.JWKSURL != "" {
			algs = append(algs, "RS256", "ES256")
		}
	}
	for _, a := range algs {
		if m := jwt.GetSigningMethod(a); m == nil || a == "none" {
			return nil, fmt.Errorf("jwtauth: unsupported algorithm %q", a)
		}
	}
	v := &verifier{cfg: cfg}
	v.parser = jwt.NewParser(
		jwt.WithValidMethods(algs),
		jwt.WithIssuer(cfg.Issuer),
		jwt.WithAudience(cfg.Audience),
		jwt.WithExpirationRequired(),
		jwt.WithIssuedAt(),
		jwt.WithLeeway(cfg.Leeway),
		jwt.WithTimeFunc(cfg.now),
	)
	if cfg.JWKSURL != "" {
		v.jwks = &jwksCache{url: cfg.JWKSURL, client: cfg.HTTPClient, refresh: cfg.JWKSRefresh, now: cfg.now}
	}
	return v, nil
}

func (v *verifier) authenticate(r *http.Request) (*gqllite.Principal, error) {
	h := r.Header.Get("Authorization")
	if h == "" {
		if v.cfg.AllowAnonymous {
			return nil, nil
		}
		return nil, ErrNoToken
	}
	scheme, raw, ok := strings.Cut(h, " ")
	if !ok || !strings.EqualFold(scheme, "Bearer") || strings.TrimSpace(raw) == "" {
		return nil, errors.New("jwtauth: Authorization must be a Bearer token")
	}
	return v.verify(r.Context(), strings.TrimSpace(raw))
}

func (v *verifier) verify(ctx context.Context, raw string) (*gqllite.Principal, error) {
	claims := jwt.MapClaims{}
	_, err := v.parser.ParseWithClaims(raw, claims, func(t *jwt.Token) (any, error) { return v.key(ctx, t) })
	if err != nil {
		return nil, fmt.Errorf("jwtauth: %w", err)
	}
	tenant, _ := claims[v.cfg.TenantClaim].(string)
	if strings.TrimSpace(tenant) == "" {
		return nil, fmt.Errorf("jwtauth: claim %q is missing", v.cfg.TenantClaim)
	}
	sub, _ := claims[v.cfg.SubjectClaim].(string)
	p := &gqllite.Principal{Subject: sub, TenantID: tenant, Roles: roles(claims[v.cfg.RolesClaim])}
	if v.cfg.Claims != nil {
		if err := v.cfg.Claims(claims, p); err != nil {
			return nil, fmt.Errorf("jwtauth: %w", err)
		}
	}
	return p, nil
}

func roles(v any) []string {
	var out []string
	switch x := v.(type) {
	case []any:
		for _, r := range x {
			if s, ok := r.(string); ok && s != "" {
				out = append(out, s)
			}
		}
	case string:
		out = strings.FieldsFunc(x, func(r rune) bool { return r == ',' || r == ' ' })
	}
	return out
}

// key はトークンのアルゴリズムに合う鍵を返す（HS* に公開鍵を、RS*・ES* に HMAC の秘密を使わない）。
func (v *verifier) key(ctx context.Context, t *jwt.Token) (any, error) {
	kid, _ := t.Header["kid"].(string)
	switch t.Method.(type) {
	case *jwt.SigningMethodHMAC:
		if len(v.cfg.HMACSecret) == 0 {
			return nil, errors.New("no HMAC secret")
		}
		return v.cfg.HMACSecret, nil
	case *jwt.SigningMethodRSA, *jwt.SigningMethodECDSA, *jwt.SigningMethodRSAPSS:
		if k, ok := v.cfg.PublicKeys[kid]; ok {
			return checkKey(t.Method, k)
		}
		if v.jwks != nil {
			k, err := v.jwks.get(ctx, kid)
			if err != nil {
				return nil, err
			}
			return checkKey(t.Method, k)
		}
		return nil, fmt.Errorf("unknown key id %q", kid)
	}
	return nil, fmt.Errorf("unsupported algorithm %s", t.Method.Alg())
}

func checkKey(m jwt.SigningMethod, k crypto.PublicKey) (any, error) {
	switch m.(type) {
	case *jwt.SigningMethodRSA, *jwt.SigningMethodRSAPSS:
		if rk, ok := k.(*rsa.PublicKey); ok {
			return rk, nil
		}
	case *jwt.SigningMethodECDSA:
		if ek, ok := k.(*ecdsa.PublicKey); ok {
			return ek, nil
		}
	}
	return nil, fmt.Errorf("key type does not match %s", m.Alg())
}

// ==== JWKS ====

type jwksCache struct {
	url     string
	client  *http.Client
	refresh time.Duration
	now     func() time.Time

	mu        sync.Mutex
	keys      map[string]crypto.PublicKey
	fetched   time.Time
	lastTried time.Time
}

// minRefetch は知らない kid による取り直しの最短間隔（偽の kid で JWKS のサーバーを叩かせない）。
const minRefetch = 30 * time.Second

func (c *jwksCache) get(ctx context.Context, kid string) (crypto.PublicKey, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	now := c.now()
	stale := c.keys == nil || now.Sub(c.fetched) > c.refresh
	_, known := c.keys[kid]
	if stale || (!known && now.Sub(c.lastTried) > minRefetch) {
		c.lastTried = now
		keys, err := c.fetch(ctx)
		if err != nil && c.keys == nil {
			return nil, err
		}
		if err == nil {
			c.keys, c.fetched = keys, now
		}
	}
	if k, ok := c.keys[kid]; ok {
		return k, nil
	}
	return nil, fmt.Errorf("unknown key id %q", kid)
}

type jwk struct {
	Kty string `json:"kty"`
	Kid string `json:"kid"`
	Use string `json:"use"`
	N   string `json:"n"`
	E   string `json:"e"`
	Crv string `json:"crv"`
	X   string `json:"x"`
	Y   string `json:"y"`
}

func (c *jwksCache) fetch(ctx context.Context) (map[string]crypto.PublicKey, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, c.url, nil)
	if err != nil {
		return nil, err
	}
	res, err := c.client.Do(req)
	if err != nil {
		return nil, fmt.Errorf("jwks: %w", err)
	}
	defer res.Body.Close()
	if res.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("jwks: status %d", res.StatusCode)
	}
	var set struct {
		Keys []jwk `json:"keys"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(nil, res.Body, 1<<20)).Decode(&set); err != nil {
		return nil, fmt.Errorf("jwks: %w", err)
	}
	return parseJWKS(set.Keys)
}

// parseJWKS は JWK の配列から公開鍵を作る（署名用の RSA・EC のみ。ほかは読み飛ばす）。
func parseJWKS(keys []jwk) (map[string]crypto.PublicKey, error) {
	out := map[string]crypto.PublicKey{}
	for _, k := range keys {
		if k.Use != "" && k.Use != "sig" {
			continue
		}
		var pk crypto.PublicKey
		var err error
		switch k.Kty {
		case "RSA":
			pk, err = rsaKey(k)
		case "EC":
			pk, err = ecKey(k)
		default:
			continue
		}
		if err != nil {
			return nil, fmt.Errorf("jwks: key %q: %w", k.Kid, err)
		}
		out[k.Kid] = pk
	}
	return out, nil
}

func b64(s string) (*big.Int, error) {
	b, err := base64.RawURLEncoding.DecodeString(s)
	if err != nil {
		return nil, err
	}
	return new(big.Int).SetBytes(b), nil
}

func rsaKey(k jwk) (*rsa.PublicKey, error) {
	n, err := b64(k.N)
	if err != nil {
		return nil, err
	}
	e, err := b64(k.E)
	if err != nil {
		return nil, err
	}
	if n.BitLen() < 2048 {
		return nil, errors.New("RSA key shorter than 2048 bits")
	}
	if !e.IsInt64() || e.Int64() < 3 || e.Int64() > 1<<31 {
		return nil, errors.New("bad RSA exponent")
	}
	return &rsa.PublicKey{N: n, E: int(e.Int64())}, nil
}

func ecKey(k jwk) (*ecdsa.PublicKey, error) {
	var curve elliptic.Curve
	switch k.Crv {
	case "P-256":
		curve = elliptic.P256()
	case "P-384":
		curve = elliptic.P384()
	case "P-521":
		curve = elliptic.P521()
	default:
		return nil, fmt.Errorf("unsupported curve %q", k.Crv)
	}
	x, err := b64(k.X)
	if err != nil {
		return nil, err
	}
	y, err := b64(k.Y)
	if err != nil {
		return nil, err
	}
	pk := &ecdsa.PublicKey{Curve: curve, X: x, Y: y}
	if !curve.IsOnCurve(x, y) {
		return nil, errors.New("point is not on the curve")
	}
	return pk, nil
}
