package service

import (
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"log/slog"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"time"

	"aegisdb/internal/apimsg"
	"aegisdb/internal/model"
	"aegisdb/internal/rollback"
)

// 回滚快照的存放(#367):网关磁盘上的加密文件 + 元数据表。
//
// 写入顺序是执行器定的(#02):事务提交前先落盘并记一行 pending,提交后改 available;事务回滚了就作废并删文件。

const (
	defaultRollbackMaxRows       = 10000
	defaultRollbackRetentionDays = 7
	defaultRollbackMaxTotalMB    = 10240
	rollbackSweepBatch           = 200
	rollbackFileExt              = ".rbk"
)

// rollbackFileRe:网关自己写出的快照文件名。孤儿清理只删这种形状的文件 —— 目录是运维指定的,
// 证明不了是自己写的就不删。
var rollbackFileRe = regexp.MustCompile(`^[0-9a-f]{32}\.rbk$`)

// RollbackMaxRows 是单条语句最多备份的行数。
func (s *Services) RollbackMaxRows() int {
	n := s.settingInt("rollback.maxRows", defaultRollbackMaxRows)
	if n < 1 {
		return defaultRollbackMaxRows
	}
	return n
}

// RollbackRetentionDays 是快照保留的天数(至少 1 天:快照的意义就是出事后还在)。
func (s *Services) RollbackRetentionDays() int {
	d := s.settingInt("rollback.retentionDays", defaultRollbackRetentionDays)
	if d < 1 {
		return defaultRollbackRetentionDays
	}
	return d
}

// DefaultRollbackDir 是快照的默认存放目录(相对后端的运行目录)。
const DefaultRollbackDir = "rollback"

// rollbackDir:设置留空(设置页保存时会把空串写进去)回落到默认目录。
func (s *Services) rollbackDir() string {
	if p := strings.TrimSpace(s.settingString("rollback.savePath", "")); p != "" {
		return p
	}
	return DefaultRollbackDir
}

// rollbackSaveMu 把"查已用量 + 写文件 + 建记录"串起来,并发保存不会一起越过总容量上限。
var rollbackSaveMu sync.Mutex

func (s *Services) rollbackMaxTotalBytes() int64 {
	mb := s.settingInt("rollback.maxTotalMB", defaultRollbackMaxTotalMB)
	if mb < 1 {
		mb = defaultRollbackMaxTotalMB
	}
	return int64(mb) << 20
}

// rollbackUserQuotaBytes:一个人名下快照合计的上限,总容量的 rollback.userQuotaPct%(默认 20%,#438)。
func (s *Services) rollbackUserQuotaBytes() int64 {
	pct := s.settingInt("rollback.userQuotaPct", defaultRollbackUserQuotaPct)
	if pct < 1 || pct > 100 {
		pct = defaultRollbackUserQuotaPct
	}
	return s.rollbackMaxTotalBytes() * int64(pct) / 100
}

const defaultRollbackUserQuotaPct = 20

// ErrRollbackUserQuota:这个人名下的快照到了配额,这一份存不下(只影响他自己)。
var ErrRollbackUserQuota = apimsg.Errorf("你名下的回滚快照已占满个人配额,这一份存不下;可等旧快照过期,或请管理员调高 rollback.userQuotaPct")

// ErrRollbackCapacity:快照总量到了上限,这一份存不下。
var ErrRollbackCapacity = apimsg.Errorf("回滚快照已占满容量上限,这一份存不下;请清理或调高 rollback.maxTotalMB")

// RollbackSnapshotMeta 是记一份快照需要的来源信息。
type RollbackSnapshotMeta struct {
	SourceKind   string
	SourceID     int64
	StageID      int64
	StmtPos      int
	ConnectionID int64
	Statement    string
	CreatedBy    int64
}

