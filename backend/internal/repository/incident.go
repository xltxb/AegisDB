package repository

import (
	"time"

	"gorm.io/gorm"

	"aegisdb/internal/model"
)

// 诊断单(.scratch/ai-incident)。

// incidentListCols:列表不带快照、AI 结论这些大字段。
var incidentListCols = []string{"id", "trace_id", "page_level", "paged_at", "acked_by_name", "acked_at", "alert_count", "kb_archived", "kb_root_cause", "risk_level", "recheck_at", "release_id", "connection_id", "instance_name", "engine", "env", "status", "trigger",
	"level", "score", "symptoms", "root_cause", "confidence", "error", "runs", "created_by", "created_by_name",
	"closed_by_name", "close_kind", "closed_at", "created_at", "updated_at"}

// CreateIncident 新建一张诊断单。
func (r *Repo) CreateIncident(in *model.Incident) error { return r.db.Create(in).Error }

// GetIncident 按 ID 取一张(带全部证据)。
func (r *Repo) GetIncident(id int64) (*model.Incident, error) {
	var in model.Incident
	if err := r.db.First(&in, id).Error; err != nil {
		return nil, err
	}
	return &in, nil
}

// SaveIncident 整行写回。
// SaveIncident 写回整行,但不碰通知 / 认领那几列(#289):它们只由 MarkIncidentPaged / ResetIncidentPaging /
// AckIncident 原子地改;后台诊断、复检拿着几十秒前读到的整行写回时,不能把期间的认领、升级覆盖掉。
func (r *Repo) SaveIncident(in *model.Incident) error {
	return r.db.Omit(incidentPagingCols...).Save(in).Error
}

var incidentPagingCols = []string{"page_level", "paged_at", "acked_by", "acked_by_name", "acked_at"}

// ClaimIncidentRun 把单子从"待处置"改回"诊断中",返回是否抢到 —— 同一张单子同时只跑一次采集;
// 已闭环的不再跑。
func (r *Repo) ClaimIncidentRun(id int64) (bool, error) {
	res := r.db.Model(&model.Incident{}).Where("id = ? AND status = ?", id, model.IncidentPending).
		Updates(map[string]any{"status": model.IncidentDiagnosing, "updated_at": time.Now()})
	return res.RowsAffected == 1, res.Error
}

// CloseIncident 把单子闭环,返回是否成功(诊断中的、已闭环的不能闭)。
func (r *Repo) CloseIncident(id int64, kind, note, by string, at time.Time) (bool, error) {
	res := r.db.Model(&model.Incident{}).Where("id = ? AND status = ?", id, model.IncidentPending).
		Updates(map[string]any{"status": model.IncidentClosed, "close_kind": kind, "close_note": note,
			"closed_by_name": by, "closed_at": at, "updated_at": at})
	return res.RowsAffected == 1, res.Error
}

// ListIncidents 按状态("" = 全部)、实例(0 = 全部)倒序分页。
func (r *Repo) ListIncidents(status string, connID int64, envs []string, offset, limit int) ([]model.Incident, int64, error) {
	q := envScope(r.db.Model(&model.Incident{}), envs)
	if status != "" {
		q = q.Where("status = ?", status)
	}
	if connID > 0 {
		q = q.Where("connection_id = ?", connID)
	}
	var total int64
	if err := q.Count(&total).Error; err != nil {
		return nil, 0, err
	}
	var out []model.Incident
	err := q.Select(incidentListCols).Order("id DESC").Offset(offset).Limit(limit).Find(&out).Error
	return out, total, err
}

// CountIncidentsByStatus 各状态的单子数。
func (r *Repo) CountIncidentsByStatus(envs []string) (map[string]int64, error) {
	var rows []struct {
		Status string
		N      int64
	}
	if err := envScope(r.db.Model(&model.Incident{}), envs).Select("status, COUNT(*) AS n").Group("status").Scan(&rows).Error; err != nil {
		return nil, err
	}
	out := map[string]int64{}
	for _, x := range rows {
		out[x.Status] = x.N
	}
	return out, nil
}

// FailStuckIncidents 把停在"诊断中"太久的单子改成"待处置"并记原因 —— 进程在采集中途重启,
// 后台那一轮就没了,单子不能永远转圈。
func (r *Repo) FailStuckIncidents(before time.Time, reason string) (int64, error) {
	res := r.db.Model(&model.Incident{}).Where("status = ? AND updated_at < ?", model.IncidentDiagnosing, before).
		Updates(map[string]any{"status": model.IncidentPending, "error": reason, "updated_at": time.Now()})
	return res.RowsAffected, res.Error
}

// RecentExecAudits 某实例自 since 起真执行过的审计行(新的在前,最多 limit 条):诊断单"近期变更"用。
func (r *Repo) RecentExecAudits(connID int64, since time.Time, limit int) ([]model.AuditLog, error) {
	var out []model.AuditLog
	err := r.db.Where("connection_id = ? AND occurred_at >= ? AND event_type = ?", connID, since, model.AuditEventExec).
		Order("id DESC").Limit(limit).Find(&out).Error
	return out, err
}

