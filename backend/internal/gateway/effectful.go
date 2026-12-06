package gateway

import (
	"regexp"
	"strings"
)

// 动词是 SELECT,不等于这条语句只读。
//
// 判定按首动词归维度:SELECT 落进 select(读)。可有一类函数**调用即生效**,写在
// SELECT 里照样踢连接、改配置、写文件、借另一条连接执行任意 SQL —— 而只读角色的
// select 维度处处是 allow。这里把它们认出来,让这条语句按 write 判,交给能力矩阵。
//
// 这是一张**已知清单**,不是证明:用户自建的函数里写了 DML,这里看不见(那要解析函数
// 体)。清单收的是各引擎内置、权限足够时一调就有副作用的那些 —— 也正是攻击者会先试
// 的那些。归到 write 而不是直接拒绝:DBA 踢一个卡死的会话是日常操作,该按他的写权限
// 放行或送审,不该被一刀切掉。

// effectfulFuncs 按名匹配(小写,不含 schema 限定;`pg_catalog.x(` 照样命中)。
var effectfulFuncs = []string{
	// PostgreSQL / GaussDB / DWS —— 会话与实例管理
	"pg_terminate_backend", "pg_cancel_backend", "pg_reload_conf", "pg_rotate_logfile",
	"pg_promote", "pg_switch_wal", "pg_switch_xlog", "pg_create_restore_point",
	"pg_create_physical_replication_slot", "pg_create_logical_replication_slot",
	"pg_drop_replication_slot", "pg_logical_emit_message", "pg_stat_reset",
	"pg_stat_reset_shared", "pg_stat_statements_reset", "set_config",
	// 序列
	"nextval", "setval",
	// 服务器文件与大对象
	"pg_read_file", "pg_read_binary_file", "pg_ls_dir", "pg_file_write", "pg_file_unlink",
	"pg_file_rename", "lo_import", "lo_export", "lo_unlink", "lo_create", "lo_from_bytea", "lo_put",
	// 借别的连接执行 / 把字符串当 SQL 执行
	"dblink", "dblink_exec", "dblink_send_query", "dblink_connect", "dblink_open",
	"query_to_xml", "query_to_xml_and_xmlschema", "cursor_to_xml",
	// MySQL
	"load_file", "sys_exec", "sys_eval",
	// SQL Server
	"openrowset", "opendatasource", "openquery", "xp_cmdshell",
	// SQL Server:读服务器上的文件(审计文件、扩展事件文件、跟踪文件,路径由参数给)
	"fn_get_audit_file", "fn_xe_file_target_read_file", "fn_trace_gettable",
}

// nextValueForRe:SQL Server 的 NEXT VALUE FOR seq 取序列的下一个值(序列前进,与 nextval 一样)。
var nextValueForRe = regexp.MustCompile(`(?i)(?:^|[^\pL\pN_$#@])next\s+value\s+for\b`)

// effectfulPackages 是 Oracle 的包:`utl_http.request(…)` 这类调用按包名认。
var effectfulPackages = []string{
	"utl_http", "utl_file", "utl_tcp", "utl_smtp", "utl_mail", "utl_inaddr",
	"dbms_ldap", "dbms_pipe", "dbms_scheduler", "dbms_job", "dbms_sql", "dbms_xmlquery",
}

var effectfulFuncRe = regexp.MustCompile(`(?i)(?:^|[^\pL\pN_$#])(` +
	strings.Join(effectfulFuncs, "|") + `)\s*\(|(?:^|[^\pL\pN_$#])(` +
	strings.Join(effectfulPackages, "|") + `)\s*\.`)

