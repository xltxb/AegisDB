package engines

import (
	"slices"
	"testing"
)

// 功能矩阵(ADR 0028)。现有引擎的能力一项不少:矩阵是把各功能里散着的判断收拢,不是收紧。
func TestFeatures_ExistingEnginesKeepWhatTheyHad(t *testing.T) {
	// 能驱动的 SQL 引擎:矩阵之前就有的,以及之后接入、功能与它们一样的。
	existing := []string{MySQL, PolarDB, Aurora, TiDB, MariaDB, OceanBase, StarRocks, Doris, Postgres, CockroachDB, Redshift, DWS, Oracle, PolarDBPG}
	for _, e := range All() {
		if !slices.Contains(existing, e.ID) {
			continue
		}
		for _, f := range AllFeatures {
			want := (f != FeatOSC || slices.Contains([]string{MySQL, PolarDB, Aurora}, e.ID)) &&
				(f != FeatInspect || slices.Contains([]string{MySQL, PolarDB, Aurora, MariaDB, Postgres, PolarDBPG, TiDB, OceanBase, MSSQL, Oracle, MongoDB, Redis}, e.ID))
			if e.Supports(f) != want {
				t.Errorf("%s supports %s = %v, want %v", e.ID, f, e.Supports(f), want)
			}
		}
	}
}

// SQL Server(#241):没有业务查询、执行窗口、结构对比、在线变更,别的都有(巡检 #281 起有)。
func TestFeatures_MSSQL(t *testing.T) {
	e, _ := ByID(MSSQL)
	for _, f := range AllFeatures {
		want := !slices.Contains([]Feature{FeatOSC, FeatSchemaDiff, FeatBizQuery, FeatExecWindow}, f)
		if e.Supports(f) != want {
			t.Errorf("mssql supports %s = %v, want %v", f, e.Supports(f), want)
		}
	}
}

func TestFeatures_ClickHouse(t *testing.T) {
	e, _ := ByID(ClickHouse)
	for _, f := range AllFeatures {
		want := !slices.Contains([]Feature{FeatInspect, FeatOSC, FeatSchemaDiff, FeatBizQuery, FeatExecWindow}, f)
		if e.Supports(f) != want {
			t.Errorf("clickhouse supports %s = %v, want %v", f, e.Supports(f), want)
		}
	}
}

func TestFeatures_Snowflake(t *testing.T) {
	e, _ := ByID(Snowflake)
	for _, f := range AllFeatures {
		want := !slices.Contains([]Feature{FeatInspect, FeatOSC, FeatSchemaDiff, FeatBizQuery, FeatExecWindow}, f)
		if e.Supports(f) != want {
			t.Errorf("snowflake supports %s = %v, want %v", f, e.Supports(f), want)
		}
	}
	if !e.Drivable() || !e.Offered() {
		t.Error("snowflake should be drivable and offered")
	}
}

func TestFeatures_Trino(t *testing.T) {
	e, _ := ByID(Trino)
	for _, f := range AllFeatures {
		want := !slices.Contains([]Feature{FeatInspect, FeatOSC, FeatSchemaDiff, FeatBizQuery, FeatExecWindow}, f)
		if e.Supports(f) != want {
			t.Errorf("trino supports %s = %v, want %v", f, e.Supports(f), want)
		}
	}
	if !e.Drivable() || !e.Offered() || e.DefaultPort != 8080 {
		t.Error("trino should be drivable and offered, on port 8080")
	}
}

func TestFeatures_Hive(t *testing.T) {
	e, _ := ByID(Hive)
	for _, f := range AllFeatures {
		want := !slices.Contains([]Feature{FeatInspect, FeatOSC, FeatSchemaDiff, FeatBizQuery, FeatExecWindow}, f)
		if e.Supports(f) != want {
			t.Errorf("hive supports %s = %v, want %v", f, e.Supports(f), want)
		}
	}
	if !e.Drivable() || !e.Offered() || e.DefaultPort != 10000 {
		t.Error("hive should be drivable and offered, on port 10000")
	}
}

