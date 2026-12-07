package gateway

// 巡检方言:同一个协议家族里系统视图各成一套(TiDB、OceanBase 说 MySQL 协议,但会话、事务、锁、语句统计
// 都在自己的视图里),所以采集、锁图、会话指纹、止血、执行计划都按引擎分派,不按家族。

import (
	"aegisdb/internal/engines"
)

const (
	dialectMySQL     = "mysql"     // MySQL、PolarDB、Aurora MySQL、MariaDB
	dialectPostgres  = "postgres"  // PostgreSQL、PolarDB-PG
	dialectTiDB      = "tidb"      // TiDB
	dialectOceanBase = "oceanbase" // OceanBase(MySQL 模式)
	dialectMSSQL     = "mssql"     // SQL Server
	dialectOracle    = "oracle"    // Oracle
	dialectMongo     = "mongo"     // MongoDB
	dialectRedis     = "redis"     // Redis
)

// inspectDialect:引擎用哪一套采集器;没有采集器的返回 ""。
func inspectDialect(engine string) string {
	switch engines.Resolve(engine).ID {
	case engines.MySQL, engines.PolarDB, engines.Aurora, engines.MariaDB:
		return dialectMySQL
	case engines.Postgres, engines.PolarDBPG:
		return dialectPostgres
	case engines.TiDB:
		return dialectTiDB
	case engines.OceanBase:
		return dialectOceanBase
	case engines.MSSQL:
		return dialectMSSQL
	case engines.Oracle:
		return dialectOracle
	case engines.MongoDB:
		return dialectMongo
	case engines.Redis:
		return dialectRedis
	}
	return ""
}

// InspectHealth 是引擎特有的一条健康检查结论(TiKV 节点不在线、表空间将满、内存淘汰 …):采集器按读到的
// 事实给出,规则层原样列进问题清单。Severity:critical / warning / info。
type InspectHealth struct {
	Severity string `json:"severity"`
	Category string `json:"category"` // 与规则的类别一致:connections / sessions / locks / cache / replication / storage / schema / sql
	Title    string `json:"title"`
	Object   string `json:"object,omitempty"`
	Detail   string `json:"detail,omitempty"`
}

func (in *inspector) health(sev, cat, title, obj, detail string) {
	in.snap.Health = append(in.snap.Health, InspectHealth{Severity: sev, Category: cat, Title: title, Object: obj, Detail: detail})
}
