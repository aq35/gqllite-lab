package jwtauth

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/rsa"
	"encoding/base64"
	"encoding/json"
	"math/big"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/golang-jwt/jwt/v5"
)

var (
	now    = time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
	secret = []byte("0123456789abcdef0123456789abcdef")
)

func claims(mod func(jwt.MapClaims)) jwt.MapClaims {
	c := jwt.MapClaims{
		"iss": "https://auth.test/", "aud": "gqllite", "sub": "u1",
		"tenant_id": "t1", "roles": []string{"ADMIN", "VIEWER"},
		"iat": now.Add(-time.Minute).Unix(), "exp": now.Add(time.Hour).Unix(),
	}
	if mod != nil {
		mod(c)
	}
	return c
}

func sign(t *testing.T, m jwt.SigningMethod, key any, kid string, c jwt.MapClaims) string {
	t.Helper()
	tok := jwt.NewWithClaims(m, c)
	if kid != "" {
		tok.Header["kid"] = kid
	}
	s, err := tok.SignedString(key)
	if err != nil {
		t.Fatal(err)
	}
	return s
}

func request(token string) *http.Request {
	r := httptest.NewRequest(http.MethodPost, "/graphql", nil)
	if token != "" {
		r.Header.Set("Authorization", "Bearer "+token)
	}
	return r
}

func base(cfg Config) Config {
	cfg.Issuer, cfg.Audience, cfg.now = "https://auth.test/", "gqllite", func() time.Time { return now }
	return cfg
}

func TestHMAC(t *testing.T) {
	v, err := newVerifier(base(Config{HMACSecret: secret}))
	if err != nil {
		t.Fatal(err)
	}
	p, err := v.authenticate(request(sign(t, jwt.SigningMethodHS256, secret, "", claims(nil))))
	if err != nil || p.TenantID != "t1" || p.Subject != "u1" || strings.Join(p.Roles, ",") != "ADMIN,VIEWER" {
		t.Fatalf("p = %+v, err = %v", p, err)
	}
	// 文字列のロール
	p, err = v.authenticate(request(sign(t, jwt.SigningMethodHS256, secret, "", claims(func(c jwt.MapClaims) { c["roles"] = "A, B" }))))
	if err != nil || strings.Join(p.Roles, ",") != "A,B" {
		t.Errorf("roles = %v %v", p, err)
	}

	bad := map[string]string{
		"wrong secret": sign(t, jwt.SigningMethodHS256, []byte("another-secret-another-secret-xx"), "", claims(nil)),
		"expired":      sign(t, jwt.SigningMethodHS256, secret, "", claims(func(c jwt.MapClaims) { c["exp"] = now.Add(-time.Hour).Unix() })),
		"no exp":       sign(t, jwt.SigningMethodHS256, secret, "", claims(func(c jwt.MapClaims) { delete(c, "exp") })),
		"future nbf":   sign(t, jwt.SigningMethodHS256, secret, "", claims(func(c jwt.MapClaims) { c["nbf"] = now.Add(time.Hour).Unix() })),
		"issuer":       sign(t, jwt.SigningMethodHS256, secret, "", claims(func(c jwt.MapClaims) { c["iss"] = "https://evil/" })),
		"audience":     sign(t, jwt.SigningMethodHS256, secret, "", claims(func(c jwt.MapClaims) { c["aud"] = "other" })),
		"no tenant":    sign(t, jwt.SigningMethodHS256, secret, "", claims(func(c jwt.MapClaims) { delete(c, "tenant_id") })),
		"HS512":        sign(t, jwt.SigningMethodHS512, secret, "", claims(nil)), // 許可していないアルゴリズム
		"none":         sign(t, jwt.SigningMethodNone, jwt.UnsafeAllowNoneSignatureType, "", claims(nil)),
		"garbage":      "abc.def.ghi",
	}
	for name, tok := range bad {
		if p, err := v.authenticate(request(tok)); err == nil {
			t.Errorf("%s: accepted %+v", name, p)
		}
	}
	if _, err := v.authenticate(request("")); err != ErrNoToken {
		t.Errorf("missing token: %v", err)
	}
	r := request("")
	r.Header.Set("Authorization", "Basic dTpw")
	if _, err := v.authenticate(r); err == nil {
		t.Error("basic auth accepted")
	}
	anon, _ := newVerifier(base(Config{HMACSecret: secret, AllowAnonymous: true}))
	if p, err := anon.authenticate(request("")); p != nil || err != nil {
		t.Errorf("anonymous: %v %v", p, err)
	}
}

