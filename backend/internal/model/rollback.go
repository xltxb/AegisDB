package model

import "time"

// RollbackSnapshot 是数据变更回滚脚本的一份快照:一条 UPDATE / DELETE 执行前锁读出的行(加密文件在网关磁盘上),
// 以及它来自哪张单据的第几条(#367)。
//
// 状态:执行事务提交前先记 pending;提交后改 available。网关在两步之间崩掉时它停在 pending —— 改动有没有生效
// 不知道,但回滚语句带着冲突检查(插回已存在的主键、改回已被改过的行都会跳过),照样可以发起。
type RollbackSnapshot struct {
	ID           int64     `gorm:"primaryKey;autoIncrement" json:"id"`
	SourceKind   string    `gorm:"size:16;not null;index:idx_rollback_source,priority:1" json:"sourceKind"` // approval / release
	SourceID     int64     `gorm:"not null;index:idx_rollback_source,priority:2" json:"sourceId"`
	StageID      int64     `gorm:"not null;default:0" json:"stageId"` // 发布单的执行阶段
	StmtPos      int       `gorm:"not null;default:0" json:"stmtPos"` // 第几条(从 1 起)
	ConnectionID int64     `gorm:"not null" json:"connectionId"`
	Engine       string    `gorm:"size:32;not null" json:"engine"`
	SchemaName   string    `gorm:"size:128;not null;default:''" json:"schemaName"`
	Tbl          string    `gorm:"column:table_name;size:128;not null" json:"tableName"`
	Verb         string    `gorm:"size:8;not null" json:"verb"`
	PKCols       string    `gorm:"size:512;not null;default:''" json:"pkCols"`
	SetCols      string    `gorm:"size:1024;not null;default:''" json:"setCols"`
	RowCount     int       `gorm:"not null;default:0" json:"rowCount"`
	Statement    string    `gorm:"size:2000;not null;default:''" json:"-"` // 原语句,可能带敏感字面量:不下发(#409)
	FileID       string    `gorm:"size:64;not null;uniqueIndex:uk_rollback_file" json:"-"`
	SHA256       string    `gorm:"column:sha256;size:64;not null" json:"-"`
	SizeBytes    int64     `gorm:"not null;default:0" json:"sizeBytes"`
	Status       string    `gorm:"size:16;not null;index:idx_rollback_status,priority:1" json:"status"`
	RollbackID   int64     `gorm:"not null;default:0" json:"rollbackApprovalId"` // 回滚单(审批单 id)
	CreatedBy    int64     `gorm:"not null;default:0" json:"createdBy"`
	CreatedAt    time.Time `json:"createdAt"`
	ExpiresAt    time.Time `gorm:"index:idx_rollback_status,priority:2" json:"expiresAt"`
	UpdatedAt    time.Time `json:"updatedAt"`
}

func (RollbackSnapshot) TableName() string { return "tbl_rollback_snapshot" }

// 快照状态。
const (
	RollbackPending    = "pending"     // 执行事务还没确认提交
	RollbackAvailable  = "available"   // 可以发起回滚
	RollbackExpired    = "expired"     // 过了保留期,文件已删(已回滚 / 部分回滚的过期后保留原状态,size_bytes 归 0 表示文件已删)
	RollbackRolledBack = "rolled_back" // 已回滚
	RollbackPartial    = "partial"     // 回滚了一部分(有冲突行被跳过)
	RollbackVoid       = "void"        // 执行事务没有提交,快照作废(文件已删)
)

// 快照来源。
const (
	RollbackFromApproval = "approval"
	RollbackFromRelease  = "release"
	RollbackFromTerminal = "terminal" // 终端直接执行(#391):source_id 是那次执行的审计记录
)

// RollbackSnapshotBlob 是一份快照加密内容的一块(#436)。按 seq 顺序拼起来就是整份密文。
type RollbackSnapshotBlob struct {
	FileID string `gorm:"column:file_id;size:64;primaryKey"`
	Seq    int    `gorm:"column:seq;primaryKey"`
	Chunk  []byte `gorm:"column:chunk"`
}

func (RollbackSnapshotBlob) TableName() string { return "tbl_rollback_snapshot_blob" }
