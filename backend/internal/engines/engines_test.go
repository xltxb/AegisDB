package engines

import (
	"encoding/json"
	"flag"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
)

func TestResolve(t *testing.T) {
	cases := []struct {
		label, id string
		family    Family
		review    string
	}{
		{"MySQL", MySQL, FamilyMySQL, ReviewMySQL},
		{"mysql 8.0", MySQL, FamilyMySQL, ReviewMySQL},
		{"PolarDB", PolarDB, FamilyMySQL, ReviewMySQL},
		{"PolarDB MySQL", PolarDB, FamilyMySQL, ReviewMySQL},
		{"Aurora MySQL", Aurora, FamilyMySQL, ReviewMySQL},
		{"aurora", Aurora, FamilyMySQL, ReviewMySQL},
		{"TiDB", TiDB, FamilyMySQL, ReviewTiDB},
		{"MariaDB 10.11", MariaDB, FamilyMySQL, ReviewMySQL},
		{"PostgreSQL", Postgres, FamilyPostgres, ReviewGeneric},
		{"postgres", Postgres, FamilyPostgres, ReviewGeneric},
		{"Aurora PostgreSQL", Postgres, FamilyPostgres, ReviewGeneric},
		{"PolarDB for PostgreSQL", PolarDBPG, FamilyPostgres, ReviewGeneric},
		{"PolarDB-PG", PolarDB, FamilyMySQL, ReviewMySQL}, // 没写 postgre:按 PolarDB(MySQL 版),与驱动一致
		{"GaussDB (DWS)", DWS, FamilyPostgres, ReviewDWS},
		{"dws", DWS, FamilyPostgres, ReviewDWS},
		{"GaussDB", DWS, FamilyPostgres, ReviewDWS},
		{"Oracle 19c", Oracle, FamilyOracle, ReviewOracle},
		{"MongoDB", MongoDB, FamilyMongo, ReviewGeneric},
		{"", "", FamilyNone, ReviewGeneric},
		{"  ", "", FamilyNone, ReviewGeneric},
		{"Redis 7", Redis, FamilyRedis, ReviewGeneric},
		{"Snowflake", Snowflake, FamilySnowflake, ReviewGeneric},
		{"Snowflake (AWS us-east-1)", Snowflake, FamilySnowflake, ReviewGeneric},
		{"Trino", Trino, FamilyTrino, ReviewGeneric},
		{"Trino 470 (PostgreSQL connector)", Trino, FamilyTrino, ReviewGeneric},
		{"Starburst Galaxy", Trino, FamilyTrino, ReviewGeneric},
		{"Hive", Hive, FamilyHive, ReviewGeneric},
		{"Apache Hive 4.0", Hive, FamilyHive, ReviewGeneric},
		{"Cloud Spanner", Spanner, FamilySpanner, ReviewGeneric},
		{"Google Cloud Spanner (GoogleSQL)", Spanner, FamilySpanner, ReviewGeneric},
		{"Google BigQuery", BigQuery, FamilyBigQuery, ReviewGeneric},
		{"Amazon DynamoDB", DynamoDB, FamilyDynamoDB, ReviewGeneric},
		{"Databricks SQL", Databricks, FamilyDatabricks, ReviewGeneric},
		{"OceanBase", OceanBase, FamilyMySQL, ReviewMySQL},
		{"OceanBase 4.2 (MySQL 模式)", OceanBase, FamilyMySQL, ReviewMySQL},
		{"oceanbase mysql", OceanBase, FamilyMySQL, ReviewMySQL},
		{"OceanBase Oracle 模式", "", FamilyNone, ReviewGeneric}, // 私有协议,两个驱动都连不上
		{"StarRocks", StarRocks, FamilyMySQL, ReviewGeneric},
		{"StarRocks 3.3", StarRocks, FamilyMySQL, ReviewGeneric},
		{"Apache Doris", Doris, FamilyMySQL, ReviewGeneric},
		{"CockroachDB", CockroachDB, FamilyPostgres, ReviewGeneric},
		{"CockroachDB 25.2 (PostgreSQL 协议)", CockroachDB, FamilyPostgres, ReviewGeneric},
		{"crdb", CockroachDB, FamilyPostgres, ReviewGeneric},
		{"Amazon Redshift", Redshift, FamilyPostgres, ReviewGeneric},
		{"Redshift Serverless (PostgreSQL 8.0.2)", Redshift, FamilyPostgres, ReviewGeneric},
		{"Doris 2.1", Doris, FamilyMySQL, ReviewGeneric},
		{"SelectDB", Doris, FamilyMySQL, ReviewGeneric},
		{"VeloDB Cloud", Doris, FamilyMySQL, ReviewGeneric},
		{"SQL Server", MSSQL, FamilyMSSQL, ReviewGeneric},
		{"Microsoft SQL Server 2022", MSSQL, FamilyMSSQL, ReviewGeneric},
		{"Azure SQL Database", MSSQL, FamilyMSSQL, ReviewGeneric},
		{"mssql", MSSQL, FamilyMSSQL, ReviewGeneric},
		{"MySQL Server", MySQL, FamilyMySQL, ReviewMySQL},
		{"PostgreSQL Server", Postgres, FamilyPostgres, ReviewGeneric},
		{"ClickHouse", ClickHouse, FamilyClickHouse, ReviewGeneric},
		{"ClickHouse Cloud", ClickHouse, FamilyClickHouse, ReviewGeneric},
		{"ClickHouse (MySQL 兼容端口)", ClickHouse, FamilyClickHouse, ReviewGeneric},
	}
	for _, c := range cases {
		got := Resolve(c.label)
		if got.ID != c.id || got.Family != c.family || got.Review != c.review {
			t.Errorf("Resolve(%q) = %+v, want id=%q family=%q review=%q", c.label, got, c.id, c.family, c.review)
		}
	}
}

