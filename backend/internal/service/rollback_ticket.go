package service

import (
	"context"
	"fmt"
	"log/slog"
	"strings"
	"time"

	"aegisdb/internal/apimsg"
	"aegisdb/internal/dto"
	"aegisdb/internal/gateway"
	"aegisdb/internal/model"
	"aegisdb/internal/repository"
	"aegisdb/internal/rollback"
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
	// 待确认:改动是否生效不确定。INSERT 的回滚按整行删除,改动其实没生效时会删掉别人后来插入的相同行(#440)
	if r.Status == model.RollbackPending && r.Verb == "INSERT" {
		return apimsg.Errorf("这份 INSERT 快照的改动是否生效不确定(待确认),回滚可能删掉别人后来插入的相同行,不能发起")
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
	if !s.canSeeRollbackSource(actor, row.SourceKind, row.SourceID) {
		return nil, ErrForbidden
	}
	if err := rollbackable(row); err != nil {
		return nil, err
	}
	if ap, open := s.rollbackTicketOpen(row); open {
		return nil, apimsg.Errorf("这份快照已有回滚单 %s", ap.ApNo)
	}
	cmd := fmt.Sprintf("ROLLBACK 快照 #%d · %s %s · %d 行 · 来自 %s 第 %d 条", row.ID, row.Verb, strings.Trim(row.SchemaName+"."+row.Tbl, "."), row.RowCount, s.rollbackSourceNo(row), row.StmtPos)
	return s.requestRollbackFor(actor, []model.RollbackSnapshot{*row}, reason, cmd)
}

// RequestRollbackBySource 整单回滚(#389):一张回滚单覆盖这张单据上所有还能回滚的快照,执行时按执行的倒序回滚。
// 已回滚、已过期、已作废,或已挂在进行中的回滚单上的快照不纳入。
func (s *Services) RequestRollbackBySource(actor *model.User, kind string, sourceID int64, reason string) (*model.Approval, error) {
	if kind != model.RollbackFromApproval && kind != model.RollbackFromRelease && kind != model.RollbackFromTerminal || sourceID <= 0 {
		return nil, ErrBadRequest
	}
	if !s.canSeeRollbackSource(actor, kind, sourceID) {
		return nil, ErrForbidden
	}
	all, err := s.Repo.RollbackSnapshotsOf(kind, sourceID)
	if err != nil {
		return nil, err
	}
	var rows []model.RollbackSnapshot
	total := 0
	for i := range all {
		if rollbackable(&all[i]) != nil {
			continue
		}
		if _, open := s.rollbackTicketOpen(&all[i]); open {
			continue
		}
		rows = append(rows, all[i])
		total += all[i].RowCount
	}
	if len(rows) == 0 {
		return nil, apimsg.Errorf("这张单上没有还能回滚的快照")
	}
	for _, r := range rows[1:] {
		if r.ConnectionID != rows[0].ConnectionID {
			return nil, apimsg.Errorf("这张单的快照不在同一台实例上,请逐份回滚")
		}
	}
	cmd := fmt.Sprintf("ROLLBACK 整单 · 来自 %s · %d 份快照 · %d 行", s.rollbackSourceNo(&rows[0]), len(rows), total)
	return s.requestRollbackFor(actor, rows, reason, cmd)
}

// requestRollbackFor 建回滚单并把快照挂上去(快照的 rollback_id 指向它)。
func (s *Services) requestRollbackFor(actor *model.User, rows []model.RollbackSnapshot, reason, cmd string) (*model.Approval, error) {
	conn, _ := s.Repo.GetConnection(rows[0].ConnectionID)
	if conn == nil {
		return nil, apimsg.Errorf("快照所在的实例已不存在")
	}
	if !s.canAccessConn(actor, conn) {
		return nil, ErrForbidden
	}
	if strings.TrimSpace(reason) == "" {
		return nil, apimsg.Errorf("请填写回滚原因")
	}
	database := ""
	for i := range rows {
		snap, err := s.LoadRollbackSnapshot(&rows[i]) // 文件在不在、校验过不过,发起时就说
		if err != nil {
			return nil, err
		}
		if i == 0 {
			database = snap.Database
		} else if snap.Database != database {
			return nil, apimsg.Errorf("这张单的快照不在同一个库里,请逐份回滚")
		}
		// 按发起人复判生成的回滚语句(与执行时同一口径):自己不能写的,也不能借回滚单送去审批(#409)
		if err := s.rollbackStatementsAllowed(actor, conn, snap); err != nil {
			return nil, err
		}
	}
	// 连到快照执行时所在的库(PG 换库就是换数据库);回滚语句本身带完整限定名
	applyTargetDatabase(conn, database)
	v := gateway.Verdict{Action: gateway.ActionApprove, Risk: model.RiskHigh, Rule: "回滚单"}
	last := rows[len(rows)-1].ID
	ap, _, err := s.createApprovalWith(actor, conn, cmd, v, reason, func(a *model.Approval) { a.RollbackSnapshotID = last })
	if err != nil {
		return nil, err
	}
	// 挂快照:按读到的 rollback_id 做 CAS,并发发起时只有一张挂得上;挂不全就撤掉这张单、放开已挂上的(#409)
	var linked []model.RollbackSnapshot
	for _, r := range rows {
		ok, err := s.Repo.LinkRollbackTicket(r.ID, r.RollbackID, ap.ID)
		if err == nil && ok {
			linked = append(linked, r)
			continue
		}
		for _, l := range linked {
			_, _ = s.Repo.LinkRollbackTicket(l.ID, ap.ID, l.RollbackID)
		}
		_, _ = s.Repo.CancelPendingApprovalAtomic(ap.ID, repository.ApprovalOutcome{StepStatus: model.StatusCancelled, At: time.Now()})
		if err != nil {
			return nil, err
		}
		return nil, apimsg.Errorf("快照 #%d 刚被另一张回滚单挂上,请刷新后再试", r.ID)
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
	if r.SourceKind == model.RollbackFromTerminal {
		return fmt.Sprintf("终端执行(审计 #%d)", r.SourceID)
	}
	return fmt.Sprintf("%s #%d", r.SourceKind, r.SourceID)
}

// rollbackStatementsAllowed 按 actor 复判一份快照生成的回滚语句,任一条被禁止就返回错误。
func (s *Services) rollbackStatementsAllowed(actor *model.User, conn *model.Connection, snap *rollback.Snapshot) error {
	tier, err := s.tierCodeOf(conn)
	if err != nil {
		return ErrBadRequest
	}
	steps, err := gateway.RollbackStatementsFor(context.Background(), conn, snap)
	if err != nil {
		return err
	}
	roles := s.Repo.EffectiveRoleIDs(actor)
	seen := map[string]bool{}
	for _, st := range steps {
		if seen[st.SQL] {
			continue
		}
		seen[st.SQL] = true
		if v := s.Engine.EvaluateConn(roles, conn, tier, st.SQL); v.Action == gateway.ActionDeny {
			return apimsg.Errorf("回滚语句现在被禁止执行(%s),请联系管理员", v.Rule)
		}
	}
	return nil
}

// executeApprovedRollback 执行一张已批准的回滚单(ExecuteApproved 的分支;访问、维护态、MFA 已查过)。
// 挂在这张单上的快照(整单回滚时有多份)按执行的倒序,在一个事务里回滚。
func (s *Services) executeApprovedRollback(actor *model.User, ap *model.Approval, conn *model.Connection) (*dto.ExecResp, error) {
	rows, err := s.Repo.RollbackSnapshotsOfTicket(ap.ID)
	if err != nil {
		return nil, err
	}
	if len(rows) == 0 {
		return nil, apimsg.Errorf("这张回滚单的快照不存在")
	}
	// 倒序:后执行的先回滚
	for i, j := 0, len(rows)-1; i < j; i, j = i+1, j-1 {
		rows[i], rows[j] = rows[j], rows[i]
	}
	ctx := context.Background()
	snaps := make([]*rollback.Snapshot, len(rows))
	for i := range rows {
		r := &rows[i]
		if r.ConnectionID != conn.ID {
			return nil, apimsg.Errorf("回滚单的实例与快照的实例不一致")
		}
		if err := rollbackable(r); err != nil {
			return nil, err
		}
		snap, err := s.LoadRollbackSnapshot(r)
		if err != nil {
			return nil, err
		}
		snaps[i] = snap
		// 生成的语句逐条按执行人复判:回滚也是一次写,执行人此刻没有写权限、或规则改成了禁止,就不执行
		if err := s.rollbackStatementsAllowed(actor, conn, snap); err != nil {
			return nil, err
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
	var rules []gateway.SensitiveRule
	if s.tierMasks(conn) {
		rules = s.SensitiveRulesForGateway()
	}
	results, rerr := gateway.RunRollbackMany(ctx, conn, snaps, s.approvalExecTimeout(), rules...)
	done()

	var m apimsg.M
	execStatus := model.ExecStatusSuccess
	total, doneRows, ms := 0, 0, 0
	var skipped []string
	for _, r := range results {
		total += r.Total
		doneRows += r.Done
		skipped = append(skipped, r.Skipped...)
		ms = r.Ms
	}
	result := gateway.ExecResult{Ms: ms, Rows: doneRows}
	if rerr != nil {
		execStatus = model.ExecStatusFailed
		m = apimsg.Sprintf("回滚失败,没有任何行被改动:%s", rerr)
		result.Err = rerr
	} else {
		for i := range rows {
			to := model.RollbackRolledBack
			if len(results[i].Skipped) > 0 {
				to = model.RollbackPartial
			}
			if _, err := s.Repo.SetRollbackSnapshotStatus(rows[i].ID, rows[i].Status, to, nil); err != nil {
				slog.Error("rollback: mark snapshot failed", "snapshot", rows[i].ID, "err", err)
			}
		}
		if len(skipped) > 0 {
			shown := skipped
			if len(shown) > 20 {
				shown = append(append([]string{}, shown[:20]...), "…")
			}
			m = apimsg.Sprintf("回滚完成 · 共 %d 行,回滚 %d 行,跳过 %d 行(回滚前已被改过或插回,未覆盖):%s", total, doneRows, len(skipped), strings.Join(shown, "; "))
		} else {
			m = apimsg.Sprintf("回滚完成 · 共 %d 行,全部回滚", total)
		}
		if len(rows) > 1 {
			m = apimsg.Sprintf("%s · 按执行的倒序回滚了 %d 份快照", m, len(rows))
		}
	}
	result.Output, result.OutputRef = m.S, m.Ref
	if err := s.Repo.SetApprovalExecResult(ap.ID, result.Output, result.OutputRef, doneRows, execStatus); err != nil {
		slog.Error("failed to record rollback execution result", "apNo", ap.ApNo, "err", err)
	}
	s.recordAuditExec(model.AuditSourceApproval, actor, actor.Name, conn, ap.Command, ap.RiskLevel, execResultStatus(result), ap.ApNo, "exec", int64(result.Ms))
	if actor.ID != ap.InitiatorID {
		title, typ := apimsg.T("你的工单已由他人执行"), model.NotifApprovalApproved
		if rerr != nil {
			title, typ = apimsg.T("你的工单由他人执行,但失败了"), model.NotifExecFailed
		}
		s.notify(ap.InitiatorID, typ, title,
			apimsg.Sprintf("%s 执行了你的工单 %s：%s", actor.Name, ap.ApNo, safeClip(ap.Command, 60)), ap.ApNo)
	}
	return &dto.ExecResp{Risk: ap.RiskLevel, Output: result.Output, Rows: doneRows, Ms: ms}, nil
}
