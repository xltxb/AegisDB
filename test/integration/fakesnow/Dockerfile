# Snowflake 的本地替身(ADR 0036):fakesnow 在 DuckDB 上模拟 Snowflake 的 REST 协议
FROM python:3.12-slim
RUN pip install --no-cache-dir 'fakesnow[server]==0.14.0'
EXPOSE 8085
CMD ["fakesnow", "-s", "--host", "0.0.0.0", "-p", "8085"]
