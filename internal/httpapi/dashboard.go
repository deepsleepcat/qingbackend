package httpapi

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/gin-gonic/gin"
	"gorm.io/gorm"

	"ohmytx/community/internal/platform"
	"ohmytx/community/internal/store"
)

const (
	dashboardDefaultPageSize = 20
	dashboardMaxPageSize     = 100
	dashboardMaxPage         = 1_000_000
	dashboardMaxLayoutBytes  = 16 << 10
	dashboardSafeIntegerMax  = int64(9_007_199_254_740_991)
)

type dashboardRange string

const (
	dashboardRange7d  dashboardRange = "7d"
	dashboardRange30d dashboardRange = "30d"
	dashboardRange90d dashboardRange = "90d"
)

type dashboardWindowJSON struct {
	Start    string `json:"start"`
	End      string `json:"end"`
	Timezone string `json:"timezone"`
}

type dashboardCountsJSON struct {
	InputTokens      *int64 `json:"inputTokens"`
	OutputTokens     *int64 `json:"outputTokens"`
	CacheReadTokens  *int64 `json:"cacheReadTokens"`
	CacheWriteTokens *int64 `json:"cacheWriteTokens"`
}

type dashboardFieldCoverageJSON struct {
	ExactRequestCount int    `json:"exactRequestCount"`
	Coverage          string `json:"coverage"`
}

type dashboardSummaryJSON struct {
	dashboardCountsJSON
	RequestCount      int                                   `json:"requestCount"`
	ExactRequestCount int                                   `json:"exactRequestCount"`
	Coverage          string                                `json:"coverage"`
	Reason            *string                               `json:"reason"`
	FieldCoverage     map[string]dashboardFieldCoverageJSON `json:"fieldCoverage"`
}

type dashboardSeriesJSON struct {
	dashboardSummaryJSON
	Date string `json:"date"`
}

type dashboardBalanceJSON struct {
	Amount *int64  `json:"amount"`
	Unit   string  `json:"unit"`
	Source *string `json:"source"`
	Reason *string `json:"reason"`
}

type dashboardCallLogJSON struct {
	dashboardCountsJSON
	ID              string  `json:"id"`
	CreatedAt       string  `json:"createdAt"`
	Model           string  `json:"model"`
	ReasoningEffort *string `json:"reasoningEffort"`
	UsageSource     string  `json:"usageSource"`
	Reason          *string `json:"reason"`
}

type dashboardLogsJSON struct {
	Range    dashboardRange         `json:"range"`
	Window   dashboardWindowJSON    `json:"window"`
	Page     int                    `json:"page"`
	PageSize int                    `json:"pageSize"`
	Total    int                    `json:"total"`
	Items    []dashboardCallLogJSON `json:"items"`
}

type dashboardJSON struct {
	Range   dashboardRange        `json:"range"`
	Window  dashboardWindowJSON   `json:"window"`
	Balance dashboardBalanceJSON  `json:"balance"`
	Usage   dashboardSummaryJSON  `json:"usage"`
	Series  []dashboardSeriesJSON `json:"series"`
	Logs    dashboardLogsJSON     `json:"logs"`
}

type dashboardLayoutJSON struct {
	Version int      `json:"version"`
	Slots   []string `json:"slots"`
}

// RegisterDashboardRoutes 暴露仪表盘路由。
// 集成者应在公共社区路由装配完成后调用一次；本文件不修改公共 router.go。
func (s *Server) RegisterDashboardRoutes(router *gin.Engine) {
	if router == nil {
		return
	}
	group := router.Group("/api/community")
	group.Use(NoStore(), s.CommunityAuth())
	group.GET("/dashboard", s.GetDashboard)
	group.GET("/dashboard/logs", s.GetDashboardLogs)
	group.GET("/dashboard/layout", s.GetDashboardLayout)
	group.PUT("/dashboard/layout", s.PutDashboardLayout)
}

func dashboardOK(c *gin.Context, data any) {
	c.JSON(http.StatusOK, gin.H{"success": true, "data": data, "message": ""})
}

func dashboardError(c *gin.Context, status int, code, message string) {
	c.JSON(status, gin.H{"success": false, "data": nil, "message": message, "code": code})
}