// legacyFamily is gateway.engineFamily as it was before the catalogue. The family
// of every label must not move: it decides the driver.
func legacyFamily(engine string) Family {
	e := strings.ToLower(strings.TrimSpace(engine))
	switch {
	case e == "":
		return FamilyNone
	case strings.Contains(e, "oracle"):
		return FamilyOracle
	case strings.Contains(e, "mongo"):
		return FamilyMongo
	case strings.Contains(e, "clickhouse"):
		// 有意的变化:ClickHouse 接入前认不出;标签里同时有 mysql / postgres 时也是 ClickHouse(#243)
		return FamilyClickHouse
	case strings.Contains(e, "snowflake"):
		// 有意的变化:Snowflake 接入前没有家族(#245)
		return FamilySnowflake
	case strings.Contains(e, "trino"), strings.Contains(e, "starburst"):
		// 有意的变化:Trino 接入前没有家族;标签里同时有 mysql / postgres 时也是 Trino(#247)
		return FamilyTrino
	case strings.Contains(e, "hive"):
		// 有意的变化:Hive 接入前没有家族(#249)
		return FamilyHive
	case strings.Contains(e, "spanner"):
		// 有意的变化:Spanner 接入前没有家族(#251)
		return FamilySpanner
	case strings.Contains(e, "redis"):
		// 有意的变化:Redis 接入前没有家族(#259)
		return FamilyRedis
	case strings.Contains(e, "postgre"), strings.Contains(e, "dws"), strings.Contains(e, "gauss"):
		return FamilyPostgres
	case strings.Contains(e, "mysql"), strings.Contains(e, "mariadb"),
		strings.Contains(e, "tidb"), strings.Contains(e, "polardb"), strings.Contains(e, "aurora"):
		return FamilyMySQL
	case strings.Contains(e, "sqlserver"):
		// 唯一有意的变化:SQL Server 接入前认不出(#241)
		return FamilyMSSQL
	}
	return FamilyNone
}

func TestResolve_FamilyUnchanged(t *testing.T) {
	words := []string{"", "mysql", "MySQL", "tidb", "mariadb", "polardb", "aurora", "postgres", "postgresql",
		"dws", "gauss", "oracle", "mongo", "redis", "clickhouse", "sqlserver", " ", "for", "-"}
	for _, a := range words {
		for _, b := range words {
			label := a + " " + b
			if got, want := FamilyOf(label), legacyFamily(label); got != want {
				t.Errorf("FamilyOf(%q) = %q, was %q", label, got, want)
			}
		}
	}
}

