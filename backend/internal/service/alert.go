package service

// 告警接入与收敛(.scratch/ai-incident/PRD-phase3.md,ADR 0047)。
//
// 已与用户确认:
//   - 来源:Alertmanager webhook 原生格式 + 通用 JSON;都走开放接口,scope alert:write;
//   - 实例匹配:标签里的网关实例名优先,再按 host:port,再按 host 唯一匹配;都不上的照样入库、标"未关联实例";
//   - critical 自动发起只读诊断;warning / info 只入列表;同一实例 10 分钟内的告警收敛进同一张未闭环的诊断单;
//   - 止血仍要人确认(二期规则不变)。

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"sort"
	"strconv"
	"strings"
	"time"

	"aegisdb/internal/apimsg"
	"aegisdb/internal/model"
	"aegisdb/internal/repository"
)

// 设置与常量。
const (
	SettingAlertAutoDiagnose = "alert.autoDiagnose" // critical 告警自动诊断,默认开
	alertConvergeWindow      = 10 * time.Minute
	alertMaxBatch            = 200
)

// AlertIn 是一条归一化之前的告警(两种来源都先转成它)。
type AlertIn struct {
	Fingerprint string            `json:"fingerprint"`
	Name        string            `json:"name"`
	Severity    string            `json:"severity"`
	Status      string            `json:"status"`
	Instance    string            `json:"instance"` // 网关实例名(通用格式)
	Host        string            `json:"host"`
	Port        int               `json:"port"`
	Summary     string            `json:"summary"`
	Description string            `json:"description"`
	Labels      map[string]string `json:"labels"`
	StartsAt    *time.Time        `json:"startsAt"`
	EndsAt      *time.Time        `json:"endsAt"`
}

// AlertIngestResult 是一次推送的处理结果。
type AlertIngestResult struct {
	Received  int     `json:"received"`
	Matched   int     `json:"matched"`
	Diagnosed int     `json:"diagnosed"` // 新建的诊断单
	Converged int     `json:"converged"` // 收敛进已有诊断单的
	Incidents []int64 `json:"incidents"`
}

// ErrAlertInvalid:推送的内容不合法。
var ErrAlertInvalid = errors.New("告警内容不合法")

func normSeverity(v string) string {
	switch strings.ToLower(strings.TrimSpace(v)) {
	case "critical", "crit", "page", "p0", "p1", "high", "fatal", "emergency", "error", "disaster":
		return "critical"
	case "warning", "warn", "p2", "medium", "average", "major", "minor":
		return "warning"
	}
	return "info"
}

func normStatus(v string, ends *time.Time) string {
	if strings.EqualFold(strings.TrimSpace(v), model.AlertResolved) || strings.EqualFold(v, "ok") || strings.EqualFold(v, "recovered") {
		return model.AlertResolved
	}
	return model.AlertFiring
}

func alertNote(a *model.Alert) string {
	n := fmt.Sprintf("告警 %s(%s)", a.Name, a.Severity)
	if a.Summary != "" {
		n += ":" + clipRunes(a.Summary, 120)
	}
	return n
}

// alertMatcher 按确认的顺序把告警对到网关实例。一批推送只读一次连接列表。
type alertMatcher struct {
	byName   map[string]*model.Connection
	byHostPt map[string][]*model.Connection
	byHost   map[string][]*model.Connection
}

func (s *Services) newAlertMatcher() (*alertMatcher, error) {
	conns, err := s.Repo.ListConnections()
	if err != nil {
		return nil, err
	}
	m := &alertMatcher{byName: map[string]*model.Connection{}, byHostPt: map[string][]*model.Connection{}, byHost: map[string][]*model.Connection{}}
	for i := range conns {
		c := &conns[i]
		m.byName[strings.ToLower(c.Name)] = c
		h := strings.ToLower(strings.TrimSpace(c.Host))
		if h == "" {
			continue
		}
		m.byHostPt[net.JoinHostPort(h, strconv.Itoa(c.Port))] = append(m.byHostPt[net.JoinHostPort(h, strconv.Itoa(c.Port))], c)
		m.byHost[h] = append(m.byHost[h], c)
	}
	return m, nil
}

