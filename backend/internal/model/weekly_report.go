package model

import "time"

// WeeklyReport 是一周的慢查询与风险语句周报(迁移 0081,#459)。一周一行,重新生成时覆盖。
// Content 是整份周报(WeeklyReportContent)的 JSON;语句在汇总时已抹掉字面量,不含执行结果与前像数据。
type WeeklyReport struct {
	ID          int64     `gorm:"primaryKey;autoIncrement" json:"id"`
	WeekStart   string    `gorm:"size:10;uniqueIndex:uk_weekly_report_week;not null" json:"weekStart"` // 这周一,YYYY-MM-DD(网关时区)
	GeneratedAt time.Time `gorm:"not null" json:"generatedAt"`
	Content     string    `gorm:"type:mediumtext;not null" json:"-"`
	CreatedAt   time.Time `json:"createdAt"`
	UpdatedAt   time.Time `json:"updatedAt"`
}

func (WeeklyReport) TableName() string { return "tbl_weekly_report" }

// WeeklyReportContent 是一份周报的全部内容。
type WeeklyReportContent struct {
	WeekStart   string    `json:"weekStart"` // 周一 YYYY-MM-DD
	WeekEnd     string    `json:"weekEnd"`   // 周日 YYYY-MM-DD(含)
	GeneratedAt time.Time `json:"generatedAt"`
	SlowMs      int64     `json:"slowMs"` // 生成时用的慢语句阈值(毫秒)
	TopN        int       `json:"topN"`   // 每个列表最多列几条
	// Overview 是全部实例合计;Prev 是上一周同口径的合计(用来比增减)。
	Overview  WeeklyCounts     `json:"overview"`
	Prev      WeeklyCounts     `json:"prev"`
	Instances []WeeklyInstance `json:"instances"` // 本周有任何一项不为零的实例,按实例名排
	// Truncated:内容太大,各列表的条数被逐级减少过(TopN 是减少后的值);仍放不下时只留了计数(#485)
	Truncated bool `json:"truncated,omitempty"`
}

// WeeklyCounts 是一周里各项的计数。
type WeeklyCounts struct {
	Executed     int64 `json:"executed"`     // 经网关真正执行的语句
	Slow         int64 `json:"slow"`         // 其中耗时达到阈值的
	Blocked      int64 `json:"blocked"`      // 高危语句被直接拦下(禁止)
	ToApproval   int64 `json:"toApproval"`   // 高危语句转了审批
	ApprovedExec int64 `json:"approvedExec"` // 高危语句审批通过后执行
	Rejected     int64 `json:"rejected"`     // 高危语句审批被驳回
	HighDirect   int64 `json:"highDirect"`   // 高危语句没有审批单就执行了(执行窗口放行、或分层放行)(#485)
	Denied       int64 `json:"denied"`       // 越权尝试:被判定层禁止或被只读守卫拦下(不论风险级别)
}

// WeeklyInstance 是周报里一台实例的一节。
type WeeklyInstance struct {
	ConnectionID int64              `json:"connectionId"`
	Name         string             `json:"name"`
	Engine       string             `json:"engine"`
	Counts       WeeklyCounts       `json:"counts"`
	Prev         WeeklyCounts       `json:"prev"`
	Slow         []WeeklySlowStmt   `json:"slow"`      // 网关侧慢语句,按最大耗时排
	DBTop        []WeeklyDBStmt     `json:"dbTop"`     // 库侧 Top SQL(巡检),按累计耗时排
	DBTopDays    []string           `json:"dbTopDays"` // 库侧数据覆盖了哪几天(有巡检报告的日期)
	Risky        []WeeklyRiskyStmt  `json:"risky"`     // 高危语句,按执行人与语句分组
	Denials      []WeeklyDenialItem `json:"denials"`   // 越权尝试,按人与入口分组
}

// WeeklySlowStmt 是一条网关侧慢语句(按指纹合并)。
type WeeklySlowStmt struct {
	SQL    string   `json:"sql"` // 抹过字面量的语句
	Count  int64    `json:"count"`
	MaxMs  int64    `json:"maxMs"`
	AvgMs  int64    `json:"avgMs"`
	Actors []string `json:"actors"` // 执行人,按次数多少排,最多 5 个
	// PerActor 是按执行人拆开的统计(#485):非全量视图只给本人看他自己的那一份。
	PerActor []WeeklyActorStat `json:"perActor,omitempty"`
}

// WeeklyActorStat 是一位执行人在一条慢语句上的统计。
type WeeklyActorStat struct {
	ActorID int64  `json:"actorId"`
	Actor   string `json:"actor"`
	Count   int64  `json:"count"`
	MaxMs   int64  `json:"maxMs"`
	AvgMs   int64  `json:"avgMs"`
}

// WeeklyDBStmt 是一条库侧 Top SQL。数据库的统计是自上次重置以来的累计值,不能按天相加;
// 所以取本周最后一次出现时的值,Days 是本周出现在几天的巡检里。
type WeeklyDBStmt struct {
	SQL      string  `json:"sql"`
	DB       string  `json:"db,omitempty"`
	Calls    int64   `json:"calls"`
	TotalSec float64 `json:"totalSec"`
	AvgMs    float64 `json:"avgMs"`
	Days     int     `json:"days"`
	AsOf     string  `json:"asOf"` // 取的是哪一天的值
}

// WeeklyRiskyStmt 是一位执行人的一条高危语句在本周的去向。
type WeeklyRiskyStmt struct {
	ActorID      int64  `json:"actorId,omitempty"`
	Actor        string `json:"actor"`
	SQL          string `json:"sql"`
	Blocked      int64  `json:"blocked"`
	ToApproval   int64  `json:"toApproval"`
	ApprovedExec int64  `json:"approvedExec"`
	Rejected     int64  `json:"rejected"`
	Direct       int64  `json:"direct"` // 没有审批单就执行了
}

// WeeklyDenialItem 是一个人从一个入口被拦下的次数。
type WeeklyDenialItem struct {
	ActorID int64  `json:"actorId,omitempty"`
	Actor   string `json:"actor"`
	Source  string `json:"source"` // 审计的入口(terminal / bizquery / export …),空是旧记录
	Count   int64  `json:"count"`
}
