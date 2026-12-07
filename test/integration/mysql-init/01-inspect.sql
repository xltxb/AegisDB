-- 巡检用例(backend/internal/gateway/inspect_test.go)要求会话账号叫 it
CREATE USER 'it'@'%' IDENTIFIED BY 'it';
GRANT ALL ON *.* TO 'it'@'%' WITH GRANT OPTION;
