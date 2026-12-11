package service

import (
	"bytes"
	"crypto/rand"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"

	"aegisdb/internal/model"
	"aegisdb/internal/repository"
	"aegisdb/internal/rollback"
	"aegisdb/pkg/crypto"
)

func rollbackTestServices(t *testing.T) (*Services, string) {
	t.Helper()
	crypto.SetSecretKey("test-secret")
	s := &Services{Repo: repository.New(openStore(t))}
	dir := t.TempDir()
	if err := s.Repo.SetSetting("rollback.savePath", `"`+filepath.ToSlash(dir)+`"`); err != nil {
		t.Fatal(err)
	}
	return s, dir
}

func testSnapshot() *rollback.Snapshot {
	id, _ := rollback.Of(int64(1))
	name, _ := rollback.Of("a")
	return &rollback.Snapshot{Engine: "MySQL", Table: "t", Verb: "DELETE", Columns: []string{"id", "name"},
		PK: []string{"id"}, Pre: [][]rollback.Value{{id, name}}}
}

// 快照落盘、确认、读回、篡改检测(#367)。
func TestRollbackStore_SaveLoad(t *testing.T) {
	s, dir := rollbackTestServices(t)
	row, err := s.SaveRollbackSnapshot(RollbackSnapshotMeta{SourceKind: model.RollbackFromApproval, SourceID: 7, StmtPos: 1, ConnectionID: 3, Statement: "DELETE FROM t WHERE id = 1"}, testSnapshot())
	if err != nil {
		t.Fatal(err)
	}
	if row.Status != model.RollbackPending || row.RowCount != 1 || row.SizeBytes == 0 {
		t.Fatalf("%+v", row)
	}
	if err := s.ConfirmRollbackSnapshot(row.ID); err != nil {
		t.Fatal(err)
	}
	got, _ := s.Repo.GetRollbackSnapshot(row.ID)
	if got.Status != model.RollbackAvailable || got.ExpiresAt.Sub(time.Now()) < 6*24*time.Hour {
		t.Fatalf("%+v", got)
	}
	snap, err := s.LoadRollbackSnapshot(got)
	if err != nil || snap.Table != "t" || len(snap.Pre) != 1 {
		t.Fatalf("%+v %v", snap, err)
	}
	// 内容存在存储库里,不写存放目录(#436)
	if entries, _ := os.ReadDir(dir); len(entries) != 0 {
		t.Errorf("存放目录里不该有文件: %v", entries)
	}
	// 篡改:SHA256 对不上
	if err := s.Repo.DB().Model(&model.RollbackSnapshotBlob{}).Where("file_id = ? AND seq = 0", got.FileID).
		Update("chunk", []byte("tampered")).Error; err != nil {
		t.Fatal(err)
	}
	if _, err := s.LoadRollbackSnapshot(got); !errors.Is(err, rollback.ErrTampered) {
		t.Errorf("改过的内容应报篡改: %v", err)
	}
	// 作废:内容删掉
	s.VoidRollbackSnapshot(got)
	if _, found, _ := s.Repo.RollbackSnapshotBlob(got.FileID); found {
		t.Error("作废后内容应删除")
	}
	got, _ = s.Repo.GetRollbackSnapshot(row.ID)
	if _, err := s.LoadRollbackSnapshot(got); !errors.Is(err, ErrRollbackFileGone) {
		t.Errorf("作废后读应报文件不在: %v", err)
	}
}

