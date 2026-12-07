package model

import "time"

// PresenceReplica 是一个副本的在线快照(#278):payload 是 presence.Snapshot 的 JSON 数组。
type PresenceReplica struct {
	Replica   string    `gorm:"primaryKey;size:32"`
	Payload   string    `gorm:"type:mediumtext"`
	UpdatedAt time.Time `gorm:"autoUpdateTime:false"`
}

func (PresenceReplica) TableName() string { return "tbl_presence_replica" }