func TestCatalogue(t *testing.T) {
	seen := map[string]bool{}
	for _, e := range All() {
		if e.ID == "" || seen[e.ID] {
			t.Errorf("id %q empty or repeated", e.ID)
		}
		seen[e.ID] = true
		if e.Has(FieldPort) != (e.DefaultPort > 0) {
			t.Errorf("%s: a port field needs a default port, and only then", e.ID)
		}
		checkFields(t, e)
		// 每一项都要能由自己的 id 与显示名解析回自己,否则存进去的标签读不回来。
		if got := Resolve(e.ID); got.ID != e.ID {
			t.Errorf("Resolve(id %q) = %q", e.ID, got.ID)
		}
		if e.Label != "" {
			if got := Resolve(e.Label); got.ID != e.ID {
				t.Errorf("Resolve(label %q) = %q, want %q", e.Label, got.ID, e.ID)
			}
		}
		if e.Offered() && !e.Drivable() {
			t.Errorf("%s offered but not drivable", e.ID)
		}
	}
}

// 前端读 frontend/src/lib/engineCatalogue.ts:目录(含字段定义)与一组标签解析样例,写成一个
// JSON 字面量。文件由这个测试生成,与目录不一致就红:
//
//	go test ./internal/engines -run TestFrontendCatalogue -update
var update = flag.Bool("update", false, "rewrite frontend/src/lib/engineCatalogue.ts")

// resolveSamples 是前端 resolveEngine 要与 Resolve 逐一对上的标签(外加目录里每一项的 id 与显示名)。
var resolveSamples = []string{
	"", "mysql 8.0", "Aurora MySQL", "Aurora PostgreSQL", "PolarDB MySQL", "PolarDB for PostgreSQL", "PolarDB-PG",
	"GaussDB", "GaussDB (DWS)", "MariaDB 10.11", "TiDB 7.5", "Oracle 19c", "MongoDB 6", "Redis 7", "ClickHouse",
	"Snowflake", "Google BigQuery", "Amazon DynamoDB", "Databricks SQL",
	"OceanBase 4.2 (MySQL 模式)", "OceanBase Oracle 模式", "StarRocks 3.3", "Doris 2.1", "SelectDB", "CockroachDB 25.2 (PostgreSQL 协议)", "Redshift Serverless (PostgreSQL 8.0.2)",
	"Microsoft SQL Server 2022", "Azure SQL Database", "MySQL Server", "PostgreSQL Server",
	"ClickHouse Cloud", "ClickHouse (MySQL 兼容端口)", "Snowflake (AWS us-east-1)",
	"Trino 470", "Trino (PostgreSQL connector)", "Starburst Galaxy", "Apache Hive 4.0",
	"Google Cloud Spanner",
}

type catalogueEntry struct {
	ID          string    `json:"id"`
	Label       string    `json:"label"`
	Family      Family    `json:"family"`
	DefaultPort int       `json:"defaultPort"`
	Offered     bool      `json:"offered"`
	Credential  string    `json:"credential"`
	Fields      []Field   `json:"fields"`
	Features    []Feature `json:"features"`
	ScriptExts  []string  `json:"scriptExts"`
}

type resolveSample struct {
	Label string `json:"label"`
	ID    string `json:"id"`
}

func frontendCatalogue() []byte {
	var out struct {
		Engines []catalogueEntry `json:"engines"`
		Resolve []resolveSample  `json:"resolve"`
	}
	labels := append([]string(nil), resolveSamples...)
	for _, e := range All() {
		fs := []Feature{}
		for _, f := range AllFeatures {
			if e.Supports(f) {
				fs = append(fs, f)
			}
		}
		out.Engines = append(out.Engines, catalogueEntry{e.ID, e.Label, e.Family, e.DefaultPort, e.Offered(), e.CredentialKey(), e.FieldList(), fs, e.ScriptExts()})
		labels = append(labels, e.ID)
		if e.Label != "" {
			labels = append(labels, e.Label)
		}
	}
	for _, l := range labels {
		out.Resolve = append(out.Resolve, resolveSample{l, Resolve(l).ID})
	}
	b, err := json.MarshalIndent(out, "", "  ")
	if err != nil {
		panic(err)
	}
	head := "// Generated from backend/internal/engines — do not edit. Regenerate with:\n" +
		"//\n//\tgo test ./internal/engines -run TestFrontendCatalogue -update\n//\n" +
		"// See ADR 0026, ADR 0028 and src/lib/engines.ts.\n\n"
	return []byte(head + "export const catalogue = " + string(b) + "\n")
}

