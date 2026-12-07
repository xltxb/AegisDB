package repository

import (
	"time"

	"aegisdb/internal/model"
)

// 跨副本实时推送在 MySQL 存储库上的事件表(#276)。

// AddLiveEvent 写一条事件;created_at 用数据库时间(各副本时钟不必一致)。
func (r *Repo) AddLiveEvent(e *model.LiveEvent) error {
	return r.db.Exec("INSERT INTO tbl_live_event (origin, kind, ref_id, status, created_at) VALUES (?, ?, ?, ?, CURRENT_TIMESTAMP(3))",
		e.Origin, e.Kind, e.RefID, e.Status).Error
}

// MaxLiveEventID 当前最大的事件 ID(没有事件时为 0)。轮询从这里开始,不重放启动前的事件。
func (r *Repo) MaxLiveEventID() (int64, error) {
	var id int64
	err := r.db.Raw("SELECT COALESCE(MAX(id), 0) FROM tbl_live_event").Scan(&id).Error
	return id, err
}

// LiveEventsAfter 取 ID 大于 after 的事件,按 ID 升序,最多 limit 条。
func (r *Repo) LiveEventsAfter(after int64, limit int) ([]model.LiveEvent, error) {
	var out []model.LiveEvent
	err := r.db.Where("id > ?", after).Order("id").Limit(limit).Find(&out).Error
	return out, err
}

// PruneLiveEvents 删掉 older 之前的事件(按数据库时间)。
func (r *Repo) PruneLiveEvents(older time.Duration) error {
	return r.db.Exec("DELETE FROM tbl_live_event WHERE created_at < ?", time.Now().Add(-older)).Error
}
