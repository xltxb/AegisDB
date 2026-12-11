package service

import (
	"fmt"
	"strings"

	"aegisdb/internal/apimsg"
	"aegisdb/internal/gateway"
	"aegisdb/internal/model"
)

// 回滚快照的查看与预览(#379)。看得到快照的人 = 看得到它来自的那张单据、且能访问那台实例的人(#409);
// 预览按实例所在分层的脱敏开关与脱敏规则打码,每次预览记审计。

// RollbackStepView 是预览里的一行。
type RollbackStepView struct {
	Row     int    `json:"row"`
	Kind    string `json:"kind"`
	Preview string `json:"preview"`
}

// RollbackPreview 是一份快照的回滚预览。
type RollbackPreview struct {
	Snapshot  model.RollbackSnapshot `json:"snapshot"`
	Steps     []RollbackStepView     `json:"steps"`
	Total     int                    `json:"total"`     // 要回滚的行数(UPDATE 里值没变的行不算)
	Truncated bool                   `json:"truncated"` // 预览只列前 rollbackPreviewMax 行
}

const rollbackPreviewMax = 200

// canSeeRollbackSource:快照的可见口径比照它来自的单据(#409)。快照里有那次改动的前像,看得到实例不等于
// 看得到别人的改动:审批单比照工单(发起人、审批链上的人)、发布单比照发布单详情、终端执行比照审计
// (本人)。能看全部活动的角色(管理、审计)都看得到。
func (s *Services) canSeeRollbackSource(u *model.User, kind string, id int64) bool {
	if u == nil || id <= 0 {
		return false
	}
	switch kind {
	case model.RollbackFromApproval:
		ap, err := s.Repo.GetApproval(id)
		if err != nil || ap == nil {
			return false
		}
		return ap.InitiatorID == u.ID || s.isChainMember(ap.ID, u) || s.canSeeAllActivity(u)
	case model.RollbackFromRelease:
		rel, err := s.Repo.GetReleaseWithoutSQL(id)
		if err != nil || rel == nil {
			return false
		}
		return rel.CreatorID == u.ID || s.canSeeAllReleases(u) || s.staffsConfirmGate(u, rel)
	case model.RollbackFromTerminal:
		a, err := s.Repo.GetAuditLog(id)
		if err != nil || a == nil {
			return false
		}
		return a.ActorID == u.ID || s.canSeeAllActivity(u)
	}
	return false
}

// RollbackSnapshotsOf 列一张单据上的快照;actor 要看得到那张单据,且能访问快照所在的实例。
func (s *Services) RollbackSnapshotsOf(actor *model.User, kind string, sourceID int64) ([]model.RollbackSnapshot, error) {
	if kind != model.RollbackFromApproval && kind != model.RollbackFromRelease && kind != model.RollbackFromTerminal {
		return nil, ErrBadRequest
	}
	if !s.canSeeRollbackSource(actor, kind, sourceID) {
		return []model.RollbackSnapshot{}, nil
	}
	rows, err := s.Repo.RollbackSnapshotsOf(kind, sourceID)
	if err != nil {
		return nil, err
	}
	out := make([]model.RollbackSnapshot, 0, len(rows))
	var first *model.Connection
	for _, r := range rows {
		if conn, _ := s.Repo.GetConnection(r.ConnectionID); conn != nil && s.canAccessConn(actor, conn) {
			out = append(out, r)
			if first == nil {
				first = conn
			}
		}
	}
	// 列快照也记一条审计(#450):快照里有那次改动的前像,谁看过清单要查得到
	if first != nil {
		s.recordAudit(actor, first, fmt.Sprintf("ROLLBACK-LIST %s #%d · %d 份快照", kind, sourceID, len(out)), model.RiskLow, model.ResultExecuted, "", "")
	}
	return out, nil
}

// PreviewRollback 生成一份快照的回滚语句预览(按规则打码)。
func (s *Services) PreviewRollback(actor *model.User, id int64) (*RollbackPreview, error) {
	row, err := s.Repo.GetRollbackSnapshot(id)
	if err != nil {
		return nil, ErrNotFound
	}
	conn, _ := s.Repo.GetConnection(row.ConnectionID)
	if conn == nil {
		return nil, apimsg.Errorf("快照所在的实例已不存在")
	}
	if !s.canAccessConn(actor, conn) || !s.canSeeRollbackSource(actor, row.SourceKind, row.SourceID) {
		return nil, ErrForbidden
	}
	// 预览会看到前像数据:按查看人与分层对这张表的读判定一次,不是放行就不给看(#450)。否则把某分层的读改成
	// 需审批 / 禁止之后,预览成了绕开它的读通道。
	if err := s.rollbackPreviewReadAllowed(actor, conn, row); err != nil {
		return nil, err
	}
	snap, err := s.LoadRollbackSnapshot(row)
	if err != nil {
		return nil, err
	}
	var rules []gateway.SensitiveRule
	if s.tierMasks(conn) {
		rules = s.SensitiveRulesForGateway()
	}
	steps, err := gateway.RollbackSteps(snap, gateway.RollbackStepOptions{Rules: rules})
	if err != nil {
		return nil, err
	}
	out := &RollbackPreview{Snapshot: *row, Total: len(steps)}
	for i, st := range steps {
		if i >= rollbackPreviewMax {
			out.Truncated = true
			break
		}
		out.Steps = append(out.Steps, RollbackStepView{Row: st.Row, Kind: st.Kind, Preview: st.Preview})
	}
	s.recordAudit(actor, conn, "ROLLBACK-PREVIEW #"+model.Itoa(int(row.ID))+" "+strings.TrimSpace(row.SchemaName+"."+row.Tbl), model.RiskLow, model.ResultExecuted, "", "")
	return out, nil
}

// rollbackPreviewReadAllowed:按 actor 与实例所在分层,对快照那张表的读判定一次。
func (s *Services) rollbackPreviewReadAllowed(actor *model.User, conn *model.Connection, row *model.RollbackSnapshot) error {
	tier, err := s.tierCodeOf(conn)
	if err != nil {
		return ErrBadRequest
	}
	table := row.Tbl
	if row.SchemaName != "" {
		table = row.SchemaName + "." + table
	}
	if v := s.Engine.EvaluateConn(s.Repo.EffectiveRoleIDs(actor), conn, tier, "SELECT * FROM "+table); v.Action != gateway.ActionAllow {
		return apimsg.Errorf("按你的权限与分层规则,读表 %s 要审批或被禁止(%s),不能预览回滚语句", table, v.Rule)
	}
	return nil
}
