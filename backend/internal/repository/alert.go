package repository

import (
	"errors"
	"strings"
	"time"

	"gorm.io/gorm"

	"aegisdb/internal/model"
)

// 告警与知识库(.scratch/ai-incident/PRD-phase3.md)。

// AlertBySourceFP 按 (来源, 指纹) 取;没有返回 nil, nil。
func (r *Repo) AlertBySourceFP(source, fp string) (*model.Alert, error) {
	var a model.Alert
	err := r.db.Where("source = ? AND fingerprint = ?", source, fp).First(&a).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return nil, nil
	}
	return &a, err
}

// SaveAlert 新建或整行写回。
func (r *Repo) SaveAlert(a *model.Alert) error {
	if a.ID == 0 {
		return r.db.Create(a).Error
	}
	return r.db.Save(a).Error
}

// GetAlert 按 ID 取。
func (r *Repo) GetAlert(id int64) (*model.Alert, error) {
	var a model.Alert
	if err := r.db.First(&a, id).Error; err != nil {
		return nil, err
	}
	return &a, nil
}

// AlertFilter 是告警列表的筛选。
type AlertFilter struct {
	Status    string // firing | resolved | ""
	Severity  string
	Unmatched bool
	Incident  int64
	Envs      []string // nil = 不筛
}

// ListAlerts 按条件倒序分页。
func (r *Repo) ListAlerts(f AlertFilter, offset, limit int) ([]model.Alert, int64, error) {
	q := r.connEnvScope(r.db.Model(&model.Alert{}), f.Envs)
	if f.Status != "" {
		q = q.Where("status = ?", f.Status)
	}
	if f.Severity != "" {
		q = q.Where("severity = ?", f.Severity)
	}
	if f.Unmatched {
		q = q.Where("connection_id = 0")
	}
	if f.Incident > 0 {
		q = q.Where("incident_id = ?", f.Incident)
	}
	var total int64
	if err := q.Count(&total).Error; err != nil {
		return nil, 0, err
	}
	var out []model.Alert
	err := q.Order("updated_at DESC, id DESC").Offset(offset).Limit(limit).Find(&out).Error
	return out, total, err
}

// ActiveAlertCounts:正在告警(firing)且未静默的,按级别计数。顶栏徽标用。
func (r *Repo) ActiveAlertCounts(now time.Time) (map[string]int64, error) {
	var rows []struct {
		Severity string
		N        int64
	}
	err := r.db.Model(&model.Alert{}).Select("severity, COUNT(*) AS n").
		Where("status = ? AND (silenced_until IS NULL OR silenced_until < ?)", model.AlertFiring, now).
		Group("severity").Scan(&rows).Error
	out := map[string]int64{}
	for _, x := range rows {
		out[x.Severity] = x.N
	}
	return out, err
}

// AlertStatusCounts:各状态的总数与未关联实例的数,告警栏筛选按钮用。
func (r *Repo) AlertStatusCounts(envs []string) (map[string]int64, error) {
	var rows []struct {
		Status string
		N      int64
	}
	if err := r.connEnvScope(r.db.Model(&model.Alert{}), envs).Select("status, COUNT(*) AS n").Group("status").Scan(&rows).Error; err != nil {
		return nil, err
	}
	out := map[string]int64{}
	for _, x := range rows {
		out[x.Status] = x.N
	}
	var un int64
	r.connEnvScope(r.db.Model(&model.Alert{}), envs).Where("connection_id = 0").Count(&un)
	out["unmatched"] = un
	return out, nil
}

// OpenIncidentForConn:该实例 since 之后建的、还没闭环的诊断单(最新的一张)。告警收敛用。
func (r *Repo) OpenIncidentForConn(connID int64, since time.Time) (*model.Incident, error) {
	var in model.Incident
	err := r.db.Where("connection_id = ? AND status <> ? AND created_at >= ?", connID, model.IncidentClosed, since).
		Order("id DESC").First(&in).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return nil, nil
	}
	return &in, err
}

// KBFilter 是知识库的检索条件。
type KBFilter struct {
	RootCause string
	ConnID    int64
	Keyword   string
	Envs      []string // nil = 不筛
}

// ListKB 列归档的案例(新的在前)。关键词匹配实例名、现象描述、人工结论、症状。
func (r *Repo) ListKB(f KBFilter, offset, limit int) ([]model.Incident, int64, error) {
	q := envScope(r.db.Model(&model.Incident{}), f.Envs).Where("kb_archived = ?", true)
	if f.RootCause != "" {
		q = q.Where("kb_root_cause = ?", f.RootCause)
	}
	if f.ConnID > 0 {
		q = q.Where("connection_id = ?", f.ConnID)
	}
	if kw := strings.TrimSpace(f.Keyword); kw != "" {
		like := "%" + escapeLike(kw) + "%"
		q = q.Where("instance_name"+likeClause+" OR question"+likeClause+" OR kb_note"+likeClause+" OR symptoms"+likeClause, like, like, like, like)
	}
	var total int64
	if err := q.Count(&total).Error; err != nil {
		return nil, 0, err
	}
	var out []model.Incident
	cols := append(append([]string{}, incidentListCols...), "question", "kb_archived", "kb_root_cause", "kb_note", "kb_by", "kb_at", "close_note")
	err := q.Select(cols).Order("closed_at DESC, id DESC").Offset(offset).Limit(limit).Find(&out).Error
	return out, total, err
}

// SimilarCases:给模型参考的历史案例。同实例的优先,其次同引擎;都要已归档。最多 limit 条。
func (r *Repo) SimilarCases(connID int64, engine string, exclude int64, limit int) ([]model.Incident, error) {
	var out []model.Incident
	cols := []string{"id", "instance_name", "engine", "symptoms", "root_cause", "kb_root_cause", "kb_note", "close_note", "closed_at", "connection_id"}
	err := r.db.Model(&model.Incident{}).Select(cols).
		Where("kb_archived = ? AND id <> ? AND (connection_id = ? OR engine = ?)", true, exclude, connID, engine).
		Order(gorm.Expr("CASE WHEN connection_id = ? THEN 0 ELSE 1 END, closed_at DESC", connID)).Limit(limit * 4).Find(&out).Error
	return out, err
}

// KBAdoption:已归档且 AI 给过根因分类的案例数,与其中人工根因与 AI 一致的数。
func (r *Repo) KBAdoption() (total, agreed int64, err error) {
	q := r.db.Model(&model.Incident{}).Where("kb_archived = ? AND root_cause <> ''", true)
	if err = q.Count(&total).Error; err != nil {
		return
	}
	err = r.db.Model(&model.Incident{}).Where("kb_archived = ? AND root_cause <> '' AND kb_root_cause = root_cause", true).Count(&agreed).Error
	return
}
