package service

import (
	"testing"

	"aegisdb/internal/model"
)

// 审计记录执行耗时(#454):耗时进哈希,0 毫秒也原样存下(不被列默认值换成 -1),链照样验得过;改了耗时就破链。
func TestAudit_ExecMsStoredAndHashed(t *testing.T) {
	g, s := pgAuditStore(t)
	actor := &model.User{ID: 1, Name: "林薇"}
	for _, ms := range []int64{0, -1, 1234} {
		a := s.appendAudit(actor, nil, "SELECT 1", "low", "executed", "", "", "exec", "", ms)
		if a == nil || a.ID == 0 {
			t.Fatal("没写进去")
		}
		var got model.AuditLog
		if err := g.First(&got, a.ID).Error; err != nil {
			t.Fatal(err)
		}
		if got.ExecMs != ms {
			t.Errorf("耗时 %d 存成了 %d", ms, got.ExecMs)
		}
	}
	if rep, err := s.VerifyAuditChain(0); err != nil || !rep.OK {
		t.Fatalf("链应验得过: %+v %v", rep, err)
	}
	if err := g.Model(&model.AuditLog{}).Where("id = ?", 3).Update("exec_ms", 1).Error; err != nil {
		t.Fatal(err)
	}
	if rep, _ := s.VerifyAuditChain(0); rep.OK {
		t.Error("改了耗时应破链")
	}
}