// 保留期:过期的删文件;已回滚的保留状态;孤儿文件超过一天才删;容量上限。
func TestRollbackStore_SweepAndCapacity(t *testing.T) {
	s, dir := rollbackTestServices(t)
	meta := RollbackSnapshotMeta{SourceKind: model.RollbackFromRelease, SourceID: 1, ConnectionID: 1}
	a, _ := s.SaveRollbackSnapshot(meta, testSnapshot())
	b, _ := s.SaveRollbackSnapshot(meta, testSnapshot())
	c, _ := s.SaveRollbackSnapshot(meta, testSnapshot())
	_ = s.ConfirmRollbackSnapshot(a.ID)
	_ = s.ConfirmRollbackSnapshot(b.ID)
	_, _ = s.Repo.SetRollbackSnapshotStatus(b.ID, "", model.RollbackRolledBack, nil)
	past := map[string]any{"expires_at": time.Now().Add(-time.Hour)}
	_, _ = s.Repo.SetRollbackSnapshotStatus(a.ID, "", model.RollbackAvailable, past)
	_, _ = s.Repo.SetRollbackSnapshotStatus(b.ID, "", model.RollbackRolledBack, past)
	orphanOld := filepath.Join(dir, "0123456789abcdef0123456789abcdef.rbk")
	orphanNew := filepath.Join(dir, "fedcba9876543210fedcba9876543210.rbk")
	other := filepath.Join(dir, "keep.txt")
	for _, p := range []string{orphanOld, orphanNew, other} {
		_ = os.WriteFile(p, []byte("x"), 0o600)
	}
	old := time.Now().Add(-48 * time.Hour)
	_ = os.Chtimes(orphanOld, old, old)
	_ = os.Chtimes(other, old, old)

	s.SweepRollbackRetention()

	ga, _ := s.Repo.GetRollbackSnapshot(a.ID)
	gb, _ := s.Repo.GetRollbackSnapshot(b.ID)
	gc, _ := s.Repo.GetRollbackSnapshot(c.ID)
	if ga.Status != model.RollbackExpired || ga.SizeBytes != 0 {
		t.Errorf("过期的应标 expired: %+v", ga)
	}
	if gb.Status != model.RollbackRolledBack || gb.SizeBytes != 0 {
		t.Errorf("已回滚的过期后保留状态、文件已删: %+v", gb)
	}
	if gc.Status != model.RollbackPending || gc.SizeBytes == 0 {
		t.Errorf("没过期的不动: %+v", gc)
	}
	for p, want := range map[string]bool{orphanOld: false, orphanNew: true, other: true} {
		_, err := os.Stat(p)
		if (err == nil) != want {
			t.Errorf("%s 存在应为 %v", filepath.Base(p), want)
		}
	}
	// 内容在存储库里:过期的删掉,没过期的还在(#436)
	if _, found, _ := s.Repo.RollbackSnapshotBlob(ga.FileID); found {
		t.Error("过期快照的内容应删除")
	}
	if _, found, _ := s.Repo.RollbackSnapshotBlob(gc.FileID); !found {
		t.Error("没过期快照的内容应还在")
	}

	if err := s.Repo.SetSetting("rollback.maxTotalMB", "1"); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Repo.SetRollbackSnapshotStatus(c.ID, "", model.RollbackPending, map[string]any{"size_bytes": int64(2 << 20)}); err != nil {
		t.Fatal(err)
	}
	if _, err := s.SaveRollbackSnapshot(meta, testSnapshot()); !errors.Is(err, ErrRollbackCapacity) {
		t.Errorf("超过容量应拒绝: %v", err)
	}
}

// 设置页把「快照存放目录」留空保存(存进去的是空串)时回落到默认目录,而不是让落盘失败(#403)。
func TestRollbackStore_EmptyDirFallsBack(t *testing.T) {
	s, _ := rollbackTestServices(t)
	for _, v := range []string{`""`, `"   "`} {
		if err := s.Repo.SetSetting("rollback.savePath", v); err != nil {
			t.Fatal(err)
		}
		if got := s.rollbackDir(); got != DefaultRollbackDir {
			t.Fatalf("留空 %s 应回落到默认目录,实际 %q", v, got)
		}
	}
}