// MoveIncident 原子地把单子从 from 改到 to(附带其余列),返回是否改到 —— 防同一张单子被并发执行两次。
func (r *Repo) MoveIncident(id int64, from, to string, extra map[string]any) (bool, error) {
	upd := map[string]any{"status": to, "updated_at": time.Now()}
	for k, v := range extra {
		upd[k] = v
	}
	res := r.db.Model(&model.Incident{}).Where("id = ? AND status = ?", id, from).Updates(upd)
	return res.RowsAffected == 1, res.Error
}

// DueIncidentRechecks 到了复检时刻的单子。
func (r *Repo) DueIncidentRechecks(now time.Time) ([]int64, error) {
	var ids []int64
	err := r.db.Model(&model.Incident{}).Where("status = ? AND recheck_at <= ?", model.IncidentRechecking, now).
		Order("recheck_at").Limit(20).Pluck("id", &ids).Error
	return ids, err
}

// LinkIncidentRelease 记下 L3 转入的发布单。
func (r *Repo) LinkIncidentRelease(id, releaseID int64) error {
	return r.db.Model(&model.Incident{}).Where("id = ?", id).Update("release_id", releaseID).Error
}

// envScope 顶栏全局环境筛选(.scratch/layout):envs 为 nil 不筛;非 nil 但为空 = 选中的分层下没有环境,什么都不返回。
// 诊断单自带 env 列(建单时从实例拷过来)。
func envScope(q *gorm.DB, envs []string) *gorm.DB {
	if envs == nil {
		return q
	}
	if len(envs) == 0 {
		return q.Where("1 = 0")
	}
	return q.Where("env IN ?", envs)
}

// connEnvScope 同上,给只有 connection_id 的表(告警):按实例当前的环境筛。未关联实例的告警在筛选下不出现。
func (r *Repo) connEnvScope(q *gorm.DB, envs []string) *gorm.DB {
	if envs == nil {
		return q
	}
	if len(envs) == 0 {
		return q.Where("1 = 0")
	}
	return q.Where("connection_id IN (?)", r.db.Model(&model.Connection{}).Select("id").Where("env IN ?", envs))
}

// ---------------- 外发通知(#289) ----------------

func (r *Repo) AddIncidentPage(p *model.IncidentPage) error { return r.db.Create(p).Error }

func (r *Repo) IncidentPages(incidentID int64) ([]model.IncidentPage, error) {
	var out []model.IncidentPage
	err := r.db.Where("incident_id = ?", incidentID).Order("id").Find(&out).Error
	return out, err
}

func (r *Repo) IncidentPageByToken(hash string) (*model.IncidentPage, error) {
	var p model.IncidentPage
	if err := r.db.Where("token_hash = ? AND token_hash <> ''", hash).First(&p).Error; err != nil {
		return nil, err
	}
	return &p, nil
}

// IncidentsToEscalate:已通知、没人认领、还没闭环,且上一次通知早于 before 的单子(还没到最后一级)。
func (r *Repo) IncidentsToEscalate(before time.Time, maxLevel int) ([]model.Incident, error) {
	var out []model.Incident
	err := r.db.Select(incidentListCols).Where("paged_at IS NOT NULL AND paged_at < ? AND acked_at IS NULL AND status <> ? AND page_level < ?",
		before, model.IncidentClosed, maxLevel).Order("id").Limit(100).Find(&out).Error
	return out, err
}

// MarkIncidentPaged 原子地把单子推到 level(只在它还停在 from 级、没被认领时),返回是否推成了:多副本时只有一个副本发通知。
func (r *Repo) MarkIncidentPaged(id int64, from, level int, at time.Time) (bool, error) {
	q := r.db.Model(&model.Incident{}).Where("id = ? AND acked_at IS NULL", id)
	if from >= 0 {
		q = q.Where("page_level = ? AND paged_at IS NOT NULL", from)
	}
	res := q.Updates(map[string]any{"page_level": level, "paged_at": at})
	return res.RowsAffected == 1, res.Error
}

// ResetIncidentPaging:重新从主值班开始通知(复检未通过时),清掉认领。
func (r *Repo) ResetIncidentPaging(id int64, at time.Time) error {
	return r.db.Model(&model.Incident{}).Where("id = ?", id).
		Updates(map[string]any{"page_level": 0, "paged_at": at, "acked_by": 0, "acked_by_name": "", "acked_at": nil}).Error
}

// AckIncident 认领:只有还没人认领时才成功。
func (r *Repo) AckIncident(id, userID int64, name string, at time.Time) (bool, error) {
	res := r.db.Model(&model.Incident{}).Where("id = ? AND acked_at IS NULL", id).
		Updates(map[string]any{"acked_by": userID, "acked_by_name": name, "acked_at": at})
	return res.RowsAffected == 1, res.Error
}
