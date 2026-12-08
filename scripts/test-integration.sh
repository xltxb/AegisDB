#!/usr/bin/env bash
# 一键起集成测试环境并跑后端全量测试(#299)。
#
#   scripts/test-integration.sh                 起环境 → 等就绪 → 初始化 → 跑 backend 全量 go test
#   scripts/test-integration.sh --heavy         连同 OceanBase / StarRocks / Doris / Oracle(各要几 GB 内存)
#   scripts/test-integration.sh --up-only       只起环境,不跑测试(之后 source test/integration/env.sh 自己跑)
#   scripts/test-integration.sh --down          停掉并删除整套容器
#   scripts/test-integration.sh -- -run Redis ./internal/gateway/
#                                               "--" 之后的参数原样交给 go test(默认 ./...)
#
# 环境变量:
#   AEGIS_IT_WAIT              每个服务等就绪的秒数上限(默认 300;--heavy 时重型服务 900)
#   AEGIS_IT_BIGQUERY_IMAGE    BigQuery 模拟器的镜像(拉不到 ghcr.io 时换成自己构建的)
#
# 处理过的坑:
#   - Hive 容器重启时残留的 PID 文件让它起不来;BigQuery 模拟器在被中断的运行之后内部状态会坏
#     (之后的请求一直重试)。这两个每次都重建。
#   - ES 磁盘用量过 90% 时不分配分片:compose 里关掉了磁盘水位检查。
#   - 宿主端口映射在容器服务没起来时也接受连接,所以端口探测在容器网络里做,不在宿主上做。
#   - pipefail 下 grep -q 提前退出会让上游收到 SIGPIPE、整条管道算失败:探测里的 grep 不用 -q。
set -euo pipefail

ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
COMPOSE_FILE="$ROOT/test/integration/compose.yml"
PROJECT=aegisdb-it
NET="${PROJECT}_default"
WAIT="${AEGIS_IT_WAIT:-300}"
HEAVY=0
UP_ONLY=0
GO_ARGS=()

while [ $# -gt 0 ]; do
  case "$1" in
    --heavy) HEAVY=1 ;;
    --up-only) UP_ONLY=1 ;;
    --down)
      docker compose -f "$COMPOSE_FILE" --profile heavy down -v --remove-orphans
      exit 0 ;;
    --) shift; GO_ARGS=("$@"); break ;;
    -h|--help) sed -n '2,20p' "$0"; exit 0 ;;
    *) echo "不认识的参数: $1(见 --help)" >&2; exit 2 ;;
  esac
  shift
done

dc() {
  if [ "$HEAVY" = 1 ]; then
    docker compose -f "$COMPOSE_FILE" --profile heavy "$@"
  else
    docker compose -f "$COMPOSE_FILE" "$@"
  fi
}

log() { printf '[it] %s\n' "$*"; }

# wait_for <名字> <秒数> <命令...>:反复执行命令直到成功;超时就打出容器日志的末尾并退出
wait_for() {
  local name="$1" limit="$2"; shift 2
  local start=$SECONDS
  until "$@" >/dev/null 2>&1; do
    if [ $((SECONDS - start)) -ge "$limit" ]; then
      log "$name 在 ${limit}s 内没有就绪,容器日志末尾:"
      dc logs --tail 40 "$name" >&2 || true
      exit 1
    fi
    sleep 3
  done
  log "$name 就绪($((SECONDS - start))s)"
}

