package service

// 故障知识库(.scratch/ai-incident 三期,ADR 0047):闭环的诊断单归档为案例,DBA 修正根因、写结论;
// 新诊断取最多 3 条相似案例一起发给模型参考。
//
// 归档时机:人工"已处置"闭环、或止血后自动复检通过 —— 根因默认取 AI 的分类(没有就 UNKNOWN),等人修正。
// "忽略"闭环的不归档(多半是误报)。相似 = 同实例优先,其次同引擎,再按症状重合度排序;不用向量检索。

import (
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"aegisdb/internal/ai"
	"aegisdb/internal/apimsg"
	"aegisdb/internal/model"
	"aegisdb/internal/repository"
)

// ErrCaseNotClosed:只有闭环的诊断单能编辑知识库案例。
var ErrCaseNotClosed = errors.New("诊断单闭环后才能编辑知识库案例")

// autoArchive 闭环时把单子归档为案例(根因默认取 AI 分类)。调用方负责写回。
func autoArchive(in *model.Incident, now time.Time) {
	in.KBArchived = true
	in.KBRootCause = in.RootCause
	if in.KBRootCause == "" {
		in.KBRootCause = "UNKNOWN"
	}
	in.KBAt = &now
}

// UpdateCase 修正知识库案例:是否归档、人工根因、结论。
func (s *Services) UpdateCase(u *model.User, id int64, archived bool, rootCause, note string) (*IncidentView, error) {
	in, err := s.Repo.GetIncident(id)
	if err != nil {
		return nil, ErrNotFound
	}
	if in.Status != model.IncidentClosed {
		return nil, ErrCaseNotClosed
	}
	if !slices.Contains(AIRootCauses, rootCause) {
		return nil, apimsg.Errorf("根因分类不在可选范围内:%q", rootCause)
	}
	now := time.Now()
	in.KBArchived, in.KBRootCause, in.KBNote, in.KBBy, in.KBAt = archived, rootCause, clipRunes(strings.TrimSpace(note), 2000), u.Name, &now
	if err := s.saveIncident(in); err != nil {
		return nil, err
	}
	verb := map[bool]string{true: "归档", false: "取消归档"}[archived]
	s.incidentAudit(u, in, nil, fmt.Sprintf("case 知识库%s · 根因 %s(AI %s)", verb, rootCause, orDash(in.RootCause)))
	return s.incidentView(in, true), nil
}

// KBList 是知识库的一页。
type KBList struct {
	Items []*IncidentView `json:"items"`
	Total int64           `json:"total"`
}

// ListKB 检索归档的案例。
func (s *Services) ListKB(f repository.KBFilter, page, size int) (*KBList, error) {
	page = max(page, 1)
	if size < 1 || size > 100 {
		size = 20
	}
	rows, total, err := s.Repo.ListKB(f, (page-1)*size, size)
	if err != nil {
		return nil, err
	}
	out := &KBList{Items: make([]*IncidentView, 0, len(rows)), Total: total}
	for i := range rows {
		out.Items = append(out.Items, s.incidentView(&rows[i], false))
	}
	return out, nil
}

// similarCasesText 给模型的历史案例摘要:最多 3 条,同实例优先,再按症状重合度;结论抹字面量。
func (s *Services) similarCasesText(in *model.Incident, findings []model.InspectionFinding) string {
	rows, err := s.Repo.SimilarCases(in.ConnectionID, in.Engine, in.ID, 3)
	if err != nil || len(rows) == 0 {
		return ""
	}
	cur := map[string]bool{}
	for _, sym := range strings.Split(incidentSymptoms(findings), ",") {
		if sym != "" {
			cur[sym] = true
		}
	}
	score := func(c *model.Incident) int {
		n := 0
		if c.ConnectionID == in.ConnectionID {
			n += 10
		}
		for _, sym := range strings.Split(c.Symptoms, ",") {
			if cur[sym] {
				n += 2
			}
		}
		return n
	}
	slices.SortStableFunc(rows, func(a, b model.Incident) int { return score(&b) - score(&a) })
	var b strings.Builder
	for i := range rows {
		if i >= 3 {
			break
		}
		c := &rows[i]
		where := "同引擎的其他实例"
		if c.ConnectionID == in.ConnectionID {
			where = "本实例"
		}
		note := firstNonEmpty(c.KBNote, c.CloseNote)
		fmt.Fprintf(&b, "- 案例 %s(%s):症状 %s;人工根因 %s(AI 当时判 %s);结论:%s\n", IncidentNo(c.ID), where,
			orDash(c.Symptoms), c.KBRootCause, orDash(c.RootCause), clipRunes(ai.Sanitize(c.Engine, note), 300))
	}
	return b.String()
}