// SaveRollbackSnapshot 把快照加密落盘,记一行 pending。调用方在事务提交后调 ConfirmRollbackSnapshot,
// 没提交时调 VoidRollbackSnapshot。
func (s *Services) SaveRollbackSnapshot(meta RollbackSnapshotMeta, snap *rollback.Snapshot) (*model.RollbackSnapshot, error) {
	idb := make([]byte, 16)
	if _, err := rand.Read(idb); err != nil {
		return nil, err
	}
	fileID := hex.EncodeToString(idb)
	sealed, err := rollback.Seal(snap, fileID)
	if err != nil {
		return nil, err
	}
	rollbackSaveMu.Lock()
	defer rollbackSaveMu.Unlock()
	used, err := s.Repo.RollbackSnapshotBytes()
	if err != nil {
		return nil, err
	}
	if used+int64(len(sealed)) > s.rollbackMaxTotalBytes() {
		return nil, ErrRollbackCapacity
	}
	// 按人配额:一个人反复做大改动占满总容量时,只影响他自己,不影响别人(#438)
	if meta.CreatedBy > 0 {
		mine, err := s.Repo.RollbackSnapshotBytesBy(meta.CreatedBy)
		if err != nil {
			return nil, err
		}
		if mine+int64(len(sealed)) > s.rollbackUserQuotaBytes() {
			return nil, ErrRollbackUserQuota
		}
	}
	sum := sha256.Sum256(sealed)
	now := time.Now()
	row := &model.RollbackSnapshot{
		SourceKind: meta.SourceKind, SourceID: meta.SourceID, StageID: meta.StageID, StmtPos: meta.StmtPos,
		ConnectionID: meta.ConnectionID, Engine: snap.Engine, SchemaName: clipColumn(snap.Schema, 128),
		Tbl: clipColumn(snap.Table, 128), Verb: snap.Verb,
		PKCols: clipColumn(strings.Join(snap.PK, ","), 512), SetCols: clipColumn(strings.Join(snap.SetCols, ","), 1024),
		RowCount: snapRowCount(snap), Statement: clipColumn(meta.Statement, 2000),
		FileID: fileID, SHA256: hex.EncodeToString(sum[:]), SizeBytes: int64(len(sealed)),
		Status: model.RollbackPending, CreatedBy: meta.CreatedBy, CreatedAt: now, UpdatedAt: now,
		ExpiresAt: now.AddDate(0, 0, s.RollbackRetentionDays()),
	}
	// 密文存进存储库,与这一行在同一个事务里(#436):多副本共用,改了存放目录也不影响
	if err := s.Repo.CreateRollbackSnapshotWithBlob(row, sealed); err != nil {
		return nil, err
	}
	return row, nil
}

// dropRollbackContent 删一份快照的内容:库里的密文,以及升级前留在存放目录里的旧文件。
func (s *Services) dropRollbackContent(fileID string) {
	if err := s.Repo.DeleteRollbackSnapshotBlob(fileID); err != nil {
		slog.Error("rollback: delete snapshot content failed", "file", fileID, "err", err)
	}
	_ = os.Remove(filepath.Join(s.rollbackDir(), fileID+rollbackFileExt))
}

// ConfirmRollbackSnapshot:执行事务已提交,快照可用。
func (s *Services) ConfirmRollbackSnapshot(id int64) error {
	_, err := s.Repo.SetRollbackSnapshotStatus(id, model.RollbackPending, model.RollbackAvailable, nil)
	return err
}

// VoidRollbackSnapshot:执行事务没有提交,快照作废,内容删掉。
func (s *Services) VoidRollbackSnapshot(row *model.RollbackSnapshot) {
	s.dropRollbackContent(row.FileID)
	if _, err := s.Repo.SetRollbackSnapshotStatus(row.ID, "", model.RollbackVoid, map[string]any{"size_bytes": 0}); err != nil {
		slog.Error("rollback: void snapshot failed", "id", row.ID, "err", err)
	}
}

