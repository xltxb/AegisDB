package repository

import (
	"errors"
	"time"

	"gorm.io/gorm"

	"aegisdb/internal/model"
)

// UpsertWeeklyReport 存一周的周报;同一周已有一份时覆盖它(重新生成,#459)。
func (r *Repo) UpsertWeeklyReport(rep *model.WeeklyReport) (replaced bool, err error) {
	err = r.db.Transaction(func(tx *gorm.DB) error {
		var old model.WeeklyReport
		e := tx.Where("week_start = ?", rep.WeekStart).First(&old).Error
		switch {
		case e == nil:
			replaced = true
			rep.ID, rep.CreatedAt = old.ID, old.CreatedAt
			return tx.Save(rep).Error
		case errors.Is(e, gorm.ErrRecordNotFound):
			return tx.Create(rep).Error
		default:
			return e
		}
	})
	return replaced, err
}

// WeeklyReportByWeek 取某一周(周一的日期)的周报;没有时返回 gorm.ErrRecordNotFound。
func (r *Repo) WeeklyReportByWeek(weekStart string) (*model.WeeklyReport, error) {
	var rep model.WeeklyReport
	if err := r.db.Where("week_start = ?", weekStart).First(&rep).Error; err != nil {
		return nil, err
	}
	return &rep, nil
}

// WeeklyAuditRow 是周报汇总要读的审计字段(不读哈希等用不上的列)。
type WeeklyAuditRow struct {
	ID           int64
	OccurredAt   time.Time
	ActorID      int64
	ActorName    string
	ConnectionID int64
	Instance     string
	Command      string
	Risk         string
	Result       string
	ExecMs       int64
	ApprovalNo   string
	EventType    string
	Source       string `gorm:"column:entry_source"`
}

// EachWeeklyAuditRow 按 id 顺序分批读出 [from, to) 之间、落在某台实例上的拦截 / 审批 / 执行三类审计,
// 逐批交给 fn。一周的审计可能很多,不一次读进内存。
func (r *Repo) EachWeeklyAuditRow(from, to time.Time, fn func([]WeeklyAuditRow) error) error {
	var batch []WeeklyAuditRow
	res := r.db.Model(&model.AuditLog{}).
		Select("id, occurred_at, actor_id, actor_name, connection_id, instance, command, risk, result, exec_ms, approval_no, event_type, entry_source").
		Where("occurred_at >= ? AND occurred_at < ? AND connection_id > 0 AND event_type IN ?", from, to,
			[]string{model.AuditEventIntercept, model.AuditEventApprove, model.AuditEventExec}).
		FindInBatches(&batch, 2000, func(_ *gorm.DB, _ int) error { return fn(batch) })
	return res.Error
}

// DeleteWeeklyReportsBefore 删掉周一早于 weekStart 的周报(保留期清理),返回删了几份。
func (r *Repo) DeleteWeeklyReportsBefore(weekStart string) (int64, error) {
	res := r.db.Where("week_start < ?", weekStart).Delete(&model.WeeklyReport{})
	return res.RowsAffected, res.Error
}

// WeeklyReportWeek 是周报列表的一行(不读内容)。
type WeeklyReportWeek struct {
	WeekStart   string    `json:"weekStart"`
	GeneratedAt time.Time `json:"generatedAt"`
}

// ListWeeklyReportWeeks 列出已有的周报,新的在前。
func (r *Repo) ListWeeklyReportWeeks(limit int) ([]WeeklyReportWeek, error) {
	var out []WeeklyReportWeek
	err := r.db.Model(&model.WeeklyReport{}).Select("week_start, generated_at").Order("week_start DESC").Limit(limit).Scan(&out).Error
	return out, err
}
