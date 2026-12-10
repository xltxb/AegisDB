package repository

import (
	"errors"
	"time"

	"gorm.io/gorm"

	"aegisdb/internal/model"
)

// 回滚快照(#367)。

func (r *Repo) CreateRollbackSnapshot(row *model.RollbackSnapshot) error {
	return r.db.Create(row).Error
}

func (r *Repo) GetRollbackSnapshot(id int64) (*model.RollbackSnapshot, error) {
	var row model.RollbackSnapshot
	if err := r.db.First(&row, id).Error; err != nil {
		return nil, err
	}
	return &row, nil
}

// RollbackSnapshotsOf 是一张单据上的快照,按第几条排序。
func (r *Repo) RollbackSnapshotsOf(kind string, sourceID int64) ([]model.RollbackSnapshot, error) {
	var rows []model.RollbackSnapshot
	err := r.db.Where("source_kind = ? AND source_id = ?", kind, sourceID).Order("stage_id asc, stmt_pos asc, id asc").Find(&rows).Error
	return rows, err
}

// SetRollbackSnapshotStatus 改状态;from 非空时只在当前状态是 from 时改(条件更新,两个副本只有一个改得动)。
// 返回是否改动了。
func (r *Repo) SetRollbackSnapshotStatus(id int64, from, to string, extra map[string]any) (bool, error) {
	fields := map[string]any{"status": to, "updated_at": time.Now()}
	for k, v := range extra {
		fields[k] = v
	}
	q := r.db.Model(&model.RollbackSnapshot{}).Where("id = ?", id)
	if from != "" {
		q = q.Where("status = ?", from)
	}
	res := q.Updates(fields)
	return res.RowsAffected > 0, res.Error
}

// ExpiredRollbackSnapshots 是过了保留期、文件还在的快照(size_bytes > 0 表示文件还在)。
func (r *Repo) ExpiredRollbackSnapshots(now time.Time, limit int) ([]model.RollbackSnapshot, error) {
	var rows []model.RollbackSnapshot
	err := r.db.Where("size_bytes > 0 AND status <> ? AND expires_at < ?", model.RollbackVoid, now).
		Order("id asc").Limit(limit).Find(&rows).Error
	return rows, err
}

// RollbackSnapshotBytes 是文件还在的快照占用的总字节数(容量上限用)。
func (r *Repo) RollbackSnapshotBytes() (int64, error) {
	var n int64
	err := r.db.Model(&model.RollbackSnapshot{}).
		Where("size_bytes > 0").
		Select("COALESCE(SUM(size_bytes), 0)").Scan(&n).Error
	return n, err
}

// RollbackFileIDs 是记录里还认领着文件的 file_id(孤儿文件清理用)。
func (r *Repo) RollbackFileIDs() (map[string]bool, error) {
	var ids []string
	err := r.db.Model(&model.RollbackSnapshot{}).
		Where("size_bytes > 0").
		Pluck("file_id", &ids).Error
	out := make(map[string]bool, len(ids))
	for _, id := range ids {
		out[id] = true
	}
	return out, err
}

// RollbackSnapshotsOfTicket 是挂在一张回滚单上的快照(整单回滚时有多份),按执行顺序排。
func (r *Repo) RollbackSnapshotsOfTicket(approvalID int64) ([]model.RollbackSnapshot, error) {
	var rows []model.RollbackSnapshot
	err := r.db.Where("rollback_id = ?", approvalID).Order("stage_id asc, stmt_pos asc, id asc").Find(&rows).Error
	return rows, err
}

// SetRollbackSnapshotSource 把快照挂到来源记录上(终端执行:审计记录 id,执行完才知道)。
func (r *Repo) SetRollbackSnapshotSource(ids []int64, sourceID int64) error {
	return r.db.Model(&model.RollbackSnapshot{}).Where("id IN ?", ids).Update("source_id", sourceID).Error
}

// LinkRollbackTicket 把快照挂到回滚单上:只在 rollback_id 仍是调用方读到的 old 时才改(CAS)。
// 两张回滚单同时抢同一份快照时只有一张挂得上(#409)。
func (r *Repo) LinkRollbackTicket(id, old, apID int64) (bool, error) {
	res := r.db.Model(&model.RollbackSnapshot{}).Where("id = ? AND rollback_id = ?", id, old).
		Updates(map[string]any{"rollback_id": apID, "updated_at": time.Now()})
	return res.RowsAffected > 0, res.Error
}

// GetAuditLog 按 id 读一条审计记录;没有时返回 nil, nil。
func (r *Repo) GetAuditLog(id int64) (*model.AuditLog, error) {
	var a model.AuditLog
	err := r.db.Where("id = ?", id).Take(&a).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &a, nil
}
