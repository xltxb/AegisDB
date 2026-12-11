package gateway

import (
	"regexp"
	"strings"
)

// 发布备份点的副本跟随源上的脱敏规则(#363)。
//
// 脱敏规则按表名配置(orders.phone),备份点写出的副本用的是新名字(orders_bak),规则管不到它 ——
// 查副本时结果原样回传。备份阶段在执行前认出每条备份写到哪里,把源上生效的规则换成目标的名字
// 复制一份。"源上生效"沿用结果脱敏激活规则的口径:语句里出现了规则的表名就算(宁可多复制,多一条
// 规则只是副本上多打一列码)。

// BackupMaskFollow 返回一条备份语句的目标,以及要跟到目标上的规则(表名已换成目标)。
// ok=false:认不出这条语句写到哪里(只有 SQL 引擎会这样;非 SQL 引擎的备份语句已经过白名单)。
// DynamoDB 的按需备份不能直接查询,返回 ok=true 与空目标。
func BackupMaskFollow(engine, stmt string, rules []SensitiveRule) (target string, follow []SensitiveRule, ok bool) {
	names := map[string]bool{}
	switch f := engineFamily(engine); {
	case f == familyDynamo:
		return "", nil, true
	case NonSQLEngine(engine):
		t, err := NonSQLBackupCheck(engine, stmt)
		if err != nil {
			return "", nil, false
		}
		target = t
		for _, w := range esWordRe.FindAllString(stmt, -1) {
			names[strings.ToLower(w)] = true
		}
		switch f {
		case familyRedis:
			if c, err := redisParse(stmt); err == nil {
				for k := range redisReferencedNames(c) {
					names[k] = true
				}
			}
		case familyES:
			if c, err := esParse(stmt); err == nil {
				for k := range esReferencedNames(c) {
					names[k] = true
				}
			}
		case familyMongo:
			if c, err := mongoParse(stmt); err == nil && c.Coll != "" {
				names[strings.ToLower(c.Coll)] = true
			}
		}
	default:
		t := sqlBackupTarget(stmt)
		if t == "" {
			return "", nil, false
		}
		target = t
		names = referencedTables(stmt)
	}
	target = strings.ToLower(target)
	// Cassandra 的目标可能写成 keyspace.表:规则按表名匹配,去掉 keyspace 前缀(与 SQL 的备份目标一致,#430)
	if engineFamily(engine) == familyCassandra {
		target = bareName(target)
	}
	for _, r := range rules {
		tbl := strings.ToLower(strings.TrimSpace(r.Table))
		if tbl == "" || tbl == "*" || tbl == target || !names[tbl] {
			continue
		}
		follow = append(follow, SensitiveRule{Table: target, Column: r.Column, Style: r.Style})
	}
	return target, follow, true
}

// BackupMaskSources:SQL 语句里出现的带规则的表名(认不出目标时用来提示),按规则顺序去重。
func BackupMaskSources(stmt string, rules []SensitiveRule) []string {
	names := referencedTables(stmt)
	var out []string
	seen := map[string]bool{}
	for _, r := range rules {
		tbl := strings.ToLower(strings.TrimSpace(r.Table))
		if tbl != "" && tbl != "*" && names[tbl] && !seen[tbl] {
			seen[tbl] = true
			out = append(out, tbl)
		}
	}
	return out
}

const sqlBackupName = "((?:[`\"\\[]?[A-Za-z0-9_$]+[`\"\\]]?\\s*\\.\\s*)*[`\"\\[]?[A-Za-z0-9_$]+[`\"\\]]?)"

var (
	sqlBackupCreateRe = regexp.MustCompile(`(?is)^\s*CREATE\s+(?:OR\s+REPLACE\s+)?(?:(?:GLOBAL|LOCAL)\s+)?(?:TEMP(?:ORARY)?\s+|UNLOGGED\s+)?TABLE\s+(?:IF\s+NOT\s+EXISTS\s+)?` + sqlBackupName)
	sqlBackupInsertRe = regexp.MustCompile(`(?is)^\s*INSERT\s+(?:IGNORE\s+)?(?:INTO|OVERWRITE)\s+(?:TABLE\s+)?` + sqlBackupName)
	sqlBackupIntoRe   = regexp.MustCompile(`(?is)^\s*SELECT\b.*?\bINTO\s+(?:TEMP(?:ORARY)?\s+|UNLOGGED\s+)?(?:TABLE\s+)?` + sqlBackupName + `\s+FROM\b`)
)

// sqlBackupTarget:SQL 备份语句写到的表(去掉库名 / schema 与引号);认不出时为 ""。
func sqlBackupTarget(stmt string) string {
	stmt = stripLeadingComments(stmt)
	for _, re := range []*regexp.Regexp{sqlBackupCreateRe, sqlBackupInsertRe, sqlBackupIntoRe} {
		if m := re.FindStringSubmatch(stmt); m != nil {
			parts := strings.Split(m[1], ".")
			last := strings.TrimSpace(parts[len(parts)-1])
			last = strings.Trim(last, "`\"[]")
			if strings.EqualFold(last, "OUTFILE") || strings.EqualFold(last, "DUMPFILE") {
				return ""
			}
			return last
		}
	}
	return ""
}

// stripLeadingComments 去掉语句开头的 -- / # / /* */ 注释与空白。
func stripLeadingComments(s string) string {
	for {
		s = strings.TrimSpace(s)
		switch {
		case strings.HasPrefix(s, "--"), strings.HasPrefix(s, "#"):
			i := strings.IndexByte(s, '\n')
			if i < 0 {
				return ""
			}
			s = s[i+1:]
		case strings.HasPrefix(s, "/*"):
			i := strings.Index(s, "*/")
			if i < 0 {
				return ""
			}
			s = s[i+2:]
		default:
			return s
		}
	}
}
