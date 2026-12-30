package store

import (
	"errors"
	"testing"

	mysqlDriver "github.com/go-sql-driver/mysql"
)

// codeErr 模拟带 Code() 的 SQLite 驱动错误（modernc *sqlite.Error 的形状）。
type codeErr struct{ code int }

func (e codeErr) Error() string { return "sqlite code error" }
func (e codeErr) Code() int     { return e.code }

// TestIsCloudBagRetryableError 锁竞争/死锁错误识别：1213/1205、SQLite BUSY/LOCKED
// （含扩展码低字节）可重试；重复键、普通错误不可重试。
func TestIsCloudBagRetryableError(t *testing.T) {
	for _, tc := range []struct {
		name string
		err  error
		want bool
	}{
		{"nil", nil, false},
		{"mysql-deadlock-1213", &mysqlDriver.MySQLError{Number: 1213, Message: "Deadlock found when trying to get lock"}, true},
		{"mysql-lock-wait-1205", &mysqlDriver.MySQLError{Number: 1205, Message: "Lock wait timeout exceeded"}, true},
		{"mysql-record-changed-1020", &mysqlDriver.MySQLError{Number: 1020, Message: "Record has changed since last read"}, true},
		{"mysql-duplicate-1062", &mysqlDriver.MySQLError{Number: 1062, Message: "Duplicate entry"}, false},
		{"sqlite-busy-5", codeErr{code: 5}, true},
		{"sqlite-locked-6", codeErr{code: 6}, true},
		{"sqlite-busy-snapshot-517", codeErr{code: 517}, true},
		{"sqlite-locked-sharedcache-262", codeErr{code: 262}, true},
		{"sqlite-constraint-19", codeErr{code: 19}, false},
		{"busy-string-fallback", errors.New("database is locked (5) (SQLITE_BUSY)"), true},
		{"table-locked-string", errors.New("database table is locked"), true},
		{"plain", errors.New("对象登记失败"), false},
	} {
		if got := IsCloudBagRetryableError(tc.err); got != tc.want {
			t.Errorf("%s: got %v want %v", tc.name, got, tc.want)
		}
	}
}

// TestRetryCloudBagLockConflictBounded 有界重放语义：只在可重试错误上重试、
// 成功即止、耗尽返回最后错误、真实错误一次即止（绝不吞错）。
func TestRetryCloudBagLockConflictBounded(t *testing.T) {
	deadlock := &mysqlDriver.MySQLError{Number: 1213, Message: "Deadlock found"}
	realErr := errors.New("列不存在")

	// 前两次死锁、第三次成功 → 无错返回且恰好调用 3 次。
	calls := 0
	if err := RetryCloudBagLockConflict(4, func() error {
		calls++
		if calls < 3 {
			return deadlock
		}
		return nil
	}); err != nil {
		t.Fatalf("重试后应成功，实际 %v", err)
	}
	if calls != 3 {
		t.Fatalf("应调用 3 次，实际 %d", calls)
	}

	// 持续死锁 → 有界耗尽，返回最后错误。
	calls = 0
	err := RetryCloudBagLockConflict(4, func() error {
		calls++
		return deadlock
	})
	if !errors.Is(err, deadlock) {
		t.Fatalf("耗尽后应返回死锁错误，实际 %v", err)
	}
	if calls != 4 {
		t.Fatalf("应调用 4 次（有界），实际 %d", calls)
	}

	// 真实错误 → 第一次就返回，不重试。
	calls = 0
	if err := RetryCloudBagLockConflict(4, func() error {
		calls++
		return realErr
	}); !errors.Is(err, realErr) {
		t.Fatalf("真实错误应原样返回，实际 %v", err)
	}
	if calls != 1 {
		t.Fatalf("真实错误不得重试，实际调用 %d 次", calls)
	}
}
