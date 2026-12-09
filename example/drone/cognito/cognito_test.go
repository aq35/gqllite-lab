package cognito

import (
	"crypto"
	"crypto/rand"
	"crypto/rsa"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/golang-jwt/jwt/v5"

	"github.com/aq35/gqllite-lab/example/drone/authz"
)

func TestCognitoIDToken(t *testing.T) {
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	cfg := Config{Region: "ap-northeast-1", UserPoolID: "ap-northeast-1_test", ClientID: "client", PublicKeys: map[string]crypto.PublicKey{"k1": &key.PublicKey}}
	auth, err := New(cfg)
	if err != nil {
		t.Fatal(err)
	}
	sign := func(m jwt.MapClaims, method jwt.SigningMethod, k any) string {
		base := jwt.MapClaims{"iss": cfg.Issuer(), "aud": "client", "sub": "u1", "exp": time.Now().Add(time.Hour).Unix(), "token_use": "id",
			ClaimTenant: "t1", ClaimRole: "Operator", ClaimAssigned: "d1"}
		for k, v := range m {
			base[k] = v
		}
		tok := jwt.NewWithClaims(method, base)
		tok.Header["kid"] = "k1"
		s, err := tok.SignedString(k)
		if err != nil {
			t.Fatal(err)
		}
		return s
	}
	call := func(tok string) error {
		r := httptest.NewRequest("POST", "/graphql", nil)
		r.Header.Set("Authorization", "Bearer "+tok)
		p, err := auth(r)
		if err == nil {
			ap := p.Data.(authz.Principal)
			if p.TenantID != "t1" || ap.Role != authz.Operator || ap.AssignedDroneID != "d1" || len(p.Roles) != 1 || p.Roles[0] != "Operator" {
				t.Errorf("principal = %+v / %+v", p, ap)
			}
		}
		return err
	}
	if err := call(sign(nil, jwt.SigningMethodRS256, key)); err != nil {
		t.Fatalf("valid token: %v", err)
	}
	if call(sign(jwt.MapClaims{"token_use": "access"}, jwt.SigningMethodRS256, key)) == nil {
		t.Error("access token accepted")
	}
	if call(sign(jwt.MapClaims{"aud": "other"}, jwt.SigningMethodRS256, key)) == nil {
		t.Error("wrong audience accepted")
	}
	if call(sign(jwt.MapClaims{ClaimTenant: ""}, jwt.SigningMethodRS256, key)) == nil {
		t.Error("missing tenant accepted")
	}
	if call(sign(nil, jwt.SigningMethodHS256, []byte("secret"))) == nil {
		t.Error("HS256 accepted")
	}
}
