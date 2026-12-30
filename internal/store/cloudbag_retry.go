package store

import (
	"errors"
	"strings"
	"time"

	mysqlDriver "github.com/go-sql-driver/mysql"
)

// 云书包锁冲突的有界重试。MySQL/MariaDB 的死锁（1213）与锁等待超时（1205）、SQLite 的
// BUSY/LOCKED（含 BUSY_SNAPSHOT）都会**整笔回滚当前事务/语句**，属于可安全重放的瞬时
// 错误；识别它们做有界重试，其余错误立即失败，绝不吞掉真实错误。
//
// 适用面：只包「整笔可重放」的最小单元（单条 claim、单条事务），调用方不得在闭包外
// 依赖已回滚事务的中间结果。

// IsCloudBagRetryableError 判断错误是否属于锁竞争/死锁类瞬时错误：
//   - MySQL/MariaDB：Error 1213（Deadlock）、1205（Lock wait timeout）、
//     1020（Record has changed since last read, "try restarting transaction"——
//     MariaDB 在「一致读后该行被并发事务改动，再做加锁读/DELETE」时抛出，实测于
//     GC 初选后并发加注的复查；整笔事务已回滚，可安全重放）；
//   - SQLite：基础码 SQLITE_BUSY(5)/SQLITE_LOCKED(6)，含扩展码 BUSY_SNAPSHOT(517)、
//     LOCKED_SHAREDCACHE(262) 等（低字节即基础码）；
//   - 兜底字符串匹配（驱动包装/转译后仍可识别）。
func IsCloudBagRetryableError(err error) bool {
	if err == nil {
		return false
	}
	var mysqlErr *mysqlDriver.MySQLError
	if errors.As(err, &mysqlErr) {
		switch mysqlErr.Number {
		case 1213, 1205, 1020:
			return true
		}
		return false
	}
	var coder interface{ Code() int }
	if errors.As(err, &coder) {
		switch coder.Code() & 0xff {
		case 5, 6: // SQLITE_BUSY / SQLITE_LOCKED
			return true
		}
	}
	msg := strings.ToLower(err.Error())
	return strings.Contains(msg, "deadlock found") ||
		strings.Contains(msg, "lock wait timeout") ||
		strings.Contains(msg, "record has changed since last read") ||
		strings.Contains(msg, "database is locked") ||
		strings.Contains(msg, "database table is locked") ||
		strings.Contains(msg, "sqlite_busy")
}

// RetryCloudBagLockConflict 有界重放 fn：仅当返回 IsCloudBagRetryableError 时重试，
// 其余错误第一次就返回。attempts<=1 时只执行一次。退避为线性小步（重放代价低，
// 死锁受害者通常立即成功），重试耗尽后返回最后一次错误。
func RetryCloudBagLockConflict(attempts int, fn func() error) error {
	if attempts < 1 {
		attempts = 1
	}
	var err error
	for attempt := 0; attempt < attempts; attempt++ {
		if attempt > 0 {
			time.Sleep(time.Duration(attempt) * 5 * time.Millisecond)
		}
		err = fn()
		if err == nil || !IsCloudBagRetryableError(err) {
			return err
		}
	}
	return err
}
