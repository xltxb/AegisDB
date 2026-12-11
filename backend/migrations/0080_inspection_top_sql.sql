-- 0080: 巡检报告结构化存下 Top SQL(#456,慢查询周报用)。这次巡检抹过字面量的 Top SQL,JSON 数组;外部推来的报告为空。
ALTER TABLE tbl_inspection_report ADD COLUMN top_sql MEDIUMTEXT NULL;