// 升级前存在存放目录里的旧快照照样读得出、过期照样清(#436)。
func TestRollbackStore_LegacyFileStillReadable(t *testing.T) {
	s, dir := rollbackTestServices(t)
	row, err := s.SaveRollbackSnapshot(RollbackSnapshotMeta{SourceKind: model.RollbackFromApproval, SourceID: 9, ConnectionID: 1}, testSnapshot())
	if err != nil {
		t.Fatal(err)
	}
	// 模拟旧快照:内容挪到目录里的文件
	data, _, _ := s.Repo.RollbackSnapshotBlob(row.FileID)
	_ = s.Repo.DeleteRollbackSnapshotBlob(row.FileID)
	path := filepath.Join(dir, row.FileID+".rbk")
	if err := os.WriteFile(path, data, 0o600); err != nil {
		t.Fatal(err)
	}
	if snap, err := s.LoadRollbackSnapshot(row); err != nil || snap.Table != "t" {
		t.Fatalf("旧快照应读得出: %v", err)
	}
	_, _ = s.Repo.SetRollbackSnapshotStatus(row.ID, "", model.RollbackAvailable, map[string]any{"expires_at": time.Now().Add(-time.Hour)})
	s.SweepRollbackRetention()
	if _, err := os.Stat(path); !errors.Is(err, os.ErrNotExist) {
		t.Error("过期后旧文件应删除")
	}
}

// 大快照按块存、按块拼回(#436):密文超过一块(4 MB)时也读得出。
func TestRollbackStore_LargeSnapshotChunks(t *testing.T) {
	s, _ := rollbackTestServices(t)
	big := make([]byte, 9<<20)
	if _, err := rand.Read(big); err != nil { // 随机字节压不小,密文一定超过两块
		t.Fatal(err)
	}
	snap := testSnapshot()
	snap.Pre[0][1] = rollback.Value{K: "b", B: big}
	row, err := s.SaveRollbackSnapshot(RollbackSnapshotMeta{SourceKind: model.RollbackFromApproval, SourceID: 1, ConnectionID: 1}, snap)
	if err != nil {
		t.Fatal(err)
	}
	var n int64
	s.Repo.DB().Model(&model.RollbackSnapshotBlob{}).Where("file_id = ?", row.FileID).Count(&n)
	if n < 3 {
		t.Errorf("应分成至少 3 块,实际 %d", n)
	}
	got, err := s.LoadRollbackSnapshot(row)
	if err != nil || !bytes.Equal(got.Pre[0][1].B, big) {
		t.Fatalf("拼回后应一致: %v", err)
	}
}

// 按人配额(#438):一个人名下快照到了配额,只影响他自己,别人照常。
func TestRollbackStore_UserQuota(t *testing.T) {
	s, _ := rollbackTestServices(t)
	if err := s.Repo.SetSetting("rollback.maxTotalMB", "10"); err != nil { // 总量 10 MB,每人 20% = 2 MB
		t.Fatal(err)
	}
	a := RollbackSnapshotMeta{SourceKind: model.RollbackFromTerminal, SourceID: 1, ConnectionID: 1, CreatedBy: 7}
	row, err := s.SaveRollbackSnapshot(a, testSnapshot())
	if err != nil {
		t.Fatal(err)
	}
	// 把他名下的占用撑到 2 MB
	if _, err := s.Repo.SetRollbackSnapshotStatus(row.ID, "", model.RollbackPending, map[string]any{"size_bytes": int64(2 << 20)}); err != nil {
		t.Fatal(err)
	}
	if _, err := s.SaveRollbackSnapshot(a, testSnapshot()); err == nil {
		t.Errorf("超过个人配额应拒绝")
	}
	b := a
	b.CreatedBy = 8
	if _, err := s.SaveRollbackSnapshot(b, testSnapshot()); err != nil {
		t.Errorf("别人不受影响: %v", err)
	}
	// 调高比例后他又能存
	if err := s.Repo.SetSetting("rollback.userQuotaPct", "50"); err != nil {
		t.Fatal(err)
	}
	if _, err := s.SaveRollbackSnapshot(a, testSnapshot()); err != nil {
		t.Errorf("调高配额后应能存: %v", err)
	}
}
