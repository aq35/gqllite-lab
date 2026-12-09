// Package authz はアプリの主体と認可（サンプル）。gqllite には依存しない。
//
// 規則（コマンド側の Guard と同じ考え方を、読み取りに当てはめたもの）:
//   - Admin はテナント内のすべての機体を見られる
//   - Operator は担当の機体（AssignedDroneID）だけを見られる。担当が無ければ何も見られない
//   - それ以外のロール・ロールの無い主体は何も見られない
//
// テナントの分離はこの外（取得元がテナントで絞る）で行う。
package authz

// Role はアプリのロール。
type Role string

const (
	Operator Role = "Operator"
	Admin    Role = "Admin"
)

// Principal はアプリの主体（Cognito の ID トークンのクレームから作る）。
type Principal struct {
	Subject         string
	TenantID        string
	Role            Role
	AssignedDroneID string // Operator の担当機体（無ければ空）
}

// Guard は「この主体はどの機体を見てよいか」を決める。
type Guard struct{}

// Visible は見てよい機体。all が true ならテナント内のすべて。all が false なら ids だけ（空なら何も見られない）。
func (Guard) Visible(p Principal) (ids []string, all bool) {
	switch p.Role {
	case Admin:
		return nil, true
	case Operator:
		if p.AssignedDroneID != "" {
			return []string{p.AssignedDroneID}, false
		}
	}
	return nil, false
}

// CanView は機体 1 つを見てよいか。
func (g Guard) CanView(p Principal, droneID string) bool {
	ids, all := g.Visible(p)
	if all {
		return true
	}
	for _, id := range ids {
		if id == droneID {
			return true
		}
	}
	return false
}

// 権限（フィールド単位）。ロールから決まる。
const (
	PermSerialRead      = "drone.serial:read"
	PermMaintenanceRead = "drone.maintenance:read"
)

var rolePermissions = map[Role][]string{
	Admin:    {PermSerialRead, PermMaintenanceRead},
	Operator: {PermSerialRead},
}

// HasPermission は主体がその権限を持つか。
func HasPermission(p Principal, perm string) bool {
	for _, x := range rolePermissions[p.Role] {
		if x == perm {
			return true
		}
	}
	return false
}