func TestFeatures_Spanner(t *testing.T) {
	e, _ := ByID(Spanner)
	for _, f := range AllFeatures {
		want := !slices.Contains([]Feature{FeatInspect, FeatOSC, FeatSchemaDiff, FeatBizQuery, FeatExecWindow}, f)
		if e.Supports(f) != want {
			t.Errorf("spanner supports %s = %v, want %v", f, e.Supports(f), want)
		}
	}
	if !e.Drivable() || !e.Offered() || e.DefaultPort != 0 || e.CredentialKey() != "credentials" {
		t.Error("spanner should be drivable and offered, with no port and a credentials secret")
	}
}

func TestFeatures_BigQuery(t *testing.T) {
	e, _ := ByID(BigQuery)
	for _, f := range AllFeatures {
		want := !slices.Contains([]Feature{FeatInspect, FeatOSC, FeatSchemaDiff, FeatBizQuery, FeatExecWindow}, f)
		if e.Supports(f) != want {
			t.Errorf("bigquery supports %s = %v, want %v", f, e.Supports(f), want)
		}
	}
	if !e.Drivable() || !e.Offered() || e.DefaultPort != 0 || e.CredentialKey() != "credentials" {
		t.Error("bigquery should be drivable and offered, with no port and a credentials secret")
	}
}

func TestFeatures_Databricks(t *testing.T) {
	e, _ := ByID(Databricks)
	for _, f := range AllFeatures {
		want := !slices.Contains([]Feature{FeatInspect, FeatOSC, FeatSchemaDiff, FeatBizQuery, FeatExecWindow}, f)
		if e.Supports(f) != want {
			t.Errorf("databricks supports %s = %v, want %v", f, e.Supports(f), want)
		}
	}
	if !e.Drivable() || !e.Offered() || e.DefaultPort != 443 || e.CredentialKey() != "token" {
		t.Error("databricks should be drivable and offered, on 443 with a token secret")
	}
}

// MongoDB(ADR 0042):执行、取消、库表浏览、只读执行、巡检(#281);别的都按 SQL 走,不声明。
func TestFeatures_Mongo(t *testing.T) {
	e, _ := ByID(MongoDB)
	for _, f := range AllFeatures {
		want := slices.Contains([]Feature{FeatExec, FeatCancel, FeatBrowse, FeatReadOnly, FeatInspect}, f)
		if e.Supports(f) != want {
			t.Errorf("mongodb supports %s = %v, want %v", f, e.Supports(f), want)
		}
	}
	if !e.Drivable() || !e.Offered() || e.DefaultPort != 27017 || e.CredentialKey() != FieldHost {
		t.Error("mongodb should be drivable and offered, on 27017, real once it has a host")
	}
}

func TestFeatures_Declared(t *testing.T) {
	for _, e := range All() {
		for _, f := range e.Features {
			if !slices.Contains(AllFeatures, f) {
				t.Errorf("%s declares unknown feature %q", e.ID, f)
			}
		}
		// 能执行才谈得上别的:一个不能执行的引擎声明了导出,界面会亮一个永远失败的按钮。
		if len(e.Features) > 0 && !e.Supports(FeatExec) {
			t.Errorf("%s declares features without exec", e.ID)
		}
	}
	// 认不出的引擎什么都不声明。
	if Supports("Neo4j 5", FeatExec) || Supports("", FeatExec) {
		t.Error("an unrecognised engine supports nothing")
	}
	// DynamoDB(#269,ADR 0045):执行、取消、库表浏览、只读执行;不声明导出与审核。
	if e, _ := ByID(DynamoDB); !e.Supports(FeatExec) || !e.Supports(FeatCancel) || !e.Supports(FeatBrowse) || !e.Supports(FeatReadOnly) ||
		e.Supports(FeatExport) || e.Supports(FeatReview) {
		t.Errorf("dynamodb: %v", e.Features)
	}
}

func TestSetFeaturesForTest(t *testing.T) {
	t.Run("override", func(t *testing.T) {
		SetFeaturesForTest(t, MySQL, FeatExec)
		if !Supports("MySQL", FeatExec) || Supports("MySQL", FeatExport) {
			t.Fatal("override not applied")
		}
	})
	if !Supports("MySQL", FeatExport) {
		t.Fatal("override not cleaned up")
	}
}