func (s *Server) GetDashboard(c *gin.Context) {
	if err := dashboardRejectUnknownQuery(c, map[string]bool{"range": true}); err != nil {
		dashboardError(c, http.StatusBadRequest, "invalid_range", err.Error())
		return
	}
	rng, err := dashboardParseRange(c)
	if err != nil {
		dashboardError(c, http.StatusBadRequest, "invalid_range", err.Error())
		return
	}
	window := dashboardMakeWindow(rng, time.Now().UTC())
	userID := c.GetInt("id")
	data, err := s.dashboardSnapshot(userID, rng, window, 1, dashboardDefaultPageSize)
	if err != nil {
		dashboardError(c, http.StatusServiceUnavailable, "source_unavailable", "仪表盘数据源暂不可用，请检查服务端只读来源配置及数据库状态")
		return
	}
	dashboardOK(c, data)
}

func (s *Server) GetDashboardLogs(c *gin.Context) {
	if err := dashboardRejectUnknownQuery(c, map[string]bool{"range": true, "page": true, "pageSize": true}); err != nil {
		dashboardError(c, http.StatusBadRequest, "invalid_page", err.Error())
		return
	}
	rng, err := dashboardParseRange(c)
	if err != nil {
		dashboardError(c, http.StatusBadRequest, "invalid_range", err.Error())
		return
	}
	page, pageSize, err := dashboardParsePage(c)
	if err != nil {
		dashboardError(c, http.StatusBadRequest, "invalid_page", err.Error())
		return
	}
	window := dashboardMakeWindow(rng, time.Now().UTC())
	logs, err := s.dashboardLogs(c.GetInt("id"), rng, window, page, pageSize)
	if err != nil {
		dashboardError(c, http.StatusServiceUnavailable, "source_unavailable", "仪表盘数据源暂不可用，请检查服务端只读来源配置及数据库状态")
		return
	}
	dashboardOK(c, logs)
}

func (s *Server) GetDashboardLayout(c *gin.Context) {
	if err := dashboardRejectUnknownQuery(c, map[string]bool{}); err != nil {
		dashboardError(c, http.StatusBadRequest, "invalid_layout", err.Error())
		return
	}
	version, slots, _, err := store.GetDashboardLayout(s.deps.DB, c.GetInt("id"))
	if err != nil {
		dashboardError(c, http.StatusServiceUnavailable, "source_unavailable", "仪表盘数据源暂不可用，请检查服务端只读来源配置及数据库状态")
		return
	}
	dashboardOK(c, dashboardLayoutJSON{Version: version, Slots: slots})
}

func (s *Server) PutDashboardLayout(c *gin.Context) {
	if err := dashboardRejectUnknownQuery(c, map[string]bool{}); err != nil {
		dashboardError(c, http.StatusBadRequest, "invalid_layout", err.Error())
		return
	}
	layout, err := dashboardDecodeLayout(c.Request.Body)
	if err != nil {
		dashboardError(c, http.StatusBadRequest, "invalid_layout", err.Error())
		return
	}
	if err := store.PutDashboardLayout(s.deps.DB, c.GetInt("id"), layout.Version, layout.Slots); err != nil {
		if strings.Contains(err.Error(), "无效") {
			dashboardError(c, http.StatusBadRequest, "invalid_layout", err.Error())
			return
		}
		dashboardError(c, http.StatusServiceUnavailable, "source_unavailable", "仪表盘数据源暂不可用，请检查服务端只读来源配置及数据库状态")
		return
	}
	dashboardOK(c, layout)
}

func dashboardParseRange(c *gin.Context) (dashboardRange, error) {
	value, err := dashboardSingleQuery(c, "range", string(dashboardRange7d))
	if err != nil {
		return "", err
	}
	switch dashboardRange(value) {
	case dashboardRange7d, dashboardRange30d, dashboardRange90d:
		return dashboardRange(value), nil
	default:
		return "", errors.New("range 必须是 7d、30d 或 90d")
	}
}

func dashboardMakeWindow(rng dashboardRange, now time.Time) dashboardWindowJSON {
	days := 7
	switch rng {
	case dashboardRange30d:
		days = 30
	case dashboardRange90d:
		days = 90
	}
	end := now.UTC()
	start := end.Add(-time.Duration(days) * 24 * time.Hour)
	return dashboardWindowJSON{Start: start.Format(time.RFC3339), End: end.Format(time.RFC3339), Timezone: "UTC"}
}

