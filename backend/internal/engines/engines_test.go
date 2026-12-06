package engines

import (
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
		{"Redis 7", "", FamilyNone, ReviewGeneric},
		{"ClickHouse", "", FamilyNone, ReviewGeneric},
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
	case strings.Contains(e, "postgre"), strings.Contains(e, "dws"), strings.Contains(e, "gauss"):
		return FamilyPostgres
	case strings.Contains(e, "mysql"), strings.Contains(e, "mariadb"),
		strings.Contains(e, "tidb"), strings.Contains(e, "polardb"), strings.Contains(e, "aurora"):
		return FamilyMySQL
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
		if e.DefaultPort <= 0 {
			t.Errorf("%s: no default port", e.ID)
		}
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

// 前端的 frontend/src/lib/engines.ts 是这份目录的镜像:下拉里的 id、显示名、家族与顺序必须一致。
var tsEntry = regexp.MustCompile(`\{\s*id:\s*'([^']*)',\s*label:\s*'([^']*)',\s*family:\s*'([^']*)'`)

func TestFrontendCatalogueMatches(t *testing.T) {
	src, err := os.ReadFile(filepath.Join("..", "..", "..", "frontend", "src", "lib", "engines.ts"))
	if err != nil {
		t.Skipf("frontend not checked out: %v", err)
	}
	start := strings.Index(string(src), "export const ENGINES")
	end := strings.Index(string(src)[start:], "]\n")
	if start < 0 || end < 0 {
		t.Fatal("ENGINES not found in engines.ts")
	}
	var got []string
	for _, m := range tsEntry.FindAllStringSubmatch(string(src)[start:start+end], -1) {
		got = append(got, m[1]+"|"+m[2]+"|"+m[3])
	}
	var want []string
	for _, e := range All() {
		if e.Offered() {
			want = append(want, e.ID+"|"+e.Label+"|"+string(e.Family))
		}
	}
	if strings.Join(got, ", ") != strings.Join(want, ", ") {
		t.Errorf("engines.ts ENGINES:\n got  %v\n want %v", got, want)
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
