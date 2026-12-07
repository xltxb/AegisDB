package model

import "time"

// LiveEvent 是 MySQL 存储库上跨副本转发的一条实时推送(#276)。只留几分钟;PostgreSQL 存储库走 pg_notify,不写这张表。
type LiveEvent struct {
	ID        int64     `gorm:"primaryKey;autoIncrement"`
	Origin    string    `gorm:"size:32;not null"`
	Kind      string    `gorm:"size:16;not null"`
	RefID     int64     `gorm:"not null;default:0"`
	Status    string    `gorm:"size:16;not null;default:''"`
	CreatedAt time.Time `gorm:"index:idx_live_event_created"`
}

func (LiveEvent) TableName() string { return "tbl_live_event" }
