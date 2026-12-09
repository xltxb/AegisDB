package service

import (
	"context"
	"fmt"
	"log/slog"
	"strings"

	"aegisdb/internal/apimsg"
	"aegisdb/internal/dto"
	"aegisdb/internal/gateway"
	"aegisdb/internal/model"
)

// 回滚单(#381):从一份回滚快照发起,按高危审批,批准后由发起人执行。

// rollbackable:快照还能不能发起回滚。
func rollbackable(r *model.RollbackSnapshot) error {
	switch r.Status {
	case model.RollbackAvailable, model.RollbackPending:
	case model.RollbackRolledBack, model.RollbackPartial:
		return apimsg.Errorf("这份快照已经回滚过了")
	case model.RollbackExpired:
		return apimsg.Errorf("这份快照已过保留期,文件已删除,不能再回滚")
	default:
		return apimsg.Errorf("这份快照已作废(原语句没有生效),不需要回滚")
	}
	if r.SizeBytes == 0 {
		return ErrRollbackFileGone
	}
	return nil
}

// rollbackTicketOpen:快照上挂着的回滚单是不是还在路上(待审批、已批待执行、执行中、已执行成功)。
func (s *Services) rollbackTicketOpen(r *model.RollbackSnapshot) (*model.Approval, bool) {
	if r.RollbackID == 0 {
		return nil, false
	}
	ap, err := s.Repo.GetApproval(r.RollbackID)
	if err != nil || ap == nil {
		return nil, false
	}
	switch ap.Status {
	case model.StatusPending:
		return ap, true
	case model.StatusApproved:
		return ap, ap.ExecStatus != model.ExecStatusFailed
	}
	return ap, false
}

// RequestRollback 从一份快照发起回滚单。
func (s *Services) RequestRollback(actor *model.User, snapshotID int64, reason string) (*model.Approval, error) {
	row, err := s.Repo.GetRollbackSnapshot(snapshotID)
	if err != nil {
		return nil, ErrNotFound
	}
	conn, _ := s.Repo.GetConnection(row.ConnectionID)
	if conn == nil {
		return nil, apimsg.Errorf("快照所在的实例已不存在")
	}
	if !s.canAccessConn(actor, conn) {
		return nil, ErrForbidden
	}
	if strings.TrimSpace(reason) == "" {
		return nil, apimsg.Errorf("请填写回滚原因")
	}
	if err := rollbackable(row); err != nil {
		return nil, err
	}
	if ap, open := s.rollbackTicketOpen(row); open {
		return nil, apimsg.Errorf("这份快照已有回滚单 %s", ap.ApNo)
	}
	snap, err := s.LoadRollbackSnapshot(row) // 文件在不在、校验过不过,发起时就说
	if err != nil {
		return nil, err
	}
	source := s.rollbackSourceNo(row)
	cmd := fmt.Sprintf("ROLLBACK 快照 #%d · %s %s · %d 行 · 来自 %s 第 %d 条", row.ID, row.Verb, strings.Trim(row.SchemaName+"."+row.Tbl, "."), row.RowCount, source, row.StmtPos)
	// 连到快照执行时所在的库(PG 换库就是换数据库);回滚语句本身带完整限定名
	applyTargetDatabase(conn, snap.Database)
	v := gateway.Verdict{Action: gateway.ActionApprove, Risk: model.RiskHigh, Rule: "回滚单"}
	ap, _, err := s.createApprovalWith(actor, conn, cmd, v, reason, func(a *model.Approval) { a.RollbackSnapshotID = row.ID })
	if err != nil {
		return nil, err
	}
	if _, err := s.Repo.SetRollbackSnapshotStatus(row.ID, row.Status, row.Status, map[string]any{"rollback_id": ap.ID}); err != nil {
		slog.Error("rollback: link ticket failed", "snapshot", row.ID, "ap", ap.ApNo, "err", err)
	}
	s.recordAudit(actor, conn, "ROLLBACK-REQUEST "+ap.ApNo+" :: "+cmd, model.RiskHigh, model.ResultPending, ap.ApNo, "intercept")
	return ap, nil
}

// rollbackSourceNo:快照来自哪张单据(审批单号或发布单号)。
func (s *Services) rollbackSourceNo(r *model.RollbackSnapshot) string {
	switch r.SourceKind {
	case model.RollbackFromApproval:
		if ap, err := s.Repo.GetApproval(r.SourceID); err == nil && ap != nil {
			return ap.ApNo
		}
	case model.RollbackFromRelease:
		if rel, err := s.Repo.GetRelease(r.SourceID); err == nil && rel != nil {
			return rel.RelNo
		}
	}
	return fmt.Sprintf("%s #%d", r.SourceKind, r.SourceID)
}