func dashboardWindowTimes(window dashboardWindowJSON) (time.Time, time.Time, error) {
	start, err := time.Parse(time.RFC3339, window.Start)
	if err != nil {
		return time.Time{}, time.Time{}, err
	}
	end, err := time.Parse(time.RFC3339, window.End)
	if err != nil || !end.After(start) {
		return time.Time{}, time.Time{}, errors.New("仪表盘时间窗口无效")
	}
	return start.UTC(), end.UTC(), nil
}

func (s *Server) dashboardSnapshot(userID int, rng dashboardRange, window dashboardWindowJSON, page, pageSize int) (dashboardJSON, error) {
	start, end, err := dashboardWindowTimes(window)
	if err != nil {
		return dashboardJSON{}, err
	}
	source, err := s.dashboardLogSource()
	if err != nil {
		return dashboardJSON{}, err
	}
	if err := store.ValidateDashboardLogIdentity(source.DB, s.deps.DB); err != nil {
		return dashboardJSON{}, err
	}
	events, err := dashboardEvents(source.DB, userID, start, end)
	if err != nil {
		return dashboardJSON{}, fmt.Errorf("查询仪表盘账本失败: %w", err)
	}
	logs, err := dashboardLogsFromEvents(source.DB, userID, rng, window, start, end, page, pageSize)
	if err != nil {
		return dashboardJSON{}, err
	}
	balance := s.dashboardBalance(userID)
	series, err := dashboardSeries(events, start, end)
	if err != nil {
		return dashboardJSON{}, err
	}
	usage, err := dashboardAggregate(events)
	if err != nil {
		return dashboardJSON{}, err
	}
	var domain store.DashboardIdentityDomainMirror
	if err := source.DB.Where("id = ?", "gateway").Take(&domain).Error; err != nil {
		return dashboardJSON{}, errors.New("读取账本覆盖起点失败")
	}
	if start.Unix() < domain.UsageStartedAt {
		if usage.Coverage == "complete" {
			usage.Coverage = "partial"
		}
		usage.Reason = dashboardReason("准确账本始于 " + time.Unix(domain.UsageStartedAt, 0).UTC().Format(time.RFC3339) + "；此前历史消费日志可能混合估算，未纳入。仅统计已成功记录的调用，不保证不支持的适配器或写入失败调用的覆盖")
	}
	return dashboardJSON{Range: rng, Window: window, Balance: balance, Usage: usage, Series: series, Logs: logs}, nil
}

func (s *Server) dashboardLogs(userID int, rng dashboardRange, window dashboardWindowJSON, page, pageSize int) (dashboardLogsJSON, error) {
	start, end, err := dashboardWindowTimes(window)
	if err != nil {
		return dashboardLogsJSON{}, err
	}
	source, err := s.dashboardLogSource()
	if err != nil {
		return dashboardLogsJSON{}, err
	}
	if err := store.ValidateDashboardLogIdentity(source.DB, s.deps.DB); err != nil {
		return dashboardLogsJSON{}, err
	}
	return dashboardLogsFromEvents(source.DB, userID, rng, window, start, end, page, pageSize)
}

func (s *Server) dashboardLogSource() (*store.DashboardLogSource, error) {
	if s.deps.DashboardLogSource != nil {
		return s.deps.DashboardLogSource()
	}
	return dashboardLogSourceFor(s.deps.DB)
}

// dashboardLogSourceFor 按环境变量缓存只读账本连接，避免每次请求重建连接池。
// 环境变量变化（含测试切库）时关闭并重建；关闭旧连接不会关闭复用的社区 DB。
var dashboardLogSourceMu sync.Mutex
var dashboardLogSourceCache *store.DashboardLogSource
var dashboardLogSourceCacheKey string

func dashboardLogSourceKeyFromEnv() string {
	return os.Getenv("COMMUNITY_DASHBOARD_LOG_SQL_DSN") + "\x00" + os.Getenv("COMMUNITY_DASHBOARD_LOG_SQLITE_PATH")
}