// ErrRollbackFileGone:快照文件已经不在了(过期清理或被删)。
var ErrRollbackFileGone = apimsg.Errorf("回滚快照的文件已经不在了(过了保留期或被删除)")

// LoadRollbackSnapshot 读出并解开一份快照,先核对 SHA256。
func (s *Services) LoadRollbackSnapshot(row *model.RollbackSnapshot) (*rollback.Snapshot, error) {
	if row.SizeBytes == 0 || row.Status == model.RollbackExpired || row.Status == model.RollbackVoid {
		return nil, ErrRollbackFileGone
	}
	data, found, err := s.Repo.RollbackSnapshotBlob(row.FileID)
	if err != nil {
		return nil, err
	}
	if !found { // 升级前存在存放目录里的旧快照
		data, err = os.ReadFile(filepath.Join(s.rollbackDir(), row.FileID+rollbackFileExt))
		if errors.Is(err, os.ErrNotExist) {
			return nil, ErrRollbackFileGone
		}
		if err != nil {
			return nil, err
		}
	}
	sum := sha256.Sum256(data)
	if hex.EncodeToString(sum[:]) != row.SHA256 {
		return nil, rollback.ErrTampered
	}
	return rollback.Open(data, row.FileID)
}

// SweepRollbackRetention 删过期快照的文件,并清掉没有记录认领、超过一天的孤儿文件。可以放在定时器上反复调。
func (s *Services) SweepRollbackRetention() {
	now := time.Now()
	rows, err := s.Repo.ExpiredRollbackSnapshots(now, rollbackSweepBatch)
	if err != nil {
		slog.Error("rollback retention: listing expired snapshots failed", "err", err)
		return
	}
	dir := s.rollbackDir()
	for _, r := range rows {
		if err := s.Repo.DeleteRollbackSnapshotBlob(r.FileID); err != nil {
			slog.Error("rollback retention: delete content failed", "id", r.ID, "err", err)
			continue
		}
		if err := os.Remove(filepath.Join(dir, r.FileID+rollbackFileExt)); err != nil && !errors.Is(err, os.ErrNotExist) {
			slog.Error("rollback retention: delete file failed", "id", r.ID, "err", err)
			continue
		}
		to := model.RollbackExpired
		if r.Status == model.RollbackRolledBack || r.Status == model.RollbackPartial {
			to = r.Status // 已回滚过的保留原状态,只记文件已删
		}
		if _, err := s.Repo.SetRollbackSnapshotStatus(r.ID, r.Status, to, map[string]any{"size_bytes": 0}); err != nil {
			slog.Error("rollback retention: mark expired failed", "id", r.ID, "err", err)
		}
	}
	s.sweepRollbackOrphans(dir, now)
}

func (s *Services) sweepRollbackOrphans(dir string, now time.Time) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return
	}
	claimed, err := s.Repo.RollbackFileIDs()
	if err != nil {
		return
	}
	for _, e := range entries {
		name := e.Name()
		tmp := strings.HasSuffix(name, rollbackFileExt+".tmp") && rollbackFileRe.MatchString(strings.TrimSuffix(name, ".tmp"))
		if e.IsDir() || !(rollbackFileRe.MatchString(name) || tmp) {
			continue
		}
		info, err := e.Info()
		if err != nil || now.Sub(info.ModTime()) < 24*time.Hour {
			continue // 刚写的文件可能还没来得及记那一行
		}
		if !tmp && claimed[strings.TrimSuffix(name, rollbackFileExt)] {
			continue
		}
		if err := os.Remove(filepath.Join(dir, name)); err == nil {
			slog.Info("rollback retention: removed orphan file", "file", name)
		}
	}
}

// snapRowCount:快照涉及的行数(INSERT 是插入的行,其余是改 / 删之前的行)。
func snapRowCount(s *rollback.Snapshot) int {
	if s.Verb == "INSERT" {
		return len(s.Post)
	}
	return len(s.Pre)
}
