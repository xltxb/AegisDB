package service

import (
	"testing"

	"aegisdb/internal/model"
)

// 待确认(提交结果不明)的快照:INSERT 不许回滚,UPDATE / DELETE 可以(回滚带冲突检查)(#440)。
func TestRollbackable_PendingInsert(t *testing.T) {
	for _, c := range []struct {
		verb, status string
		ok           bool
	}{
		{"INSERT", model.RollbackPending, false},
		{"INSERT", model.RollbackAvailable, true},
		{"UPDATE", model.RollbackPending, true},
		{"DELETE", model.RollbackPending, true},
	} {
		err := rollbackable(&model.RollbackSnapshot{Verb: c.verb, Status: c.status, SizeBytes: 100})
		if (err == nil) != c.ok {
			t.Errorf("%s / %s: 应%s,实际 %v", c.verb, c.status, map[bool]string{true: "能回滚", false: "不能回滚"}[c.ok], err)
		}
	}
}