func dashboardLogSourceFor(base *gorm.DB) (*store.DashboardLogSource, error) {
	key := fmt.Sprintf("%p\x00%s", base, dashboardLogSourceKeyFromEnv())
	dashboardLogSourceMu.Lock()
	defer dashboardLogSourceMu.Unlock()
	if dashboardLogSourceCache != nil && dashboardLogSourceCacheKey == key {
		return dashboardLogSourceCache, nil
	}
	if dashboardLogSourceCache != nil {
		_ = dashboardLogSourceCache.Close()
		dashboardLogSourceCache = nil
	}
	source, err := store.OpenDashboardLogSource(base)
	if err != nil {
		dashboardLogSourceCacheKey = key
		return nil, err
	}
	dashboardLogSourceCache = source
	dashboardLogSourceCacheKey = key
	return source, nil
}

// resetDashboardLogSourceCache 仅测试使用：释放缓存的只读连接。
func resetDashboardLogSourceCache() {
	dashboardLogSourceMu.Lock()
	defer dashboardLogSourceMu.Unlock()
	if dashboardLogSourceCache != nil {
		_ = dashboardLogSourceCache.Close()
		dashboardLogSourceCache = nil
	}
	dashboardLogSourceCacheKey = ""
}

func (s *Server) dashboardBalance(userID int) dashboardBalanceJSON {
	balance := dashboardBalanceJSON{Unit: "计费额度"}
	reader, ok := s.deps.Users.(platform.DashboardBalanceReader)
	if !ok {
		balance.Reason = dashboardReason("账号投影未提供 gateway.users.quota 读取能力")
		return balance
	}
	amount, err := reader.GetDashboardBalance(userID)
	if err != nil {
		balance.Reason = dashboardReason("余额来源暂不可用，请检查服务端账户数据库状态")
		return balance
	}
	if amount > dashboardSafeIntegerMax || amount < -dashboardSafeIntegerMax {
		balance.Reason = dashboardReason("余额超出 JSON 安全整数范围")
		return balance
	}
	source := "gateway.users.quota"
	balance.Amount = &amount
	balance.Source = &source
	return balance
}

func dashboardEvents(db *gorm.DB, userID int, start, end time.Time) ([]store.DashboardUsageEvent, error) {
	var events []store.DashboardUsageEvent
	err := db.Where("user_id = ? AND created_at >= ? AND created_at < ?", userID, start.Unix(), end.Unix()).
		Order("created_at DESC, id DESC").Find(&events).Error
	return events, err
}

func dashboardLogsFromEvents(db *gorm.DB, userID int, rng dashboardRange, window dashboardWindowJSON, start, end time.Time, page, pageSize int) (dashboardLogsJSON, error) {
	var total64 int64
	query := db.Model(&store.DashboardUsageEvent{}).Where("user_id = ? AND created_at >= ? AND created_at < ?", userID, start.Unix(), end.Unix())
	if err := query.Count(&total64).Error; err != nil {
		return dashboardLogsJSON{}, fmt.Errorf("查询仪表盘调用数失败: %w", err)
	}
	if total64 > dashboardSafeIntegerMax {
		return dashboardLogsJSON{}, errors.New("调用日志数量超出 JSON 安全整数范围")
	}
	offset64 := int64(page-1) * int64(pageSize)
	if offset64 < 0 || offset64 > int64(dashboardSafeIntegerMax) {
		return dashboardLogsJSON{}, errors.New("日志分页偏移超限")
	}
	var rows []store.DashboardUsageEvent
	if err := query.Order("created_at DESC, id DESC").Limit(pageSize).Offset(int(offset64)).Find(&rows).Error; err != nil {
		return dashboardLogsJSON{}, fmt.Errorf("查询仪表盘调用日志失败: %w", err)
	}
	items := make([]dashboardCallLogJSON, 0, len(rows))
	for _, row := range rows {
		items = append(items, dashboardCallLogJSON{
			dashboardCountsJSON: dashboardCountsJSON{
				InputTokens:      dashboardExactValue(row.InputTokens, row.InputSource),
				OutputTokens:     dashboardExactValue(row.OutputTokens, row.OutputSource),
				CacheReadTokens:  dashboardExactValue(row.CacheReadTokens, row.CacheReadSource),
				CacheWriteTokens: dashboardExactValue(row.CacheWriteTokens, row.CacheWriteSource),
			},
			ID: row.ID, CreatedAt: time.Unix(row.CreatedAt, 0).UTC().Format(time.RFC3339), Model: row.ModelName,
			ReasoningEffort: row.ReasoningEffort, UsageSource: row.UsageSource,
			Reason: dashboardEventReason(&row),
		})
	}
	return dashboardLogsJSON{Range: rng, Window: window, Page: page, PageSize: pageSize, Total: int(total64), Items: items}, nil
}

