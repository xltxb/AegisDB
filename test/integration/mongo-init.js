// 测试账号:认证库就是 aegis,要有它的 readWrite 与 dbAdmin(见 backend/internal/gateway/mongo_test.go)
db.getSiblingDB("aegis").createUser({
  user: "app",
  pwd: "apppw",
  roles: [{ role: "readWrite", db: "aegis" }, { role: "dbAdmin", db: "aegis" }],
});
