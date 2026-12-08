package engines

import (
	"path/filepath"
	"slices"
	"strings"
)

// 脚本文件的扩展名(#319):上传的脚本拿到哪个引擎上扫描、执行,看扩展名是不是那个引擎的脚本。
// SQL 引擎是 SQL 脚本与 Oracle 程序包的惯用扩展名(网关下载出来的程序包就是 .pck);非 SQL 引擎是
// 它自己的命令文件。.txt 哪个引擎都收。
var sqlScriptExts = []string{
	".sql", ".txt",
	".pck", ".pkg", ".pks", ".pkb", ".spc", ".bdy",
	".prc", ".fnc", ".trg", ".typ", ".tps", ".tpb",
	".pls", ".plsql", ".ddl", ".dml", ".vw",
}

var familyScriptExts = map[Family][]string{
	FamilyMongo:         {".js", ".txt"},
	FamilyRedis:         {".redis", ".txt"},
	FamilyElasticsearch: {".http", ".txt"},
	FamilyDynamoDB:      {".json", ".txt"},
	FamilyCassandra:     {".cql", ".txt"},
	FamilyCosmos:        {".json", ".txt"},
}

// ScriptExts 是这个引擎收的脚本扩展名(小写、带点)。
func (e Engine) ScriptExts() []string {
	if exts, ok := familyScriptExts[e.Family]; ok {
		return exts
	}
	return sqlScriptExts
}

// ScriptExtAllowed 报告文件名的扩展名是不是这个引擎的脚本。
func (e Engine) ScriptExtAllowed(filename string) bool {
	return slices.Contains(e.ScriptExts(), ScriptExt(filename))
}

// ScriptExt 是文件名的扩展名(小写、带点)。
func ScriptExt(filename string) string {
	return strings.ToLower(filepath.Ext(filepath.Base(strings.TrimSpace(filename))))
}

// AllScriptExts 是所有引擎收的扩展名之和:上传通道按它收文件(上传时还不知道要拿到哪个引擎上跑)。
func AllScriptExts() []string {
	out := append([]string(nil), sqlScriptExts...)
	for _, exts := range familyScriptExts {
		for _, x := range exts {
			if !slices.Contains(out, x) {
				out = append(out, x)
			}
		}
	}
	slices.Sort(out)
	return out
}