func dashboardEventReason(row *store.DashboardUsageEvent) *string {
	if row == nil {
		return dashboardReason("调用记录不存在")
	}
	if row.UsageSource == "upstream" && row.InputSource == "upstream" && row.OutputSource == "upstream" {
		return nil
	}
	parts := make([]string, 0, 3)
	if row.InputSource != "upstream" {
		parts = append(parts, "输入 Token 来源为"+dashboardSourceLabel(row.InputSource))
	}
	if row.OutputSource != "upstream" {
		parts = append(parts, "输出 Token 来源为"+dashboardSourceLabel(row.OutputSource))
	}
	if row.CacheReadSource != "upstream" || row.CacheWriteSource != "upstream" {
		parts = append(parts, "缓存字段可能未由上游返回")
	}
	if len(parts) == 0 {
		return nil
	}
	return dashboardReason(strings.Join(parts, "；"))
}

func dashboardSourceLabel(source string) string {
	switch source {
	case "gateway_estimate":
		return "网关估算"
	case "unavailable":
		return "未记录"
	default:
		return source
	}
}

func dashboardAggregate(events []store.DashboardUsageEvent) (dashboardSummaryJSON, error) {
	result := dashboardSummaryJSON{RequestCount: len(events), FieldCoverage: make(map[string]dashboardFieldCoverageJSON, 4)}
	fields := []struct {
		name   string
		value  func(store.DashboardUsageEvent) *int64
		source func(store.DashboardUsageEvent) string
		set    func(*dashboardCountsJSON, *int64)
	}{
		{"inputTokens", func(e store.DashboardUsageEvent) *int64 { return e.InputTokens }, func(e store.DashboardUsageEvent) string { return e.InputSource }, func(c *dashboardCountsJSON, v *int64) { c.InputTokens = v }},
		{"outputTokens", func(e store.DashboardUsageEvent) *int64 { return e.OutputTokens }, func(e store.DashboardUsageEvent) string { return e.OutputSource }, func(c *dashboardCountsJSON, v *int64) { c.OutputTokens = v }},
		{"cacheReadTokens", func(e store.DashboardUsageEvent) *int64 { return e.CacheReadTokens }, func(e store.DashboardUsageEvent) string { return e.CacheReadSource }, func(c *dashboardCountsJSON, v *int64) { c.CacheReadTokens = v }},
		{"cacheWriteTokens", func(e store.DashboardUsageEvent) *int64 { return e.CacheWriteTokens }, func(e store.DashboardUsageEvent) string { return e.CacheWriteSource }, func(c *dashboardCountsJSON, v *int64) { c.CacheWriteTokens = v }},
	}
	for _, field := range fields {
		var sum int64
		exact := 0
		for _, event := range events {
			value := field.value(event)
			if field.source(event) != "upstream" || value == nil {
				continue
			}
			exact++
			if err := dashboardAddSafe(&sum, *value); err != nil {
				return dashboardSummaryJSON{}, fmt.Errorf("%s: %w", field.name, err)
			}
		}
		if exact > 0 {
			value := sum
			field.set(&result.dashboardCountsJSON, &value)
		}
		result.FieldCoverage[field.name] = dashboardFieldCoverageJSON{ExactRequestCount: exact, Coverage: dashboardFieldCoverage(exact, len(events))}
	}
	for _, event := range events {
		if event.InputSource == "upstream" && event.InputTokens != nil && event.OutputSource == "upstream" && event.OutputTokens != nil {
			result.ExactRequestCount++
		}
	}
	// coverage=complete 要求所有调用的四个字段都是 upstream；只要任一字段缺失，
	// 就必须降级并说明覆盖原因，避免把部分样本冒充完整口径。
	allFourExact := 0
	for _, event := range events {
		if event.InputSource == "upstream" && event.InputTokens != nil &&
			event.OutputSource == "upstream" && event.OutputTokens != nil &&
			event.CacheReadSource == "upstream" && event.CacheReadTokens != nil &&
			event.CacheWriteSource == "upstream" && event.CacheWriteTokens != nil {
			allFourExact++
		}
	}
	result.Coverage = dashboardCoverage(allFourExact, result.ExactRequestCount, len(events))
	if len(events) == 0 {
		result.Reason = dashboardReason("时间范围内没有可观察调用")
	} else if result.Coverage != "complete" {
		result.Reason = dashboardReason("仅纳入 source=upstream 的准确字段；历史缺失、网关估算或缓存字段缺样本已排除")
	}
	return result, nil
}

