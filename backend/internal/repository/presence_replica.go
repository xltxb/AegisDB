package repository

import (
	"time"

	"gorm.io/gorm"
	"gorm.io/gorm/clause"

	"aegisdb/internal/model"
)

// 「在线用户」跨副本快照(#278)。时间一律用数据库的时钟:各副本的时钟不必一致。

// SavePresenceReplica 写(或改写)一个副本的快照。
func (r *Repo) SavePresenceReplica(replica, payload string) error {
	return r.db.Model(&model.PresenceReplica{}).Clauses(clause.OnConflict{
		Columns:   []clause.Column{{Name: "replica"}},
		DoUpdates: clause.AssignmentColumns([]string{"payload", "updated_at"}),
	}).Create(map[string]any{"replica": replica, "payload": payload, "updated_at": gorm.Expr("CURRENT_TIMESTAMP(3)")}).Error
}

// PresenceReplicaRow 是一行快照,带它离现在多久(按数据库时钟算)。
type PresenceReplicaRow struct {
	Replica string
	Payload string
	Age     time.Duration
}

// ListPresenceReplicas 取全部副本的快照。
func (r *Repo) ListPresenceReplicas() ([]PresenceReplicaRow, error) {
	var rows []struct {
		Replica   string
		Payload   string
		UpdatedAt time.Time
		DBNow     time.Time
	}
	if err := r.db.Raw("SELECT replica, payload, updated_at, CURRENT_TIMESTAMP(3) AS db_now FROM tbl_presence_replica").Scan(&rows).Error; err != nil {
		return nil, err
	}
	out := make([]PresenceReplicaRow, 0, len(rows))
	for _, x := range rows {
		out = append(out, PresenceReplicaRow{Replica: x.Replica, Payload: x.Payload, Age: x.DBNow.Sub(x.UpdatedAt)})
	}
	return out, nil
}

// DeletePresenceReplica 删掉一个副本的快照(正常退出时)。
func (r *Repo) DeletePresenceReplica(replica string) error {
	return r.db.Where("replica = ?", replica).Delete(&model.PresenceReplica{}).Error
}