// executeApprovedRollback 执行一张已批准的回滚单(ExecuteApproved 的分支;访问、维护态、MFA 已查过)。
func (s *Services) executeApprovedRollback(actor *model.User, ap *model.Approval, conn *model.Connection) (*dto.ExecResp, error) {
	row, err := s.Repo.GetRollbackSnapshot(ap.RollbackSnapshotID)
	if err != nil {
		return nil, apimsg.Errorf("这张回滚单的快照不存在")
	}
	if row.RollbackID != ap.ID {
		return nil, apimsg.Errorf("这份快照已改由别的回滚单处理")
	}
	if row.ConnectionID != conn.ID {
		return nil, apimsg.Errorf("回滚单的实例与快照的实例不一致")
	}
	if err := rollbackable(row); err != nil {
		return nil, err
	}
	snap, err := s.LoadRollbackSnapshot(row)
	if err != nil {
		return nil, err
	}
	// 生成的语句逐条按执行人复判:回滚也是一次写,执行人此刻没有写权限、或规则改成了禁止,就不执行
	ctx := context.Background()
	steps, err := gateway.RollbackStatementsFor(ctx, conn, snap)
	if err != nil {
		return nil, err
	}
	tier, terr := s.tierCodeOf(conn)
	if terr != nil {
		return nil, ErrBadRequest
	}
	roles := s.Repo.EffectiveRoleIDs(actor)
	seen := map[string]bool{}
	for _, st := range steps {
		if seen[st.SQL] {
			continue
		}
		seen[st.SQL] = true
		if v := s.Engine.EvaluateConn(roles, conn, tier, st.SQL); v.Action == gateway.ActionDeny {
			return nil, apimsg.Errorf("回滚语句现在被禁止执行(%s),请联系管理员", v.Rule)
		}
	}
	claimed, cerr := s.Repo.ClaimApprovalExecution(ap.ID)
	if cerr != nil {
		return nil, cerr
	}
	if !claimed {
		return nil, apimsg.Errorf("该工单正在执行或已经执行过了")
	}
	ctx, done := s.execSession(ctx, conn)
	res, rerr := gateway.RunRollback(ctx, conn, snap, s.approvalExecTimeout())
	done()

	var m apimsg.M
	execStatus := model.ExecStatusSuccess
	result := gateway.ExecResult{Ms: res.Ms, Rows: res.Done}
	if rerr != nil {
		execStatus = model.ExecStatusFailed
		m = apimsg.Sprintf("回滚失败,没有任何行被改动:%s", rerr)
		result.Err = rerr
	} else {
		to := model.RollbackRolledBack
		if len(res.Skipped) > 0 {
			to = model.RollbackPartial
			shown := res.Skipped
			if len(shown) > 20 {
				shown = append(append([]string{}, shown[:20]...), "…")
			}
			m = apimsg.Sprintf("回滚完成 · 共 %d 行,回滚 %d 行,跳过 %d 行(回滚前已被改过或插回,未覆盖):%s", res.Total, res.Done, len(res.Skipped), strings.Join(shown, "; "))
		} else {
			m = apimsg.Sprintf("回滚完成 · 共 %d 行,全部回滚", res.Total)
		}
		if _, err := s.Repo.SetRollbackSnapshotStatus(row.ID, row.Status, to, nil); err != nil {
			slog.Error("rollback: mark snapshot failed", "snapshot", row.ID, "err", err)
		}
	}
	result.Output, result.OutputRef = m.S, m.Ref
	if err := s.Repo.SetApprovalExecResult(ap.ID, result.Output, result.OutputRef, res.Done, execStatus); err != nil {
		slog.Error("failed to record rollback execution result", "apNo", ap.ApNo, "err", err)
	}
	s.recordAuditFrom(model.AuditSourceApproval, actor, actor.Name, conn, ap.Command, ap.RiskLevel, execResultStatus(result), ap.ApNo, "exec")
	if actor.ID != ap.InitiatorID {
		title, typ := apimsg.T("你的工单已由他人执行"), model.NotifApprovalApproved
		if rerr != nil {
			title, typ = apimsg.T("你的工单由他人执行,但失败了"), model.NotifExecFailed
		}
		s.notify(ap.InitiatorID, typ, title,
			apimsg.Sprintf("%s 执行了你的工单 %s：%s", actor.Name, ap.ApNo, safeClip(ap.Command, 60)), ap.ApNo)
	}
	return &dto.ExecResp{Risk: ap.RiskLevel, Output: result.Output, Rows: res.Done, Ms: res.Ms}, nil
}
