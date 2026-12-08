-- 巡检用例(backend/internal/gateway/inspect_test.go):会话账号要叫 it;语句统计要 pg_stat_statements
CREATE ROLE it LOGIN SUPERUSER PASSWORD 'it';
\c postgres
CREATE EXTENSION IF NOT EXISTS pg_stat_statements;
