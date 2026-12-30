package platform

// DashboardBalanceReader 是社区仪表盘读取网关账户余额的最小只读接口。
// 实现必须只读取 users.quota，不能把 quota 换算成 Token。
type DashboardBalanceReader interface {
	GetDashboardBalance(userID int) (int64, error)
}