func TestFrontendCatalogueMatches(t *testing.T) {
	path := filepath.Join("..", "..", "..", "frontend", "src", "lib", "engineCatalogue.ts")
	want := frontendCatalogue()
	if *update {
		if err := os.WriteFile(path, want, 0o644); err != nil {
			t.Fatal(err)
		}
	}
	got, err := os.ReadFile(path)
	if os.IsNotExist(err) {
		if _, statErr := os.Stat(filepath.Dir(path)); statErr != nil {
			t.Skipf("frontend not checked out: %v", statErr)
		}
	}
	if err != nil {
		t.Fatal(err)
	}
	if string(got) != string(want) {
		t.Errorf("%s is out of date with the catalogue; regenerate it:\n\tgo test ./internal/engines -run TestFrontendCatalogue -update", path)
	}
}

// 读引擎标签只在这里:别的包各写一串子串判断,迟早又各说各的(见包注释)。
// osc/gather.go 判的是数据库 VERSION() 的返回,不是连接上存的标签,不算。
var labelSubstring = regexp.MustCompile(`(?i)(Contains|HasPrefix|HasSuffix)\(.*"(mysql|tidb|mariadb|polardb|aurora|postgre|dws|gauss|oracle|mongo)"`)

func TestNoOtherPackageReadsEngineLabels(t *testing.T) {
	allowed := map[string]bool{filepath.Join("osc", "gather.go"): true}
	root := filepath.Join("..")
	err := filepath.WalkDir(root, func(path string, d os.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() || !strings.HasSuffix(path, ".go") || strings.HasSuffix(path, "_test.go") {
			return nil
		}
		rel, _ := filepath.Rel(root, path)
		if strings.HasPrefix(rel, "engines"+string(filepath.Separator)) || allowed[rel] {
			return nil
		}
		src, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		for i, line := range strings.Split(string(src), "\n") {
			if labelSubstring.MatchString(line) {
				t.Errorf("%s:%d reads an engine label itself; use engines.Resolve / FamilyOf / Is:\n\t%s", rel, i+1, strings.TrimSpace(line))
			}
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
}

var columnKeys = map[string]bool{FieldHost: true, FieldPort: true, FieldUsername: true, FieldPassword: true, FieldDatabase: true}

// checkFields 是字段定义的约束(ADR 0026)。
func checkFields(t *testing.T, e Engine) {
	t.Helper()
	seen, secrets := map[string]bool{}, 0
	for _, f := range e.FieldList() {
		if f.Key == "" || seen[f.Key] {
			t.Errorf("%s: field key %q empty or repeated", e.ID, f.Key)
		}
		seen[f.Key] = true
		switch f.Store {
		case StoreColumn:
			if !columnKeys[f.Key] {
				t.Errorf("%s: %q is not a connection column", e.ID, f.Key)
			}
		case StoreOption, StoreSecret:
			if columnKeys[f.Key] || f.Key == "secret" {
				t.Errorf("%s: %q would be confused with a column", e.ID, f.Key)
			}
			if f.Store == StoreSecret {
				secrets++
				if f.Locates {
					t.Errorf("%s: a secret cannot locate", e.ID)
				}
			}
		default:
			t.Errorf("%s: %q has no store", e.ID, f.Key)
		}
		switch f.Kind {
		case KindText, KindNumber, KindPassword, KindJSON:
		default:
			t.Errorf("%s: %q has kind %q", e.ID, f.Key, f.Kind)
		}
		if (f.Kind == KindNumber) != (f.Key == FieldPort) {
			t.Errorf("%s: only port is a number", e.ID)
		}
	}
	if secrets > 1 {
		t.Errorf("%s: more than one secret field", e.ID)
	}
	if !seen[e.CredentialKey()] {
		t.Errorf("%s: credential %q is not one of its fields", e.ID, e.CredentialKey())
	}
	if seen[FieldPort] && !seen[FieldHost] {
		t.Errorf("%s: a port without a host", e.ID)
	}
}

func TestMarkDrivableForTest(t *testing.T) {
	// 找一个目录里有、还不能驱动的引擎(DynamoDB 接入之后,#269,目录里可能一个都不剩)
	id := ""
	for _, e := range catalogue {
		if e.ID != "" && e.Label != "" && !e.Drivable() {
			id = e.ID
			break
		}
	}
	if id == "" {
		t.Skip("目录里的引擎都能驱动了,没有可以临时放行的")
	}
	t.Run("marked", func(t *testing.T) {
		MarkDrivableForTest(t, id)
		if e, _ := ByID(id); !e.Drivable() || !e.Offered() {
			t.Fatal("not drivable while marked")
		}
	})
	if e, _ := ByID(id); e.Drivable() {
		t.Fatal("still drivable after the test ended")
	}
}