func TestConfigErrors(t *testing.T) {
	for name, cfg := range map[string]Config{
		"no issuer":    {Audience: "a", HMACSecret: secret},
		"no key":       base(Config{}),
		"short secret": base(Config{HMACSecret: []byte("short")}),
		"alg none":     base(Config{HMACSecret: secret, Algorithms: []string{"none"}}),
	} {
		if _, err := New(cfg); err == nil {
			t.Errorf("%s: expected an error", name)
		}
	}
}

func jwkRSA(kid string, k *rsa.PublicKey) map[string]string {
	return map[string]string{"kty": "RSA", "kid": kid, "use": "sig",
		"n": base64.RawURLEncoding.EncodeToString(k.N.Bytes()),
		"e": base64.RawURLEncoding.EncodeToString(big.NewInt(int64(k.E)).Bytes())}
}

func jwkEC(kid string, k *ecdsa.PublicKey) map[string]string {
	return map[string]string{"kty": "EC", "kid": kid, "crv": "P-256",
		"x": base64.RawURLEncoding.EncodeToString(k.X.FillBytes(make([]byte, 32))),
		"y": base64.RawURLEncoding.EncodeToString(k.Y.FillBytes(make([]byte, 32)))}
}

func TestJWKS(t *testing.T) {
	rsa1, _ := rsa.GenerateKey(rand.Reader, 2048)
	rsa2, _ := rsa.GenerateKey(rand.Reader, 2048)
	ec1, _ := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	var keys atomic.Value
	keys.Store([]map[string]string{jwkRSA("r1", &rsa1.PublicKey), jwkEC("e1", &ec1.PublicKey)})
	var hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		_ = json.NewEncoder(w).Encode(map[string]any{"keys": keys.Load()})
	}))
	defer srv.Close()

	clock := now
	cfg := base(Config{JWKSURL: srv.URL})
	cfg.now = func() time.Time { return clock }
	v, err := newVerifier(cfg)
	if err != nil {
		t.Fatal(err)
	}
	for name, tok := range map[string]string{
		"RS256": sign(t, jwt.SigningMethodRS256, rsa1, "r1", claims(nil)),
		"ES256": sign(t, jwt.SigningMethodES256, ec1, "e1", claims(nil)),
	} {
		if _, err := v.authenticate(request(tok)); err != nil {
			t.Errorf("%s: %v", name, err)
		}
	}
	if hits.Load() != 1 {
		t.Errorf("jwks fetched %d times", hits.Load())
	}
	// 鍵の種類とアルゴリズムの取り違え（RSA の kid で ES256）・HS256 に公開鍵を使わせる攻撃は拒否する
	for name, tok := range map[string]string{
		"kid/alg mismatch": sign(t, jwt.SigningMethodES256, ec1, "r1", claims(nil)),
		"HS256 confusion":  sign(t, jwt.SigningMethodHS256, []byte(jwkRSA("r1", &rsa1.PublicKey)["n"]), "r1", claims(nil)),
	} {
		if _, err := v.authenticate(request(tok)); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}

	// 鍵のローテーション: 知らない kid が来たら取り直す（ただし短い間隔では取り直さない）
	keys.Store([]map[string]string{jwkRSA("r2", &rsa2.PublicKey)})
	tok2 := sign(t, jwt.SigningMethodRS256, rsa2, "r2", claims(nil))
	if _, err := v.authenticate(request(tok2)); err == nil {
		t.Error("refetched too early")
	}
	clock = clock.Add(time.Minute)
	if _, err := v.authenticate(request(tok2)); err != nil {
		t.Errorf("after rotation: %v", err)
	}
	if _, err := v.authenticate(request(sign(t, jwt.SigningMethodRS256, rsa1, "r1", claims(nil)))); err == nil {
		t.Error("removed key still accepted")
	}
}
