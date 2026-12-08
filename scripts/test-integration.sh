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
#   - heavy(#303 实跑核对):
#     - OceanBase 和别的容器一起启动时 I/O 慢,磁盘故障探测会把数据盘判成挂起(之后写入报 4392 disk is hung),
#       过一阵自己恢复:等它回到 NORMAL 再跑,并把告警容忍时间放宽到 60s。
#     - Doris / StarRocks 的 BE 先报 Alive、过一会才上报磁盘;没上报前建表报 Failed to find enough backend:
#       等到 BE 报出磁盘容量才算就绪。
#     - StarRocks 的 FE 要求 meta 目录所在磁盘剩余 5GB 以上,不够时 FE 反复起不来(日志 less than 5GB)。
#     - StarRocks 的 FE 默认要求 BE 留 200GB / 100GB 空闲、BE 磁盘用到 95% 就拒绝建表(报 backends without enough
#       disk space / create tablet empty store limit):compose 里去掉保留量,百分比放到 98% / 99%。
#     - 自定义函数用例要的 jar 在 StarRocks 容器里就地编(它带 JDK)、起 HTTP 服务给它自己用,再拷进 Doris。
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
# BE 存活且已上报磁盘(TotalCapacity 不是 0)
backends_alive() {
  local out; out="$(dc exec -T "$1" mysql -h127.0.0.1 -P9030 -uroot -e 'SHOW BACKENDS\G')" || return 1
  grep 'Alive: true' <<<"$out" >/dev/null && grep -E '^ *TotalCapacity: [1-9]' <<<"$out" >/dev/null
}
ob_sys() { dc exec -T oceanbase obclient -h127.1 -uroot@sys -P2881 -A -N -e "$1"; }
ob_disk_normal() { ob_sys 'SELECT DATA_DISK_HEALTH_STATUS FROM oceanbase.GV$OB_SERVERS' | grep NORMAL >/dev/null; }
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
  ob_sys "ALTER SYSTEM SET data_storage_warning_tolerance_time = '60s'" >/dev/null
  wait_for oceanbase "$HW" ob_disk_normal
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

if [ "$HEAVY" = 1 ]; then
  log "初始化:自定义函数用的 jar(StarRocks 走 HTTP,Doris 走本地文件)"
  dc exec -T starrocks bash -c 'mkdir -p /tmp/jar/x && cd /tmp/jar &&
    echo "package x; public class Y { public Integer evaluate(Integer a) { return a; } }" > x/Y.java &&
    javac --release 8 x/Y.java 2>/dev/null && jar cf u.jar x/Y.class &&
    { pgrep -f "http.server 18080" >/dev/null || (nohup python3 -m http.server 18080 >/dev/null 2>&1 &); }'
  JAR_TMP="$(mktemp)"
  dc cp starrocks:/tmp/jar/u.jar "$JAR_TMP"
  dc cp "$JAR_TMP" doris:/tmp/u.jar
  rm -f "$JAR_TMP"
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
