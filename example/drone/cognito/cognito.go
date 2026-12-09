// Package cognito は Amazon Cognito のユーザープールの ID トークンを検証し、gqllite.Principal を作る
// （gqllite.Authenticator に合わせるアダプター）。
//
//	auth, err := cognito.New(cognito.Config{Region: "ap-northeast-1", UserPoolID: "ap-northeast-1_XXXX", ClientID: "..."})
//	h := gqllite.NewHandler(eng, auth, logger)
//
// 受け付けるのは ID トークンだけ（token_use = "id"、RS256、iss = ユーザープール、aud = アプリクライアント）。
// カスタム属性 custom:tenant_id・custom:role・custom:assigned_drone_id から、アプリの主体（authz.Principal）を作って
// Principal.Data に入れる。Principal.Roles にはロールを 1 つ入れる（計画のキャッシュのキーに使われる）。
package cognito

import (
	"crypto"
	"errors"
	"fmt"
	"strings"

	"github.com/aq35/gqllite-lab/example/drone/authz"
	"github.com/aq35/gqllite-lab/gqllite"
	"github.com/aq35/gqllite-lab/gqllite/jwtauth"
)

// クレーム名（Cognito のカスタム属性）。
const (
	ClaimTenant   = "custom:tenant_id"
	ClaimRole     = "custom:role"
	ClaimAssigned = "custom:assigned_drone_id"
)

// Config はユーザープールの設定。
type Config struct {
	Region     string
	UserPoolID string
	ClientID   string // ID トークンの aud

	// PublicKeys を指定すると JWKS を取りに行かない（テスト・閉じた環境用）。kid → RSA 公開鍵
	PublicKeys map[string]crypto.PublicKey
}

// Issuer はユーザープールの iss。
func (c Config) Issuer() string {
	return fmt.Sprintf("https://cognito-idp.%s.amazonaws.com/%s", c.Region, c.UserPoolID)
}

// New は Authenticator を作る。
func New(cfg Config) (gqllite.Authenticator, error) {
	if cfg.Region == "" || cfg.UserPoolID == "" || cfg.ClientID == "" {
		return nil, errors.New("cognito: Region, UserPoolID and ClientID are required")
	}
	jc := jwtauth.Config{
		Issuer:      cfg.Issuer(),
		Audience:    cfg.ClientID,
		Algorithms:  []string{"RS256"},
		TenantClaim: ClaimTenant,
		RolesClaim:  ClaimRole,
		Claims:      toPrincipal,
	}
	if cfg.PublicKeys != nil {
		jc.PublicKeys = cfg.PublicKeys
	} else {
		jc.JWKSURL = cfg.Issuer() + "/.well-known/jwks.json"
	}
	return jwtauth.New(jc)
}

func toPrincipal(claims map[string]any, p *gqllite.Principal) error {
	if use, _ := claims["token_use"].(string); use != "id" {
		return errors.New("cognito: only ID tokens are accepted")
	}
	role, _ := claims[ClaimRole].(string)
	role = strings.TrimSpace(role)
	assigned, _ := claims[ClaimAssigned].(string)
	p.Roles = nil
	if role != "" {
		p.Roles = []string{role}
	}
	// 知らないロールもそのまま入れる（Guard が何も見せない）
	p.Data = authz.Principal{Subject: p.Subject, TenantID: p.TenantID, Role: authz.Role(role), AssignedDroneID: strings.TrimSpace(assigned)}
	return nil
}
