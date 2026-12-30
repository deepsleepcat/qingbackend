package platform

import (
	"errors"
	"strings"
	"time"

	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

var (
	ErrOperationsDenied    = errors.New("permission denied")
	ErrOperationsState     = errors.New("invalid user state")
	ErrOperationsAmbiguous = errors.New("ambiguous login identity")
)

type OperationsUser struct {
	ID            int        `json:"id"`
	Username      string     `json:"username"`
	Email         string     `json:"email"`
	Role          int        `json:"role"`
	Status        int        `json:"-"`
	State         string     `json:"status" gorm:"-"`
	CreatedAt     int64      `json:"created_at"`
	LastLoginAt   int64      `json:"last_login_at"`
	LoginFailures int64      `json:"login_failures"`
	DeletedAt     *time.Time `json:"-"`
	AuthVersion   int64      `json:"-"`
}

func (OperationsUser) TableName() string { return "users" }

func (u OperationsUser) state() string {
	if u.DeletedAt != nil {
		return "deleted"
	}
	if u.Status == UserStatusEnabled {
		return "active"
	}
	return "banned"
}

func operationsUserColumns(db *gorm.DB) string {
	columns := []string{"id", "username", "role", "status", "deleted_at"}
	if db.Migrator().HasColumn(&OperationsUser{}, "auth_version") {
		columns = append(columns, "auth_version")
	}
	return strings.Join(columns, ", ")
}

func ListOperationsUsers(db *gorm.DB, q, field, state string, before int64, limit int) ([]OperationsUser, error) {
	columns := []string{"id", "username", "email", "role", "status", "deleted_at"}
	if db.Migrator().HasColumn(&OperationsUser{}, "created_at") {
		columns = append(columns, "created_at")
	}
	if db.Migrator().HasColumn(&OperationsUser{}, "last_login_at") {
		columns = append(columns, "last_login_at")
	}
	query := db.Model(&OperationsUser{}).Select(strings.Join(columns, ", "))
	if before > 0 {
		query = query.Where("id < ?", before)
	}
	if q != "" {
		col := "username"
		if field == "email" {
			col = "email"
		}
		query = query.Where(col+" LIKE ? ESCAPE '!'", strings.NewReplacer("!", "!!", "%", "!%", "_", "!_").Replace(q)+"%")
	}
	switch state {
	case "active":
		query = query.Where("deleted_at IS NULL AND status = ?", UserStatusEnabled)
	case "banned":
		query = query.Where("deleted_at IS NULL AND (status <> ? OR status IS NULL)", UserStatusEnabled)
	case "deleted":
		query = query.Where("deleted_at IS NOT NULL")
	}
	var users []OperationsUser
	if err := query.Order("id DESC").Limit(limit).Find(&users).Error; err != nil {
		return nil, err
	}
	for i := range users {
		users[i].State = users[i].state()
	}
	return users, nil
}

func FindOperationsLogin(db *gorm.DB, identity string) (OperationsUser, error) {
	var user OperationsUser
	identity = strings.TrimSpace(identity)
	if identity == "" {
		return user, gorm.ErrRecordNotFound
	}
	columns := operationsUserColumns(db)
	err := db.Model(&OperationsUser{}).Select(columns).Where("username = ?", identity).Take(&user).Error
	if errors.Is(err, gorm.ErrRecordNotFound) && strings.Contains(identity, "@") {
		var candidates []OperationsUser
		err = db.Model(&OperationsUser{}).Select(columns).Where("email = ?", identity).Order("id ASC").Limit(2).Find(&candidates).Error
		if err == nil {
			switch len(candidates) {
			case 0:
				return user, gorm.ErrRecordNotFound
			case 1:
				user = candidates[0]
			default:
				return user, ErrOperationsAmbiguous
			}
		}
	}
	return user, err
}

func GetOperationsUser(db *gorm.DB, id int) (OperationsUser, error) {
	var user OperationsUser
	err := db.Model(&OperationsUser{}).Select(operationsUserColumns(db)).Take(&user, id).Error
	return user, err
}

func LockOperationsUser(tx *gorm.DB, id int) (OperationsUser, error) {
	return GetOperationsUser(tx.Clauses(clause.Locking{Strength: "UPDATE"}), id)
}

func LockOperationsUsers(tx *gorm.DB, actorID, targetID int) (OperationsUser, OperationsUser, error) {
	var actor, target OperationsUser
	var rows []OperationsUser
	err := tx.Model(&OperationsUser{}).Select(operationsUserColumns(tx)).Where("id IN ?", []int{actorID, targetID}).Order("id").Clauses(clause.Locking{Strength: "UPDATE"}).Find(&rows).Error
	for _, row := range rows {
		if row.ID == actorID {
			actor = row
		}
		if row.ID == targetID {
			target = row
		}
	}
	return actor, target, err
}

func (u OperationsUser) Active() bool { return u.state() == "active" }

func (u OperationsUser) CanOperate() bool {
	return u.Active() && (u.Role == RoleAdminUser || u.Role == RoleRootUser)
}

func (u OperationsUser) CanManage(target OperationsUser) bool {
	return u.CanOperate() && target.ID > 0 && u.ID != target.ID && u.Role > target.Role
}

func (u OperationsUser) CanResetPassword() bool {
	return u.Active() && u.Role == RoleRootUser
}

func UpdateOperationsUser(tx *gorm.DB, actor, target OperationsUser, action, hash string) error {
	if !actor.CanManage(target) {
		return ErrOperationsDenied
	}
	state := target.state()
	patch := map[string]any{"access_token": nil}
	if tx.Migrator().HasColumn(&OperationsUser{}, "auth_version") {
		patch["auth_version"] = gorm.Expr("auth_version + 1")
	}
	switch action {
	case "ban":
		if state != "active" {
			return ErrOperationsState
		}
		patch["status"] = UserStatusDisabled
	case "unban":
		if state != "banned" {
			return ErrOperationsState
		}
		patch["status"] = UserStatusEnabled
	case "archive":
		if state == "deleted" {
			return ErrOperationsState
		}
		patch["deleted_at"] = time.Now().UTC()
	case "restore":
		if state != "deleted" {
			return ErrOperationsState
		}
		patch["deleted_at"] = nil
	case "reset-password":
		if !actor.CanResetPassword() {
			return ErrOperationsDenied
		}
		if state == "deleted" || hash == "" {
			return ErrOperationsState
		}
		patch["password"] = hash
	default:
		return ErrOperationsState
	}
	return tx.Model(&OperationsUser{}).Where("id = ?", target.ID).Updates(patch).Error
}