func (m *alertMatcher) match(in *AlertIn) (*model.Connection, string, string) {
	l := in.Labels
	// 1. 网关实例名
	for _, v := range []string{in.Instance, l["aegisdb_instance"], l["instance_name"], l["db_instance"], l["instance"]} {
		if c := m.byName[strings.ToLower(strings.TrimSpace(v))]; c != nil && v != "" {
			return c, "name", v
		}
	}
	// 2. host:port
	var hosts []string
	hint := ""
	add := func(h string, p string) {
		h = strings.ToLower(strings.TrimSpace(h))
		if h == "" {
			return
		}
		if hint == "" {
			hint = h
			if p != "" {
				hint = net.JoinHostPort(h, p)
			}
		}
		if p != "" {
			if cs := m.byHostPt[net.JoinHostPort(h, p)]; len(cs) == 1 {
				hosts = append([]string{"!" + net.JoinHostPort(h, p)}, hosts...)
			}
		}
		hosts = append(hosts, h)
	}
	if in.Host != "" {
		add(in.Host, map[bool]string{true: strconv.Itoa(in.Port), false: ""}[in.Port > 0])
	}
	for _, k := range []string{"instance", "address", "server", "host"} {
		v := l[k]
		if v == "" {
			continue
		}
		if h, p, err := net.SplitHostPort(v); err == nil {
			add(h, p)
		} else {
			add(v, l["port"])
		}
	}
	for _, h := range hosts {
		if strings.HasPrefix(h, "!") {
			return m.byHostPt[h[1:]][0], "hostport", hint
		}
	}
	// 3. host 唯一(监控常拿 exporter 的地址当 instance,端口与库端口不同)
	for _, h := range hosts {
		if cs := m.byHost[h]; len(cs) == 1 {
			return cs[0], "host", hint
		}
	}
	if hint == "" {
		hint = clipRunes(firstNonEmpty(in.Instance, l["instance"]), 255)
	}
	return nil, "", hint
}

func firstNonEmpty(vs ...string) string {
	for _, v := range vs {
		if strings.TrimSpace(v) != "" {
			return v
		}
	}
	return ""
}