# 在容器网络里探端口(宿主上的端口映射在服务没起来时也会接受连接)
probe() { docker run --rm --network "$NET" busybox:1.36 nc -z -w 2 "$1" "$2"; }
http_ok() { curl -fsS -o /dev/null --max-time 5 "$@"; }
trino_started() { curl -fsS --max-time 5 http://127.0.0.1:8080/v1/info | grep '"starting":false' >/dev/null; }
logs_have() { dc logs "$1" 2>/dev/null | grep "$2" >/dev/null; }
backends_alive() { dc exec -T "$1" mysql -h127.0.0.1 -P9030 -uroot -e 'SHOW BACKENDS\G' | grep 'Alive: true' >/dev/null; }
http_any() { [ "$(curl -s -o /dev/null -w '%{http_code}' --max-time 5 "$1")" != 000 ]; }

log "拉起服务(重建 hive 与 bigquery)"
dc rm -sf hive bigquery >/dev/null 2>&1 || true
dc up -d --build --remove-orphans
docker pull -q busybox:1.36 >/dev/null

# ---------------------------------------------------------------- 等就绪
wait_for postgres "$WAIT" probe postgres 5432
wait_for mysql "$WAIT" probe mysql 3306
wait_for mysql-replica "$WAIT" probe mysql-replica 3306
wait_for mariadb "$WAIT" probe mariadb 3306
wait_for tidb "$WAIT" probe tidb 4000
wait_for cockroach "$WAIT" probe cockroach 26257
wait_for mssql "$WAIT" dc exec -T mssql /opt/mssql-tools18/bin/sqlcmd -C -S localhost -U sa -P Aegis_Test1 -Q 'SELECT 1'
wait_for clickhouse "$WAIT" probe clickhouse 9000
wait_for mongo "$WAIT" dc exec -T mongo mongosh --quiet -u app -p apppw --authenticationDatabase aegis --eval 'db.runCommand({ping:1}).ok'
wait_for mongo-rs "$WAIT" probe mongo-rs 27018
wait_for redis "$WAIT" probe redis 6379
wait_for redis-inspect "$WAIT" probe redis-inspect 6379
wait_for elasticsearch "$WAIT" http_ok -u elastic:espw123 'http://127.0.0.1:9200/_cluster/health?wait_for_status=yellow&timeout=5s'
wait_for dynamodb "$WAIT" http_any http://127.0.0.1:8000
wait_for cassandra "$WAIT" dc exec -T cassandra cqlsh -u cassandra -p cassandra -e 'DESCRIBE KEYSPACES'
wait_for cosmos "$WAIT" http_any http://127.0.0.1:8081
wait_for trino "$WAIT" trino_started
wait_for hive "$WAIT" probe hive 10000
wait_for spanner "$WAIT" probe spanner 9010
wait_for bigquery "$WAIT" probe bigquery 9050
wait_for snowflake "$WAIT" probe snowflake 8085
wait_for spark "$WAIT" probe spark 10001

if [ "$HEAVY" = 1 ]; then
  HW="${AEGIS_IT_WAIT:-900}"
  wait_for oceanbase "$HW" logs_have oceanbase 'boot success'
  wait_for starrocks "$HW" backends_alive starrocks
  wait_for doris "$HW" backends_alive doris
  wait_for oracle "$HW" logs_have oracle 'DATABASE IS READY TO USE'
fi

# ---------------------------------------------------------------- 初始化
log "初始化:Cassandra keyspace、Mongo 副本集"
dc exec -T cassandra cqlsh -u cassandra -p cassandra -e \
  "CREATE KEYSPACE IF NOT EXISTS aegis WITH replication = {'class': 'SimpleStrategy', 'replication_factor': 1}"
dc exec -T mongo-rs mongosh --port 27018 --quiet --eval \
  'try { rs.status().ok } catch (e) { rs.initiate({_id: "rs0", members: [{_id: 0, host: "127.0.0.1:27018"}]}).ok }' >/dev/null
wait_for mongo-rs "$WAIT" dc exec -T mongo-rs mongosh --port 27018 --quiet --eval 'if (!db.hello().isWritablePrimary) quit(1)'

# 自定义函数的用例要一个 jar(类 x.Y,带 public Integer evaluate(Integer))。StarRocks 的容器自带 JDK,就地编;
# 它的 FE 从 http 地址下载。Doris 的容器只有 JRE,把同一个 jar 拷过去,FE 与 BE 读本机文件。
if [ "$HEAVY" = 1 ]; then
  log "初始化:StarRocks / Doris 的自定义函数 jar"
  dc exec -T starrocks bash -c 'mkdir -p /tmp/jar/x && cd /tmp/jar &&
    echo "package x; public class Y { public Integer evaluate(Integer a) { return a; } }" > x/Y.java &&
    javac --release 8 x/Y.java && jar cf u.jar x/Y.class && (nohup python3 -m http.server 18080 >/dev/null 2>&1 &)'
  jar_tmp="$(mktemp -d)"
  dc cp starrocks:/tmp/jar/u.jar "$jar_tmp/u.jar" >/dev/null
  dc exec -T doris mkdir -p /tmp/jar
  dc cp "$jar_tmp/u.jar" doris:/tmp/jar/u.jar >/dev/null
  rm -rf "$jar_tmp"
fi

log "环境已就绪"
if [ "$UP_ONLY" = 1 ]; then
  log "测试变量: source test/integration/env.sh$([ "$HEAVY" = 1 ] && echo '(先设 AEGIS_IT_HEAVY=1)')"
  exit 0
fi

# ---------------------------------------------------------------- 跑测试
export AEGIS_IT_HEAVY="$HEAVY"
# shellcheck source=../test/integration/env.sh
source "$ROOT/test/integration/env.sh"
[ ${#GO_ARGS[@]} -eq 0 ] && GO_ARGS=(-count=1 -timeout 60m ./...)
log "go test ${GO_ARGS[*]}"
cd "$ROOT/backend"
go test "${GO_ARGS[@]}"