func dashboardSeries(events []store.DashboardUsageEvent, start, end time.Time) ([]dashboardSeriesJSON, error) {
	first := time.Date(start.Year(), start.Month(), start.Day(), 0, 0, 0, 0, time.UTC)
	last := time.Date(end.Year(), end.Month(), end.Day(), 0, 0, 0, 0, time.UTC)
	byDate := make(map[string][]store.DashboardUsageEvent)
	for _, event := range events {
		date := time.Unix(event.CreatedAt, 0).UTC().Format("2006-01-02")
		byDate[date] = append(byDate[date], event)
	}
	series := make([]dashboardSeriesJSON, 0)
	for cursor := first; !cursor.After(last); cursor = cursor.AddDate(0, 0, 1) {
		date := cursor.Format("2006-01-02")
		summary, err := dashboardAggregate(byDate[date])
		if err != nil {
			return nil, err
		}
		series = append(series, dashboardSeriesJSON{dashboardSummaryJSON: summary, Date: date})
	}
	return series, nil
}

func dashboardCoverage(allFourExact, exactInOut, total int) string {
	if total == 0 || exactInOut == 0 {
		return "unavailable"
	}
	if allFourExact == total {
		return "complete"
	}
	return "partial"
}

func dashboardFieldCoverage(exact, total int) string {
	if total == 0 || exact == 0 {
		return "unavailable"
	}
	if exact < total {
		return "partial"
	}
	return "complete"
}

// dashboardExactValue 按字段来源返回可展示的准确值；估算/未记录一律 null。
func dashboardExactValue(value *int64, source string) *int64 {
	if value == nil || source != "upstream" {
		return nil
	}
	return value
}

func dashboardAddSafe(target *int64, value int64) error {
	if value > dashboardSafeIntegerMax || value < -dashboardSafeIntegerMax {
		return errors.New("Token 数值超出 JSON 安全整数范围")
	}
	if (*target > 0 && value > dashboardSafeIntegerMax-*target) || (*target < 0 && value < -dashboardSafeIntegerMax-*target) {
		return errors.New("聚合 Token 数值超出 JSON 安全整数范围")
	}
	*target += value
	return nil
}

func dashboardReason(value string) *string {
	if strings.TrimSpace(value) == "" {
		return nil
	}
	return &value
}

func dashboardRejectUnknownQuery(c *gin.Context, allowed map[string]bool) error {
	for key, values := range c.Request.URL.Query() {
		if !allowed[key] {
			return fmt.Errorf("不支持的查询参数: %s", key)
		}
		if len(values) != 1 {
			return fmt.Errorf("查询参数 %s 不得重复", key)
		}
	}
	return nil
}

func dashboardSingleQuery(c *gin.Context, key, defaultValue string) (string, error) {
	values, ok := c.Request.URL.Query()[key]
	if !ok {
		return defaultValue, nil
	}
	if len(values) != 1 || strings.TrimSpace(values[0]) == "" {
		return "", fmt.Errorf("查询参数 %s 无效或重复", key)
	}
	return values[0], nil
}