func alertFingerprint(source string, in *AlertIn) string {
	if fp := strings.TrimSpace(in.Fingerprint); fp != "" && len(fp) <= 64 {
		return fp
	}
	keys := make([]string, 0, len(in.Labels))
	for k := range in.Labels {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	var b strings.Builder
	b.WriteString(source + "|" + in.Name + "|" + in.Instance + "|" + in.Host + "|" + strconv.Itoa(in.Port))
	for _, k := range keys {
		b.WriteString("|" + k + "=" + in.Labels[k])
	}
	sum := sha256.Sum256([]byte(b.String()))
	return hex.EncodeToString(sum[:16])
}

// IngestAlerts 接收一批告警:归一、匹配实例、入库(同指纹累计),critical 的自动诊断或收敛。
// actor 是推送凭据绑定的服务账号:自动建的诊断单以它为发起人。
func (s *Services) IngestAlerts(client *model.APIClient, actor *model.User, source string, items []AlertIn) (*AlertIngestResult, error) {
	if len(items) == 0 || len(items) > alertMaxBatch {
		return nil, apimsg.Errorf("%w:一次 1–%d 条,实际 %d", ErrAlertInvalid, alertMaxBatch, len(items))
	}
	m, err := s.newAlertMatcher()
	if err != nil {
		return nil, err
	}
	res := &AlertIngestResult{Received: len(items), Incidents: []int64{}}
	auto := s.settingBool(SettingAlertAutoDiagnose, true)
	now := time.Now()
	for i := range items {
		in := &items[i]
		if in.Labels == nil {
			in.Labels = map[string]string{}
		}
		in.Name = clipRunes(strings.TrimSpace(firstNonEmpty(in.Name, in.Labels["alertname"])), 128)
		if in.Name == "" {
			return nil, apimsg.Errorf("%w:第 %d 条没有告警名", ErrAlertInvalid, i+1)
		}
		sev := normSeverity(firstNonEmpty(in.Severity, in.Labels["severity"], in.Labels["level"], in.Labels["priority"]))
		status := normStatus(in.Status, in.EndsAt)
		conn, by, hint := m.match(in)
		fp := alertFingerprint(source, in)
		a, err := s.Repo.AlertBySourceFP(source, fp)
		if err != nil {
			return nil, err
		}
		if a == nil {
			a = &model.Alert{Source: source, Fingerprint: fp, Count: 0}
		}
		wasFiring := a.ID != 0 && a.Status == model.AlertFiring
		lj, _ := json.Marshal(in.Labels)
		a.Name, a.Severity, a.Status, a.Count = in.Name, sev, status, a.Count+1
		a.Summary, a.Description, a.Labels = clipRunes(in.Summary, 2000), clipRunes(in.Description, 4000), clipRunes(string(lj), 8000)
		a.InstanceHint, a.MatchedBy, a.APIClientID = clipRunes(hint, 255), by, clientID(client)
		a.ConnectionID, a.InstanceName = 0, ""
		if conn != nil {
			a.ConnectionID, a.InstanceName = conn.ID, conn.Name
			res.Matched++
		}
		if in.StartsAt != nil {
			a.StartsAt = in.StartsAt
		} else if a.StartsAt == nil {
			a.StartsAt = &now
		}
		if status == model.AlertResolved {
			e := now
			if in.EndsAt != nil && !in.EndsAt.IsZero() {
				e = *in.EndsAt
			}
			a.EndsAt = &e
		} else {
			a.EndsAt = nil
		}
		if err := s.Repo.SaveAlert(a); err != nil {
			return nil, err
		}
		s.emitAlert(a)
		// 自动诊断:critical、firing、匹配到实例、未静默;重复推送且还挂在未闭环的单子上就不再动
		if !auto || status != model.AlertFiring || sev != "critical" || conn == nil || silenced(a, now) {
			continue
		}
		if wasFiring && a.IncidentID != 0 {
			if cur, err := s.Repo.GetIncident(a.IncidentID); err == nil && cur.Status != model.IncidentClosed {
				continue
			}
		}
		inc, merged, err := s.routeAlert(actor, conn, a)
		if err != nil {
			continue // 引擎不支持、没凭据:告警照样在列表里,人可以看
		}
		if merged {
			res.Converged++
		} else {
			res.Diagnosed++
		}
		res.Incidents = append(res.Incidents, inc.ID)
	}
	s.recordAuditBy(actor, apiOperator(client), nil, fmt.Sprintf("alert.ingest 接收告警 %d 条(%s)· 关联实例 %d · 自动诊断 %d · 收敛 %d",
		res.Received, source, res.Matched, res.Diagnosed, res.Converged), model.RiskLow, model.ResultExecuted, "", "")
	return res, nil
}

func clientID(c *model.APIClient) int64 {
	if c == nil {
		return 0
	}
	return c.ID
}

func silenced(a *model.Alert, now time.Time) bool {
	return a.SilencedUntil != nil && a.SilencedUntil.After(now)
}

// routeAlert:同一实例 10 分钟内有未闭环的诊断单就收敛进去,否则新建一张(trigger = alert)。
func (s *Services) routeAlert(actor *model.User, conn *model.Connection, a *model.Alert) (*model.Incident, bool, error) {
	open, err := s.Repo.OpenIncidentForConn(conn.ID, time.Now().Add(-alertConvergeWindow))
	if err != nil {
		return nil, false, err
	}
	if open != nil {
		open.AlertCount++
		appendStep(open, IncidentStep{Step: "alert", At: time.Now(), OK: true, Note: alertNote(a)})
		if err := s.saveIncident(open); err != nil {
			return nil, false, err
		}
		a.IncidentID = open.ID
		_ = s.Repo.SaveAlert(a)
		s.incidentAudit(actor, open, conn, "alert 告警收敛 · "+alertNote(a))
		return open, true, nil
	}
	inc, err := s.startIncident(actor, conn, "告警:"+a.Name+firstNonEmpty(" · "+a.Summary, ""), "alert", a)
	if err != nil {
		return nil, false, err
	}
	a.IncidentID = inc.ID
	_ = s.Repo.SaveAlert(a)
	return inc, false, nil
}

// DiagnoseAlert 人从告警栏点"诊断":任何级别都可以,同样先看能不能收敛。
func (s *Services) DiagnoseAlert(u *model.User, id int64) (int64, error) {
	a, err := s.Repo.GetAlert(id)
	if err != nil {
		return 0, ErrNotFound
	}
	if a.ConnectionID == 0 {
		return 0, ErrAlertUnmatched
	}
	conn, err := s.Repo.GetConnection(a.ConnectionID)
	if err != nil {
		return 0, ErrNotFound
	}
	inc, _, err := s.routeAlert(u, conn, a)
	if err != nil {
		return 0, err
	}
	return inc.ID, nil
}

// ErrAlertUnmatched:告警没有关联到网关实例,无从诊断。
var ErrAlertUnmatched = errors.New("告警没有关联到网关实例,无法诊断")

// SilenceAlert 静默 minutes 分钟(0 = 取消静默):不自动诊断、不计入顶栏徽标。
func (s *Services) SilenceAlert(u *model.User, id int64, minutes int) (*model.Alert, error) {
	a, err := s.Repo.GetAlert(id)
	if err != nil {
		return nil, ErrNotFound
	}
	minutes = min(max(minutes, 0), 7*24*60)
	if minutes == 0 {
		a.SilencedUntil = nil
	} else {
		t := time.Now().Add(time.Duration(minutes) * time.Minute)
		a.SilencedUntil = &t
	}
	if err := s.Repo.SaveAlert(a); err != nil {
		return nil, err
	}
	var conn *model.Connection
	if a.ConnectionID > 0 {
		conn, _ = s.Repo.GetConnection(a.ConnectionID)
	}
	s.recordAudit(u, conn, fmt.Sprintf("alert.silence 静默告警 #%d %s · %d 分钟", a.ID, a.Name, minutes), model.RiskLow, model.ResultExecuted, "", "")
	s.emitAlert(a)
	return a, nil
}

// AlertList 是告警栏的一页。
type AlertList struct {
	Items  []model.Alert    `json:"items"`
	Total  int64            `json:"total"`
	Counts map[string]int64 `json:"counts"`
}

// ListAlerts 列告警。
func (s *Services) ListAlerts(f repository.AlertFilter, page, size int) (*AlertList, error) {
	page = max(page, 1)
	if size < 1 || size > 100 {
		size = 30
	}
	items, total, err := s.Repo.ListAlerts(f, (page-1)*size, size)
	if err != nil {
		return nil, err
	}
	counts, err := s.Repo.AlertStatusCounts(f.Envs)
	if err != nil {
		return nil, err
	}
	if items == nil {
		items = []model.Alert{}
	}
	return &AlertList{Items: items, Total: total, Counts: counts}, nil
}

// AlertSummary 是顶栏徽标与诊断页页头的统计。
type AlertSummary struct {
	Critical int64 `json:"critical"`
	Warning  int64 `json:"warning"`
	Info     int64 `json:"info"`
	// Pending:待处置的诊断单数
	Pending int64 `json:"pending"`
	// Adoption:AI 诊断采纳率(已归档、AI 给过分类的案例里人工根因与 AI 一致的比例,百分数);没有案例时为 nil
	Adoption *int  `json:"adoption,omitempty"`
	Cases    int64 `json:"cases"`
}

// AlertsSummary 读统计。
func (s *Services) AlertsSummary() (*AlertSummary, error) {
	c, err := s.Repo.ActiveAlertCounts(time.Now())
	if err != nil {
		return nil, err
	}
	out := &AlertSummary{Critical: c["critical"], Warning: c["warning"], Info: c["info"]}
	if ic, err := s.Repo.CountIncidentsByStatus(nil); err == nil {
		out.Pending = ic[model.IncidentPending]
	}
	total, agreed, err := s.Repo.KBAdoption()
	if err == nil && total > 0 {
		p := int((agreed*100 + total/2) / total)
		out.Adoption, out.Cases = &p, total
	}
	return out, nil
}

// IncidentAlerts 列收敛进这张诊断单的告警。
func (s *Services) IncidentAlerts(id int64) ([]model.Alert, error) {
	items, _, err := s.Repo.ListAlerts(repository.AlertFilter{Incident: id}, 0, 100)
	if items == nil {
		items = []model.Alert{}
	}
	return items, err
}

// ---- 两种推送格式 ----

// AlertmanagerPayload 是 Alertmanager webhook(version 4)的请求体。
type AlertmanagerPayload struct {
	Version           string            `json:"version"`
	Status            string            `json:"status"`
	CommonLabels      map[string]string `json:"commonLabels"`
	CommonAnnotations map[string]string `json:"commonAnnotations"`
	Alerts            []struct {
		Status      string            `json:"status"`
		Labels      map[string]string `json:"labels"`
		Annotations map[string]string `json:"annotations"`
		StartsAt    time.Time         `json:"startsAt"`
		EndsAt      time.Time         `json:"endsAt"`
		Fingerprint string            `json:"fingerprint"`
	} `json:"alerts"`
}

// FromAlertmanager 转成归一的告警。
func FromAlertmanager(p *AlertmanagerPayload) []AlertIn {
	out := make([]AlertIn, 0, len(p.Alerts))
	for _, a := range p.Alerts {
		labels := map[string]string{}
		for k, v := range p.CommonLabels {
			labels[k] = v
		}
		for k, v := range a.Labels {
			labels[k] = v
		}
		ann := map[string]string{}
		for k, v := range p.CommonAnnotations {
			ann[k] = v
		}
		for k, v := range a.Annotations {
			ann[k] = v
		}
		in := AlertIn{Fingerprint: a.Fingerprint, Name: labels["alertname"], Status: firstNonEmpty(a.Status, p.Status),
			Summary: firstNonEmpty(ann["summary"], ann["message"]), Description: ann["description"], Labels: labels}
		if !a.StartsAt.IsZero() {
			t := a.StartsAt
			in.StartsAt = &t
		}
		if !a.EndsAt.IsZero() && a.EndsAt.Year() > 1 {
			t := a.EndsAt
			in.EndsAt = &t
		}
		out = append(out, in)
	}
	return out
}

// GenericAlertPayload 是通用格式:单条或 {alerts:[...]}。
type GenericAlertPayload struct {
	AlertIn
	Alerts []AlertIn `json:"alerts"`
}

// Items 取出全部告警。
func (p *GenericAlertPayload) Items() []AlertIn {
	if len(p.Alerts) > 0 {
		return p.Alerts
	}
	if p.Name != "" || len(p.Labels) > 0 {
		return []AlertIn{p.AlertIn}
	}
	return nil
}
