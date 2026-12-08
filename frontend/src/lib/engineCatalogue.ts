// Generated from backend/internal/engines — do not edit. Regenerate with:
//
//	go test ./internal/engines -run TestFrontendCatalogue -update
//
// See ADR 0026, ADR 0028 and src/lib/engines.ts.

export const catalogue = {
  "engines": [
    {
      "id": "mysql",
      "label": "MySQL",
      "family": "mysql",
      "defaultPort": 3306,
      "offered": true,
      "credential": "username",
      "fields": [
        {
          "key": "host",
          "store": "column",
          "kind": "text",
          "required": true,
          "locates": true
        },
        {
          "key": "port",
          "store": "column",
          "kind": "number",
          "locates": true
        },
        {
          "key": "database",
          "store": "column",
          "kind": "text"
        },
        {
          "key": "username",
          "store": "column",
          "kind": "text"
        },
        {
          "key": "password",
          "store": "column",
          "kind": "password"
        }
      ],
      "features": [
        "exec",
        "cancel",
        "browse",
        "explain",
        "precheck",
        "export",
        "bizQuery",
        "schemaDiff",
        "review",
        "execWindow",
        "readOnly",
        "osc",
        "inspect"
      ],
      "scriptExts": [
        ".sql",
        ".txt",
        ".pck",
        ".pkg",
        ".pks",
        ".pkb",
        ".spc",
        ".bdy",
        ".prc",
        ".fnc",
        ".trg",
        ".typ",
        ".tps",
        ".tpb",
        ".pls",
        ".plsql",
        ".ddl",
        ".dml",
        ".vw"
      ]
    },
    {
      "id": "polardb",
      "label": "PolarDB",
      "family": "mysql",
      "defaultPort": 3306,
      "offered": true,
      "credential": "username",
      "fields": [
        {
          "key": "host",
          "store": "column",
          "kind": "text",
          "required": true,
          "locates": true
        },
        {
          "key": "port",
          "store": "column",
          "kind": "number",
          "locates": true
        },
        {
          "key": "database",
          "store": "column",
          "kind": "text"
        },
        {
          "key": "username",
          "store": "column",
          "kind": "text"
        },
        {
          "key": "password",
          "store": "column",
          "kind": "password"
        }
      ],
      "features": [
        "exec",
        "cancel",
        "browse",
        "explain",
        "precheck",
        "export",
        "bizQuery",
        "schemaDiff",
        "review",
        "execWindow",
        "readOnly",
        "osc",
        "inspect"
      ],
      "scriptExts": [
        ".sql",
        ".txt",
        ".pck",
        ".pkg",
        ".pks",
        ".pkb",
        ".spc",
        ".bdy",
        ".prc",
        ".fnc",
        ".trg",
        ".typ",
        ".tps",
        ".tpb",
        ".pls",
        ".plsql",
        ".ddl",
        ".dml",
        ".vw"
      ]
    },
    {
      "id": "aurora",
      "label": "Aurora MySQL",
      "family": "mysql",
      "defaultPort": 3306,
      "offered": true,
      "credential": "username",
      "fields": [
        {
          "key": "host",
          "store": "column",
          "kind": "text",
          "required": true,
          "locates": true
        },
        {
          "key": "port",
          "store": "column",
          "kind": "number",
          "locates": true
        },
        {
          "key": "database",
          "store": "column",
          "kind": "text"
        },
        {
          "key": "username",
          "store": "column",
          "kind": "text"
        },
        {
          "key": "password",
          "store": "column",
          "kind": "password"
        }
      ],
      "features": [
        "exec",
        "cancel",
        "browse",
        "explain",
        "precheck",
        "export",
        "bizQuery",
        "schemaDiff",
        "review",
        "execWindow",
        "readOnly",
        "osc",
        "inspect"
      ],
      "scriptExts": [
        ".sql",
        ".txt",
        ".pck",
        ".pkg",
        ".pks",
        ".pkb",
        ".spc",
        ".bdy",
        ".prc",
        ".fnc",
        ".trg",
        ".typ",
        ".tps",
        ".tpb",
        ".pls",
        ".plsql",
        ".ddl",
        ".dml",
        ".vw"
      ]
    },
    {
      "id": "tidb",
      "label": "TiDB",
      "family": "mysql",
      "defaultPort": 4000,
      "offered": true,
      "credential": "username",
      "fields": [
        {
          "key": "host",
          "store": "column",
          "kind": "text",
          "required": true,
          "locates": true
        },
        {
          "key": "port",
          "store": "column",
          "kind": "number",
          "locates": true
        },
        {
          "key": "database",
          "store": "column",
          "kind": "text"
        },
        {
          "key": "username",
          "store": "column",
          "kind": "text"
        },
        {
          "key": "password",
          "store": "column",
          "kind": "password"
        }
      ],
      "features": [
        "exec",
        "cancel",
        "browse",
        "explain",
        "precheck",
        "export",
        "bizQuery",
        "schemaDiff",
        "review",
        "execWindow",
        "readOnly",
        "inspect"
      ],
      "scriptExts": [
        ".sql",
        ".txt",
        ".pck",
        ".pkg",
        ".pks",
        ".pkb",
        ".spc",
        ".bdy",
        ".prc",
        ".fnc",
        ".trg",
        ".typ",
        ".tps",
        ".tpb",
        ".pls",
        ".plsql",
        ".ddl",
        ".dml",
        ".vw"
      ]
    },
    {
      "id": "mariadb",
      "label": "MariaDB",
      "family": "mysql",
      "defaultPort": 3306,
      "offered": true,
      "credential": "username",
      "fields": [
        {
          "key": "host",
          "store": "column",
          "kind": "text",
          "required": true,
          "locates": true
        },
        {
          "key": "port",
          "store": "column",
          "kind": "number",
          "locates": true
        },
        {
          "key": "database",
          "store": "column",
          "kind": "text"
        },
        {
          "key": "username",
          "store": "column",
          "kind": "text"
        },
        {
          "key": "password",
          "store": "column",
          "kind": "password"
        }
      ],
      "features": [
        "exec",
        "cancel",
        "browse",
        "explain",
        "precheck",
        "export",
        "bizQuery",
        "schemaDiff",
        "review",
        "execWindow",
        "readOnly",
        "inspect"
      ],
      "scriptExts": [
        ".sql",
        ".txt",
        ".pck",
        ".pkg",
        ".pks",
        ".pkb",
        ".spc",
        ".bdy",
        ".prc",
        ".fnc",
        ".trg",
        ".typ",
        ".tps",
        ".tpb",
        ".pls",
        ".plsql",
        ".ddl",
        ".dml",
        ".vw"
      ]
    },
    {
      "id": "oceanbase",
      "label": "OceanBase",
      "family": "mysql",
      "defaultPort": 2881,
      "offered": true,
      "credential": "username",
      "fields": [
        {
          "key": "host",
          "store": "column",
          "kind": "text",
          "required": true,
          "locates": true
        },
        {
          "key": "port",
          "store": "column",
          "kind": "number",
          "locates": true
        },
        {
          "key": "database",
          "store": "column",
          "kind": "text"
        },
        {
          "key": "username",
          "store": "column",
          "kind": "text"
        },
        {
          "key": "password",
          "store": "column",
          "kind": "password"
        }
      ],
      "features": [
        "exec",
        "cancel",
        "browse",
        "explain",
        "precheck",
        "export",
        "bizQuery",
        "schemaDiff",
        "review",
        "execWindow",
        "readOnly",
        "inspect"
      ],
      "scriptExts": [
        ".sql",
        ".txt",
        ".pck",
        ".pkg",
        ".pks",
        ".pkb",
        ".spc",
        ".bdy",
        ".prc",
        ".fnc",
        ".trg",
        ".typ",
        ".tps",
        ".tpb",
        ".pls",
        ".plsql",
        ".ddl",
        ".dml",
        ".vw"
      ]
    },
    {
      "id": "starrocks",
      "label": "StarRocks",
      "family": "mysql",
      "defaultPort": 9030,
      "offered": true,
      "credential": "username",
      "fields": [
        {
          "key": "host",
          "store": "column",
          "kind": "text",
          "required": true,
          "locates": true
        },
        {
          "key": "port",
          "store": "column",
          "kind": "number",
          "locates": true
        },
        {
          "key": "database",
          "store": "column",
          "kind": "text"
        },
        {
          "key": "username",
          "store": "column",
          "kind": "text"
        },
        {
          "key": "password",
          "store": "column",
          "kind": "password"
        }
      ],
      "features": [
        "exec",
        "cancel",
        "browse",
        "explain",
        "precheck",
        "export",
        "bizQuery",
        "schemaDiff",
        "review",
        "execWindow",
        "readOnly"
      ],
      "scriptExts": [
        ".sql",
        ".txt",
        ".pck",
        ".pkg",
        ".pks",
        ".pkb",
        ".spc",
        ".bdy",
        ".prc",
        ".fnc",
        ".trg",
        ".typ",
        ".tps",
        ".tpb",
        ".pls",
        ".plsql",
        ".ddl",
        ".dml",
        ".vw"
      ]
    },
    {
      "id": "doris",
      "label": "Apache Doris",
      "family": "mysql",
      "defaultPort": 9030,
      "offered": true,
      "credential": "username",
      "fields": [
        {
          "key": "host",
          "store": "column",
          "kind": "text",
          "required": true,
          "locates": true
        },
        {
          "key": "port",
          "store": "column",
          "kind": "number",
          "locates": true
        },
        {
          "key": "database",
          "store": "column",
          "kind": "text"
        },
        {
          "key": "username",
          "store": "column",
          "kind": "text"
        },
        {
          "key": "password",
          "store": "column",
          "kind": "password"
        }
      ],
      "features": [
        "exec",
        "cancel",
        "browse",
        "explain",
        "precheck",
        "export",
        "bizQuery",
        "schemaDiff",
        "review",
        "execWindow",
        "readOnly"
      ],
      "scriptExts": [
        ".sql",
        ".txt",
        ".pck",
        ".pkg",
        ".pks",
        ".pkb",
        ".spc",
        ".bdy",
        ".prc",
        ".fnc",
        ".trg",
        ".typ",
        ".tps",
        ".tpb",
        ".pls",
        ".plsql",
        ".ddl",
        ".dml",
        ".vw"
      ]
    },
    {
      "id": "postgres",
      "label": "PostgreSQL",
      "family": "postgres",
      "defaultPort": 5432,
      "offered": true,
      "credential": "username",
      "fields": [
        {
          "key": "host",
          "store": "column",
          "kind": "text",
          "required": true,
          "locates": true
        },
        {
          "key": "port",
          "store": "column",
          "kind": "number",
          "locates": true
        },
        {
          "key": "database",
          "store": "column",
          "kind": "text"
        },
        {
          "key": "username",
          "store": "column",
          "kind": "text"
        },
        {
          "key": "password",
          "store": "column",
          "kind": "password"
        }
      ],
      "features": [
        "exec",
        "cancel",
        "browse",
        "explain",
        "precheck",
        "export",
        "bizQuery",
        "schemaDiff",
        "review",
        "execWindow",
        "readOnly",
        "inspect"
      ],
      "scriptExts": [
        ".sql",
        ".txt",
        ".pck",
        ".pkg",
        ".pks",
        ".pkb",
        ".spc",
        ".bdy",
        ".prc",
        ".fnc",
        ".trg",
        ".typ",
        ".tps",
        ".tpb",
        ".pls",
        ".plsql",
        ".ddl",
        ".dml",
        ".vw"
      ]
    },
    {
      "id": "cockroachdb",
      "label": "CockroachDB",
      "family": "postgres",
      "defaultPort": 26257,
      "offered": true,
      "credential": "username",
      "fields": [
        {
          "key": "host",
          "store": "column",
          "kind": "text",
          "required": true,
          "locates": true
        },
        {
          "key": "port",
          "store": "column",
          "kind": "number",
          "locates": true
        },
        {
          "key": "database",
          "store": "column",
          "kind": "text"
        },
        {
          "key": "username",
          "store": "column",
          "kind": "text"
        },
        {
          "key": "password",
          "store": "column",
          "kind": "password"
        }
      ],
      "features": [
        "exec",
        "cancel",
        "browse",
        "explain",
        "precheck",
        "export",
        "bizQuery",
        "schemaDiff",
        "review",
        "execWindow",
        "readOnly"
      ],
      "scriptExts": [
        ".sql",
        ".txt",
        ".pck",
        ".pkg",
        ".pks",
        ".pkb",
        ".spc",
        ".bdy",
        ".prc",
        ".fnc",
        ".trg",
        ".typ",
        ".tps",
        ".tpb",
        ".pls",
        ".plsql",
        ".ddl",
        ".dml",
        ".vw"
      ]
    },
    {
      "id": "redshift",
      "label": "Amazon Redshift",
      "family": "postgres",
      "defaultPort": 5439,
      "offered": true,
      "credential": "username",
      "fields": [
        {
          "key": "host",
          "store": "column",
          "kind": "text",
          "required": true,
          "locates": true
        },
        {
          "key": "port",
          "store": "column",
          "kind": "number",
          "locates": true
        },
        {
          "key": "database",
          "store": "column",
          "kind": "text"
        },
        {
          "key": "username",
          "store": "column",
          "kind": "text"
        },
        {
          "key": "password",
          "store": "column",
          "kind": "password"
        }
      ],
      "features": [
        "exec",
        "cancel",
        "browse",
        "explain",
        "precheck",
        "export",
        "bizQuery",
        "schemaDiff",
        "review",
        "execWindow",
        "readOnly"
      ],
      "scriptExts": [
        ".sql",
        ".txt",
        ".pck",
        ".pkg",
        ".pks",
        ".pkb",
        ".spc",
        ".bdy",
        ".prc",
        ".fnc",
        ".trg",
        ".typ",
        ".tps",
        ".tpb",
        ".pls",
        ".plsql",
        ".ddl",
        ".dml",
        ".vw"
      ]
    },
    {
      "id": "dws",
      "label": "GaussDB (DWS)",
      "family": "postgres",
      "defaultPort": 8000,
      "offered": true,
      "credential": "username",
      "fields": [
        {
          "key": "host",
          "store": "column",
          "kind": "text",
          "required": true,
          "locates": true
        },
        {
          "key": "port",
          "store": "column",
          "kind": "number",
          "locates": true
        },
        {
          "key": "database",
          "store": "column",
          "kind": "text"
        },
        {
          "key": "username",
          "store": "column",
          "kind": "text"
        },
        {
          "key": "password",
          "store": "column",
          "kind": "password"
        }
      ],
      "features": [
        "exec",
        "cancel",
        "browse",
        "explain",
        "precheck",
        "export",
        "bizQuery",
        "schemaDiff",
        "review",
        "execWindow",
        "readOnly"
      ],
      "scriptExts": [
        ".sql",
        ".txt",
        ".pck",
        ".pkg",
        ".pks",
        ".pkb",
        ".spc",
        ".bdy",
        ".prc",
        ".fnc",
        ".trg",
        ".typ",
        ".tps",
        ".tpb",
        ".pls",
        ".plsql",
        ".ddl",
        ".dml",
        ".vw"
      ]
    },
    {
      "id": "oracle",
      "label": "Oracle",
      "family": "oracle",
      "defaultPort": 1521,
      "offered": true,
      "credential": "username",
      "fields": [
        {
          "key": "host",
          "store": "column",
          "kind": "text",
          "required": true,
          "locates": true
        },
        {
          "key": "port",
          "store": "column",
          "kind": "number",
          "locates": true
        },
        {
          "key": "database",
          "store": "column",
          "kind": "text"
        },
        {
          "key": "username",
          "store": "column",
          "kind": "text"
        },
        {
          "key": "password",
          "store": "column",
          "kind": "password"
        }
      ],
      "features": [
        "exec",
        "cancel",
        "browse",
        "explain",
        "precheck",
        "export",
        "bizQuery",
        "schemaDiff",
        "review",
        "execWindow",
        "readOnly",
        "inspect"
      ],
      "scriptExts": [
        ".sql",
        ".txt",
        ".pck",
        ".pkg",
        ".pks",
        ".pkb",
        ".spc",
        ".bdy",
        ".prc",
        ".fnc",
        ".trg",
        ".typ",
        ".tps",
        ".tpb",
        ".pls",
        ".plsql",
        ".ddl",
        ".dml",
        ".vw"
      ]
    },
    {
      "id": "mssql",
      "label": "SQL Server",
      "family": "mssql",
      "defaultPort": 1433,
      "offered": true,
      "credential": "username",
      "fields": [
        {
          "key": "host",
          "store": "column",
          "kind": "text",
          "required": true,
          "locates": true
        },
        {
          "key": "port",
          "store": "column",
          "kind": "number",
          "locates": true
        },
        {
          "key": "database",
          "store": "column",
          "kind": "text"
        },
        {
          "key": "username",
          "store": "column",
          "kind": "text"
        },
        {
          "key": "password",
          "store": "column",
          "kind": "password"
        }
      ],
      "features": [
        "exec",
        "cancel",
        "browse",
        "explain",
        "precheck",
        "export",
        "review",
        "readOnly",
        "inspect"
      ],
      "scriptExts": [
        ".sql",
        ".txt",
        ".pck",
        ".pkg",
        ".pks",
        ".pkb",
        ".spc",
        ".bdy",
        ".prc",
        ".fnc",
        ".trg",
        ".typ",
        ".tps",
        ".tpb",
        ".pls",
        ".plsql",
        ".ddl",
        ".dml",
        ".vw"
      ]
    },
    {
      "id": "clickhouse",
      "label": "ClickHouse",
      "family": "clickhouse",
      "defaultPort": 9000,
      "offered": true,
      "credential": "username",
      "fields": [
        {
          "key": "host",
          "store": "column",
          "kind": "text",
          "required": true,
          "locates": true
        },
        {
          "key": "port",
          "store": "column",
          "kind": "number",
          "locates": true
        },
        {
          "key": "database",
          "store": "column",
          "kind": "text"
        },
        {
          "key": "username",
          "store": "column",
          "kind": "text"
        },
        {
          "key": "password",
          "store": "column",
          "kind": "password"
        }
      ],
      "features": [
        "exec",
        "cancel",
        "browse",
        "explain",
        "precheck",
        "export",
        "review",
        "readOnly"
      ],
      "scriptExts": [
        ".sql",
        ".txt",
        ".pck",
        ".pkg",
        ".pks",
        ".pkb",
        ".spc",
        ".bdy",
        ".prc",
        ".fnc",
        ".trg",
        ".typ",
        ".tps",
        ".tpb",
        ".pls",
        ".plsql",
        ".ddl",
        ".dml",
        ".vw"
      ]
    },
    {
      "id": "snowflake",
      "label": "Snowflake",
      "family": "snowflake",
      "defaultPort": 0,
      "offered": true,
      "credential": "username",
      "fields": [
        {
          "key": "account",
          "store": "option",
          "kind": "text",
          "required": true,
          "locates": true
        },
        {
          "key": "username",
          "store": "column",
          "kind": "text",
          "required": true
        },
        {
          "key": "password",
          "store": "column",
          "kind": "password"
        },
        {
          "key": "warehouse",
          "store": "option",
          "kind": "text"
        },
        {
          "key": "role",
          "store": "option",
          "kind": "text"
        },
        {
          "key": "database",
          "store": "column",
          "kind": "text"
        }
      ],
      "features": [
        "exec",
        "cancel",
        "browse",
        "explain",
        "precheck",
        "export",
        "review",
        "readOnly"
      ],
      "scriptExts": [
        ".sql",
        ".txt",
        ".pck",
        ".pkg",
        ".pks",
        ".pkb",
        ".spc",
        ".bdy",
        ".prc",
        ".fnc",
        ".trg",
        ".typ",
        ".tps",
        ".tpb",
        ".pls",
        ".plsql",
        ".ddl",
        ".dml",
        ".vw"
      ]
    },
    {
      "id": "trino",
      "label": "Trino",
      "family": "trino",
      "defaultPort": 8080,
      "offered": true,
      "credential": "username",
      "fields": [
        {
          "key": "host",
          "store": "column",
          "kind": "text",
          "required": true,
          "locates": true
        },
        {
          "key": "port",
          "store": "column",
          "kind": "number",
          "locates": true
        },
        {
          "key": "username",
          "store": "column",
          "kind": "text",
          "required": true
        },
        {
          "key": "password",
          "store": "column",
          "kind": "password"
        },
        {
          "key": "database",
          "store": "column",
          "kind": "text"
        }
      ],
      "features": [
        "exec",
        "cancel",
        "browse",
        "explain",
        "precheck",
        "export",
        "review",
        "readOnly"
      ],
      "scriptExts": [
        ".sql",
        ".txt",
        ".pck",
        ".pkg",
        ".pks",
        ".pkb",
        ".spc",
        ".bdy",
        ".prc",
        ".fnc",
        ".trg",
        ".typ",
        ".tps",
        ".tpb",
        ".pls",
        ".plsql",
        ".ddl",
        ".dml",
        ".vw"
      ]
    },
    {
      "id": "hive",
      "label": "Hive",
      "family": "hive",
      "defaultPort": 10000,
      "offered": true,
      "credential": "username",
      "fields": [
        {
          "key": "host",
          "store": "column",
          "kind": "text",
          "required": true,
          "locates": true
        },
        {
          "key": "port",
          "store": "column",
          "kind": "number",
          "locates": true
        },
        {
          "key": "username",
          "store": "column",
          "kind": "text",
          "required": true
        },
        {
          "key": "password",
          "store": "column",
          "kind": "password"
        },
        {
          "key": "database",
          "store": "column",
          "kind": "text"
        }
      ],
      "features": [
        "exec",
        "cancel",
        "browse",
        "explain",
        "precheck",
        "export",
        "review",
        "readOnly"
      ],
      "scriptExts": [
        ".sql",
        ".txt",
        ".pck",
        ".pkg",
        ".pks",
        ".pkb",
        ".spc",
        ".bdy",
        ".prc",
        ".fnc",
        ".trg",
        ".typ",
        ".tps",
        ".tpb",
        ".pls",
        ".plsql",
        ".ddl",
        ".dml",
        ".vw"
      ]
    },
    {
      "id": "spanner",
      "label": "Cloud Spanner",
      "family": "spanner",
      "defaultPort": 0,
      "offered": true,
      "credential": "credentials",
      "fields": [
        {
          "key": "project",
          "store": "option",
          "kind": "text",
          "required": true,
          "locates": true
        },
        {
          "key": "instance",
          "store": "option",
          "kind": "text",
          "required": true,
          "locates": true
        },
        {
          "key": "database",
          "store": "column",
          "kind": "text",
          "required": true
        },
        {
          "key": "credentials",
          "store": "secret",
          "kind": "json",
          "required": true
        }
      ],
      "features": [
        "exec",
        "cancel",
        "browse",
        "explain",
        "precheck",
        "export",
        "review",
        "readOnly"
      ],
      "scriptExts": [
        ".sql",
        ".txt",
        ".pck",
        ".pkg",
        ".pks",
        ".pkb",
        ".spc",
        ".bdy",
        ".prc",
        ".fnc",
        ".trg",
        ".typ",
        ".tps",
        ".tpb",
        ".pls",
        ".plsql",
        ".ddl",
        ".dml",
        ".vw"
      ]
    },
    {
      "id": "bigquery",
      "label": "BigQuery",
      "family": "bigquery",
      "defaultPort": 0,
      "offered": true,
      "credential": "credentials",
      "fields": [
        {
          "key": "project",
          "store": "option",
          "kind": "text",
          "required": true,
          "locates": true
        },
        {
          "key": "location",
          "store": "option",
          "kind": "text"
        },
        {
          "key": "database",
          "store": "column",
          "kind": "text"
        },
        {
          "key": "maxBilledGiB",
          "store": "option",
          "kind": "text"
        },
        {
          "key": "credentials",
          "store": "secret",
          "kind": "json",
          "required": true
        }
      ],
      "features": [
        "exec",
        "cancel",
        "browse",
        "explain",
        "precheck",
        "export",
        "review",
        "readOnly"
      ],
      "scriptExts": [
        ".sql",
        ".txt",
        ".pck",
        ".pkg",
        ".pks",
        ".pkb",
        ".spc",
        ".bdy",
        ".prc",
        ".fnc",
        ".trg",
        ".typ",
        ".tps",
        ".tpb",
        ".pls",
        ".plsql",
        ".ddl",
        ".dml",
        ".vw"
      ]
    },
    {
      "id": "mongodb",
      "label": "MongoDB",
      "family": "mongo",
      "defaultPort": 27017,
      "offered": true,
      "credential": "host",
      "fields": [
        {
          "key": "host",
          "store": "column",
          "kind": "text",
          "required": true,
          "locates": true
        },
        {
          "key": "port",
          "store": "column",
          "kind": "number",
          "locates": true
        },
        {
          "key": "database",
          "store": "column",
          "kind": "text"
        },
        {
          "key": "username",
          "store": "column",
          "kind": "text"
        },
        {
          "key": "password",
          "store": "column",
          "kind": "password"
        },
        {
          "key": "authSource",
          "store": "option",
          "kind": "text"
        },
        {
          "key": "tls",
          "store": "option",
          "kind": "text",
          "locates": true
        },
        {
          "key": "replicaSet",
          "store": "option",
          "kind": "text"
        }
      ],
      "features": [
        "exec",
        "cancel",
        "browse",
        "readOnly",
        "inspect"
      ],
      "scriptExts": [
        ".js",
        ".txt"
      ]
    },
    {
      "id": "redis",
      "label": "Redis",
      "family": "redis",
      "defaultPort": 6379,
      "offered": true,
      "credential": "host",
      "fields": [
        {
          "key": "host",
          "store": "column",
          "kind": "text",
          "required": true,
          "locates": true
        },
        {
          "key": "port",
          "store": "column",
          "kind": "number",
          "locates": true
        },
        {
          "key": "database",
          "store": "column",
          "kind": "text"
        },
        {
          "key": "username",
          "store": "column",
          "kind": "text"
        },
        {
          "key": "password",
          "store": "column",
          "kind": "password"
        },
        {
          "key": "tls",
          "store": "option",
          "kind": "text",
          "locates": true
        }
      ],
      "features": [
        "exec",
        "cancel",
        "browse",
        "readOnly",
        "inspect"
      ],
      "scriptExts": [
        ".redis",
        ".txt"
      ]
    },
    {
      "id": "elasticsearch",
      "label": "Elasticsearch",
      "family": "elasticsearch",
      "defaultPort": 9200,
      "offered": true,
      "credential": "host",
      "fields": [
        {
          "key": "host",
          "store": "column",
          "kind": "text",
          "required": true,
          "locates": true
        },
        {
          "key": "port",
          "store": "column",
          "kind": "number",
          "locates": true
        },
        {
          "key": "username",
          "store": "column",
          "kind": "text"
        },
        {
          "key": "password",
          "store": "column",
          "kind": "password"
        },
        {
          "key": "tls",
          "store": "option",
          "kind": "text",
          "locates": true
        }
      ],
      "features": [
        "exec",
        "cancel",
        "browse",
        "readOnly"
      ],
      "scriptExts": [
        ".http",
        ".txt"
      ]
    },
    {
      "id": "cassandra",
      "label": "Cassandra",
      "family": "cassandra",
      "defaultPort": 9042,
      "offered": true,
      "credential": "host",
      "fields": [
        {
          "key": "host",
          "store": "column",
          "kind": "text",
          "required": true,
          "locates": true
        },
        {
          "key": "port",
          "store": "column",
          "kind": "number",
          "locates": true
        },
        {
          "key": "database",
          "store": "column",
          "kind": "text"
        },
        {
          "key": "username",
          "store": "column",
          "kind": "text"
        },
        {
          "key": "password",
          "store": "column",
          "kind": "password"
        },
        {
          "key": "consistency",
          "store": "option",
          "kind": "text"
        },
        {
          "key": "localDC",
          "store": "option",
          "kind": "text"
        },
        {
          "key": "tls",
          "store": "option",
          "kind": "text",
          "locates": true
        }
      ],
      "features": [
        "exec",
        "cancel",
        "browse",
        "readOnly"
      ],
      "scriptExts": [
        ".cql",
        ".txt"
      ]
    },
    {
      "id": "cosmosdb",
      "label": "Azure Cosmos DB",
      "family": "cosmosdb",
      "defaultPort": 443,
      "offered": true,
      "credential": "accountKey",
      "fields": [
        {
          "key": "host",
          "store": "column",
          "kind": "text",
          "required": true,
          "locates": true
        },
        {
          "key": "port",
          "store": "column",
          "kind": "number",
          "locates": true
        },
        {
          "key": "database",
          "store": "column",
          "kind": "text",
          "required": true
        },
        {
          "key": "accountKey",
          "store": "secret",
          "kind": "password",
          "required": true
        },
        {
          "key": "tls",
          "store": "option",
          "kind": "text",
          "locates": true
        }
      ],
      "features": [
        "exec",
        "cancel",
        "browse",
        "readOnly"
      ],
      "scriptExts": [
        ".json",
        ".txt"
      ]
    },
    {
      "id": "polardb-postgres",
      "label": "",
      "family": "postgres",
      "defaultPort": 5432,
      "offered": false,
      "credential": "username",
      "fields": [
        {
          "key": "host",
          "store": "column",
          "kind": "text",
          "required": true,
          "locates": true
        },
        {
          "key": "port",
          "store": "column",
          "kind": "number",
          "locates": true
        },
        {
          "key": "database",
          "store": "column",
          "kind": "text"
        },
        {
          "key": "username",
          "store": "column",
          "kind": "text"
        },
        {
          "key": "password",
          "store": "column",
          "kind": "password"
        }
      ],
      "features": [
        "exec",
        "cancel",
        "browse",
        "explain",
        "precheck",
        "export",
        "bizQuery",
        "schemaDiff",
        "review",
        "execWindow",
        "readOnly",
        "inspect"
      ],
      "scriptExts": [
        ".sql",
        ".txt",
        ".pck",
        ".pkg",
        ".pks",
        ".pkb",
        ".spc",
        ".bdy",
        ".prc",
        ".fnc",
        ".trg",
        ".typ",
        ".tps",
        ".tpb",
        ".pls",
        ".plsql",
        ".ddl",
        ".dml",
        ".vw"
      ]
    },
    {
      "id": "dynamodb",
      "label": "DynamoDB",
      "family": "dynamodb",
      "defaultPort": 0,
      "offered": true,
      "credential": "secretAccessKey",
      "fields": [
        {
          "key": "region",
          "store": "option",
          "kind": "text",
          "required": true,
          "locates": true
        },
        {
          "key": "endpoint",
          "store": "option",
          "kind": "text",
          "locates": true
        },
        {
          "key": "accessKeyId",
          "store": "option",
          "kind": "text",
          "required": true
        },
        {
          "key": "secretAccessKey",
          "store": "secret",
          "kind": "password",
          "required": true
        }
      ],
      "features": [
        "exec",
        "cancel",
        "browse",
        "readOnly"
      ],
      "scriptExts": [
        ".json",
        ".txt"
      ]
    },
    {
      "id": "databricks",
      "label": "Databricks",
      "family": "databricks",
      "defaultPort": 443,
      "offered": true,
      "credential": "token",
      "fields": [
        {
          "key": "host",
          "store": "column",
          "kind": "text",
          "required": true,
          "locates": true
        },
        {
          "key": "port",
          "store": "column",
          "kind": "number",
          "locates": true
        },
        {
          "key": "httpPath",
          "store": "option",
          "kind": "text",
          "required": true
        },
        {
          "key": "database",
          "store": "column",
          "kind": "text"
        },
        {
          "key": "token",
          "store": "secret",
          "kind": "password",
          "required": true
        }
      ],
      "features": [
        "exec",
        "cancel",
        "browse",
        "explain",
        "precheck",
        "export",
        "review",
        "readOnly"
      ],
      "scriptExts": [
        ".sql",
        ".txt",
        ".pck",
        ".pkg",
        ".pks",
        ".pkb",
        ".spc",
        ".bdy",
        ".prc",
        ".fnc",
        ".trg",
        ".typ",
        ".tps",
        ".tpb",
        ".pls",
        ".plsql",
        ".ddl",
        ".dml",
        ".vw"
      ]
    }
  ],
  "resolve": [
    {
      "label": "",
      "id": ""
    },
    {
      "label": "mysql 8.0",
      "id": "mysql"
    },
    {
      "label": "Aurora MySQL",
      "id": "aurora"
    },
    {
      "label": "Aurora PostgreSQL",
      "id": "postgres"
    },
    {
      "label": "PolarDB MySQL",
      "id": "polardb"
    },
    {
      "label": "PolarDB for PostgreSQL",
      "id": "polardb-postgres"
    },
    {
      "label": "PolarDB-PG",
      "id": "polardb"
    },
    {
      "label": "GaussDB",
      "id": "dws"
    },
    {
      "label": "GaussDB (DWS)",
      "id": "dws"
    },
    {
      "label": "MariaDB 10.11",
      "id": "mariadb"
    },
    {
      "label": "TiDB 7.5",
      "id": "tidb"
    },
    {
      "label": "Oracle 19c",
      "id": "oracle"
    },
    {
      "label": "MongoDB 6",
      "id": "mongodb"
    },
    {
      "label": "Redis 7",
      "id": "redis"
    },
    {
      "label": "ClickHouse",
      "id": "clickhouse"
    },
    {
      "label": "Snowflake",
      "id": "snowflake"
    },
    {
      "label": "Google BigQuery",
      "id": "bigquery"
    },
    {
      "label": "Amazon DynamoDB",
      "id": "dynamodb"
    },
    {
      "label": "Databricks SQL",
      "id": "databricks"
    },
    {
      "label": "OceanBase 4.2 (MySQL 模式)",
      "id": "oceanbase"
    },
    {
      "label": "OceanBase Oracle 模式",
      "id": ""
    },
    {
      "label": "StarRocks 3.3",
      "id": "starrocks"
    },
    {
      "label": "Doris 2.1",
      "id": "doris"
    },
    {
      "label": "SelectDB",
      "id": "doris"
    },
    {
      "label": "CockroachDB 25.2 (PostgreSQL 协议)",
      "id": "cockroachdb"
    },
    {
      "label": "Redshift Serverless (PostgreSQL 8.0.2)",
      "id": "redshift"
    },
    {
      "label": "Microsoft SQL Server 2022",
      "id": "mssql"
    },
    {
      "label": "Azure SQL Database",
      "id": "mssql"
    },
    {
      "label": "MySQL Server",
      "id": "mysql"
    },
    {
      "label": "PostgreSQL Server",
      "id": "postgres"
    },
    {
      "label": "ClickHouse Cloud",
      "id": "clickhouse"
    },
    {
      "label": "ClickHouse (MySQL 兼容端口)",
      "id": "clickhouse"
    },
    {
      "label": "Snowflake (AWS us-east-1)",
      "id": "snowflake"
    },
    {
      "label": "Trino 470",
      "id": "trino"
    },
    {
      "label": "Trino (PostgreSQL connector)",
      "id": "trino"
    },
    {
      "label": "Starburst Galaxy",
      "id": "trino"
    },
    {
      "label": "Apache Hive 4.0",
      "id": "hive"
    },
    {
      "label": "Google Cloud Spanner",
      "id": "spanner"
    },
    {
      "label": "mysql",
      "id": "mysql"
    },
    {
      "label": "MySQL",
      "id": "mysql"
    },
    {
      "label": "polardb",
      "id": "polardb"
    },
    {
      "label": "PolarDB",
      "id": "polardb"
    },
    {
      "label": "aurora",
      "id": "aurora"
    },
    {
      "label": "Aurora MySQL",
      "id": "aurora"
    },
    {
      "label": "tidb",
      "id": "tidb"
    },
    {
      "label": "TiDB",
      "id": "tidb"
    },
    {
      "label": "mariadb",
      "id": "mariadb"
    },
    {
      "label": "MariaDB",
      "id": "mariadb"
    },
    {
      "label": "oceanbase",
      "id": "oceanbase"
    },
    {
      "label": "OceanBase",
      "id": "oceanbase"
    },
    {
      "label": "starrocks",
      "id": "starrocks"
    },
    {
      "label": "StarRocks",
      "id": "starrocks"
    },
    {
      "label": "doris",
      "id": "doris"
    },
    {
      "label": "Apache Doris",
      "id": "doris"
    },
    {
      "label": "postgres",
      "id": "postgres"
    },
    {
      "label": "PostgreSQL",
      "id": "postgres"
    },
    {
      "label": "cockroachdb",
      "id": "cockroachdb"
    },
    {
      "label": "CockroachDB",
      "id": "cockroachdb"
    },
    {
      "label": "redshift",
      "id": "redshift"
    },
    {
      "label": "Amazon Redshift",
      "id": "redshift"
    },
    {
      "label": "dws",
      "id": "dws"
    },
    {
      "label": "GaussDB (DWS)",
      "id": "dws"
    },
    {
      "label": "oracle",
      "id": "oracle"
    },
    {
      "label": "Oracle",
      "id": "oracle"
    },
    {
      "label": "mssql",
      "id": "mssql"
    },
    {
      "label": "SQL Server",
      "id": "mssql"
    },
    {
      "label": "clickhouse",
      "id": "clickhouse"
    },
    {
      "label": "ClickHouse",
      "id": "clickhouse"
    },
    {
      "label": "snowflake",
      "id": "snowflake"
    },
    {
      "label": "Snowflake",
      "id": "snowflake"
    },
    {
      "label": "trino",
      "id": "trino"
    },
    {
      "label": "Trino",
      "id": "trino"
    },
    {
      "label": "hive",
      "id": "hive"
    },
    {
      "label": "Hive",
      "id": "hive"
    },
    {
      "label": "spanner",
      "id": "spanner"
    },
    {
      "label": "Cloud Spanner",
      "id": "spanner"
    },
    {
      "label": "bigquery",
      "id": "bigquery"
    },
    {
      "label": "BigQuery",
      "id": "bigquery"
    },
    {
      "label": "mongodb",
      "id": "mongodb"
    },
    {
      "label": "MongoDB",
      "id": "mongodb"
    },
    {
      "label": "redis",
      "id": "redis"
    },
    {
      "label": "Redis",
      "id": "redis"
    },
    {
      "label": "elasticsearch",
      "id": "elasticsearch"
    },
    {
      "label": "Elasticsearch",
      "id": "elasticsearch"
    },
    {
      "label": "cassandra",
      "id": "cassandra"
    },
    {
      "label": "Cassandra",
      "id": "cassandra"
    },
    {
      "label": "cosmosdb",
      "id": "cosmosdb"
    },
    {
      "label": "Azure Cosmos DB",
      "id": "cosmosdb"
    },
    {
      "label": "polardb-postgres",
      "id": "polardb-postgres"
    },
    {
      "label": "dynamodb",
      "id": "dynamodb"
    },
    {
      "label": "DynamoDB",
      "id": "dynamodb"
    },
    {
      "label": "databricks",
      "id": "databricks"
    },
    {
      "label": "Databricks",
      "id": "databricks"
    }
  ]
}