func dashboardParsePage(c *gin.Context) (int, int, error) {
	pageValue, err := dashboardSingleQuery(c, "page", "1")
	if err != nil {
		return 0, 0, err
	}
	pageSizeValue, err := dashboardSingleQuery(c, "pageSize", strconv.Itoa(dashboardDefaultPageSize))
	if err != nil {
		return 0, 0, err
	}
	page, err := strconv.ParseUint(pageValue, 10, 31)
	if err != nil || page < 1 || page > dashboardMaxPage {
		return 0, 0, errors.New("page 必须在 1 到 1000000 之间")
	}
	pageSize, err := strconv.ParseUint(pageSizeValue, 10, 31)
	if err != nil || pageSize < 1 || pageSize > dashboardMaxPageSize {
		return 0, 0, errors.New("pageSize 必须在 1 到 100 之间")
	}
	return int(page), int(pageSize), nil
}

// dashboardDecodeLayout 严格拒绝未知字段、重复字段、尾随 JSON 与错误数组顺序。
func dashboardDecodeLayout(reader io.Reader) (dashboardLayoutJSON, error) {
	body, err := io.ReadAll(io.LimitReader(reader, dashboardMaxLayoutBytes+1))
	if err != nil {
		return dashboardLayoutJSON{}, errors.New("读取布局请求失败")
	}
	if len(body) == 0 || len(body) > dashboardMaxLayoutBytes {
		return dashboardLayoutJSON{}, errors.New("布局请求体超过限制")
	}
	decoder := json.NewDecoder(bytes.NewReader(body))
	token, err := decoder.Token()
	if err != nil {
		return dashboardLayoutJSON{}, errors.New("布局必须是 JSON 对象")
	}
	delim, ok := token.(json.Delim)
	if !ok || delim != '{' {
		return dashboardLayoutJSON{}, errors.New("布局必须是 JSON 对象")
	}
	values := make(map[string]json.RawMessage, 2)
	for decoder.More() {
		keyToken, err := decoder.Token()
		if err != nil {
			return dashboardLayoutJSON{}, errors.New("布局字段无效")
		}
		key, ok := keyToken.(string)
		if !ok {
			return dashboardLayoutJSON{}, errors.New("布局字段名无效")
		}
		if _, exists := values[key]; exists {
			return dashboardLayoutJSON{}, fmt.Errorf("布局字段重复: %s", key)
		}
		var value json.RawMessage
		if err := decoder.Decode(&value); err != nil {
			return dashboardLayoutJSON{}, errors.New("布局字段值无效")
		}
		values[key] = value
	}
	if _, err := decoder.Token(); err != nil {
		return dashboardLayoutJSON{}, errors.New("布局对象未闭合")
	}
	var extra json.RawMessage
	if err := decoder.Decode(&extra); err != io.EOF {
		return dashboardLayoutJSON{}, errors.New("布局包含尾随数据")
	}
	if len(values) != 2 {
		return dashboardLayoutJSON{}, errors.New("布局必须只包含 version 与 slots")
	}
	if _, ok := values["version"]; !ok {
		return dashboardLayoutJSON{}, errors.New("布局缺少 version")
	}
	if _, ok := values["slots"]; !ok {
		return dashboardLayoutJSON{}, errors.New("布局缺少 slots")
	}
	var layout dashboardLayoutJSON
	if err := json.Unmarshal(values["version"], &layout.Version); err != nil || layout.Version != 1 {
		return dashboardLayoutJSON{}, errors.New("布局 version 必须为 1")
	}
	if err := json.Unmarshal(values["slots"], &layout.Slots); err != nil || !dashboardValidSlots(layout.Slots) {
		return dashboardLayoutJSON{}, errors.New("布局 slots 必须按顺序包含 balance 与 tokens 各一次")
	}
	return layout, nil
}

func dashboardValidSlots(slots []string) bool {
	if len(slots) != 2 || slots[0] == slots[1] {
		return false
	}
	valid := map[string]bool{"balance": true, "tokens": true}
	return valid[slots[0]] && valid[slots[1]]
}

// dashboardStableEvents 仅供定向测试和以后扩展；保证按创建时间、ID稳定降序。
func dashboardStableEvents(events []store.DashboardUsageEvent) {
	sort.SliceStable(events, func(i, j int) bool {
		if events[i].CreatedAt != events[j].CreatedAt {
			return events[i].CreatedAt > events[j].CreatedAt
		}
		return events[i].ID > events[j].ID
	})
}