// externalTableFuncs 是 StarRocks / Doris 读写库外数据的表函数(实测 StarRocks 3.3、Doris 4.1):
//
//   - FILES('path'=…)               StarRocks:BE 本机(file:///)或对象存储上的文件
//   - local('file_path'=…)、file(…)  Doris:BE 本机上的文件;INSERT INTO local(…) 能写到任意绝对路径
//   - s3(…)、hdfs(…)                 Doris:对象存储、HDFS
//   - http('uri'=…)                  Doris:由 FE 向任意地址发请求
//   - query('catalog'=…,'query'=…)   Doris:把 SQL 原样交给外部 JDBC 库执行,写也照样执行
//
// 这些名字太常见(file、query、local),只有后面紧跟引号的参数才算:MySQL 上 INSERT INTO files (id)
// 是一张叫 files 的表,Oracle 的 LOCAL (PARTITION …) 是分区索引。
var externalTableFuncRe = regexp.MustCompile(`(?i)(?:^|[^\pL\pN_$#])(files|local|file|s3|hdfs|http|query)\s*\(\s*['"]`)

// ExternalTableFunc 返回语句调用的库外表函数名(大写;"" 表示没有)。标识符引号去掉(`local`(…)
// 照样算),字面量的内容抹掉、引号留着;每种读法都看。
func ExternalTableFunc(sql string) string {
	for _, r := range judgeReadings(sql) {
		if m := externalTableFuncRe.FindStringSubmatch(blankQuoted(strings.ReplaceAll(StripComments(r), "`", " "))); m != nil {
			return strings.ToUpper(m[1])
		}
	}
	return ""
}

// crdbInternalCallRe 是 CockroachDB 的 crdb_internal.<函数>(…)。这一族里有改集群状态的(set_vmodule、
// reset_sql_stats、request_statement_bundle、unsafe_upsert_descriptor …)和直接让节点崩溃的
// (force_panic、force_log_fatal);set_vmodule 在只读事务里照样生效(实测 v25.2)。名单在变,所以反过来:
// 除了 crdbPureFuncs 里只算值的几个,crdb_internal 的函数调用一律按有副作用判(ADR 0032)。
var crdbInternalCallRe = regexp.MustCompile(`(?i)(?:^|[^\pL\pN_$#])crdb_internal\s*\.\s*([\pL_][\pL\pN_$]*)\s*\(`)

var crdbPureFuncs = map[string]bool{
	"pretty_key": true, "node_id": true, "cluster_id": true, "cluster_name": true,
	"approximate_timestamp": true, "is_admin": true, "get_vmodule": true, "locality_value": true,
	"encode_key": true, "range_stats": true, "num_geo_inverted_index_entries": true,
	"num_inverted_index_entries": true, "job_payload_type": true,
}

func crdbInternalCall(text string) string {
	for _, m := range crdbInternalCallRe.FindAllStringSubmatch(text, -1) {
		if !crdbPureFuncs[strings.ToLower(m[1])] {
			return "CRDB_INTERNAL." + strings.ToUpper(m[1])
		}
	}
	return ""
}

// EffectfulCall returns the name of a side-effecting built-in the statement calls
// ("" when none). String literals are blanked first — 'pg_terminate_backend(1)'
// is data — while identifier quotes are dropped, so `"dblink_exec"(…)` still counts.
//
// \' 能把调用藏进"字面量",`#` 能拆开函数名与括号(backslash.go、hash_comment.go),每种读法都看。
func EffectfulCall(sql string) string {
	if name := ExternalTableFunc(sql); name != "" {
		return name
	}
	for _, r := range judgeReadings(sql) {
		text := strings.NewReplacer(`"`, " ", "`", " ", "[", " ", "]", " ").
			Replace(blankStringLiterals(StripComments(r)))
		if name := crdbInternalCall(text); name != "" {
			return name
		}
		if nextValueForRe.MatchString(text) {
			return "NEXT VALUE FOR"
		}
		m := effectfulFuncRe.FindStringSubmatch(text)
		if m == nil {
			continue
		}
		if m[1] != "" {
			return strings.ToUpper(m[1])
		}
		return strings.ToUpper(m[2])
	}
	return ""
}
