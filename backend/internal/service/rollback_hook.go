package service

import (
	"context"
	"errors"
	"strings"
	"time"

	"aegisdb/internal/apimsg"
	"aegisdb/internal/gateway"
	"aegisdb/internal/model"
	"aegisdb/internal/rollback"
)

// 执行通道里的回滚快照(#373 起):审批单执行、发布执行阶段在 ctx 上挂一个 rollbackHook,逐条执行时
// UPDATE / DELETE 改走事务内备份执行器(gateway.RunWithRollbackSnapshot)。
//
// 做不了快照(gateway.NoSnapshotError,原语句没有执行)时按实例所在分层的「回滚脚本可缺」:
// 开 = 照常执行,记下这一条没有回滚脚本;关 = 不执行,整批停在这一条。

type rollbackHookKey struct{}

type rollbackHook struct {
	meta     RollbackSnapshotMeta // 来源;StmtPos 逐条填
	optional bool                 // 分层的「回滚脚本可缺」;终端恒为真
	terminal bool                 // 终端直接执行:提示语不同
	pos      int                  // 已经走到第几条(从 1 起)

	snapshots []int64        // 生成的快照
	missing   []rollbackMiss // 照常执行、没有回滚脚本的
	blocked   bool           // 有一条按分层策略没有执行
	executed  int            // 真正下发过的语句条数(拦下的那条不算)
}

type rollbackMiss struct {
	pos int
	err error
}

func withRollbackHook(ctx context.Context, h *rollbackHook) context.Context {
	return context.WithValue(ctx, rollbackHookKey{}, h)
}

func rollbackHookOf(ctx context.Context) *rollbackHook {
	h, _ := ctx.Value(rollbackHookKey{}).(*rollbackHook)
	return h
}

// newRollbackHook 给一次执行建钩子;实例不能真实执行(模拟连接)时返回 nil。
func (s *Services) newRollbackHook(conn *model.Connection, meta RollbackSnapshotMeta) *rollbackHook {
	if !gateway.RealExecSupported(conn) || !gateway.RollbackEngineSupported(conn.Engine) {
		return nil
	}
	meta.ConnectionID = conn.ID
	return &rollbackHook{meta: meta, optional: s.tierRollbackOptional(conn)}
}

// runStmt 执行一条语句;ctx 上挂着回滚钩子时,UPDATE / DELETE 先做回滚快照。
func (s *Services) runStmt(ctx context.Context, conn *model.Connection, stmt string, timeout time.Duration) gateway.ExecResult {
	h := rollbackHookOf(ctx)
	if h == nil {
		return s.Executor.Run(ctx, conn, stmt, timeout)
	}
	h.pos++
	if v := strings.ToUpper(gateway.ParseVerb(stmt)); v != "UPDATE" && v != "DELETE" && v != "INSERT" {
		h.executed++
		return s.Executor.Run(ctx, conn, stmt, timeout)
	}
	meta := h.meta
	meta.StmtPos = h.pos
	meta.Statement = stmt
	var row *model.RollbackSnapshot
	res, _, err := gateway.RunWithRollbackSnapshot(ctx, conn, stmt, s.RollbackMaxRows(), timeout, func(snap *rollback.Snapshot) error {
		r, err := s.SaveRollbackSnapshot(meta, snap)
		row = r
		return err
	})
	var ns *gateway.NoSnapshotError
	switch {
	case err == nil && row == nil: // 没有改到任何行:不留快照
		h.executed++
		return res
	case err == nil:
		// 确认失败时快照停在 pending:改动已经提交,回滚语句带冲突检查,照样可以发起
		_ = s.ConfirmRollbackSnapshot(row.ID)
		h.snapshots = append(h.snapshots, row.ID)
		h.executed++
		return res
	case errors.As(err, &ns):
		if h.optional {
			h.missing = append(h.missing, rollbackMiss{pos: h.pos, err: err})
			h.executed++
			return s.Executor.Run(ctx, conn, stmt, timeout)
		}
		h.blocked = true
		m := apimsg.Sprintf("第 %d 条做不了回滚快照,按分层策略没有执行:%s。可以改写成能备份的写法(单表、有主键、条件里没有易变函数、受影响的行在上限以内)后重新提单,或请管理员打开该分层的「回滚脚本可缺」", h.pos, err)
		return gateway.ExecResult{Output: m.S, OutputRef: m.Ref, Err: errors.New(m.S)}
	default:
		// 落盘之后提交出错:改动是否生效不确定,快照保留(停在待确认),不作废(#440)。回滚带冲突检查;
		// 待确认的 INSERT 快照不许回滚(见 rollbackable)。
		if row != nil {
			h.snapshots = append(h.snapshots, row.ID)
		}
		h.executed++ // 事务已经开过;到底生没生效以报错为准,不当作"没有下发"
		m := apimsg.Sprintf("%s", err)
		return gateway.ExecResult{Output: m.S, OutputRef: m.Ref, Err: err}
	}
}

// decorate 在执行结果后面写上回滚快照的情况。
func (h *rollbackHook) decorate(res gateway.ExecResult) gateway.ExecResult {
	if h == nil || (len(h.snapshots) == 0 && len(h.missing) == 0) {
		return res
	}
	m := apimsg.M{S: res.Output, Ref: res.OutputRef}
	if n := len(h.snapshots); n > 0 && h.terminal {
		m = apimsg.Sprintf("%s · 已生成回滚快照 %d 份,可在结果下方预览、发起回滚", m, n)
	} else if n > 0 {
		m = apimsg.Sprintf("%s · 已生成回滚快照 %d 份,可在单据详情里发起回滚", m, n)
	}
	if len(h.missing) > 0 && h.terminal {
		list := make([]string, len(h.missing))
		for i, x := range h.missing {
			list[i] = apimsg.Sprintf("第 %d 条:%s", x.pos, x.err).S
		}
		m = apimsg.Sprintf("%s · 以下语句没有回滚脚本:%s", m, strings.Join(list, ";"))
	} else if len(h.missing) > 0 {
		list := make([]string, len(h.missing))
		for i, x := range h.missing {
			list[i] = apimsg.Sprintf("第 %d 条:%s", x.pos, x.err).S
		}
		m = apimsg.Sprintf("%s · 以下语句没有回滚脚本(分层允许照常执行):%s", m, strings.Join(list, ";"))
	}
	res.Output, res.OutputRef = m.S, m.Ref
	return res
}
