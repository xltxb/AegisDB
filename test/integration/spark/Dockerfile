# Databricks 的本地替身(ADR 0041):Spark Thrift Server,带 Delta 的两个 jar
FROM apache/spark:3.5.3
USER root
ADD https://repo1.maven.org/maven2/io/delta/delta-spark_2.12/3.2.1/delta-spark_2.12-3.2.1.jar /opt/delta/
ADD https://repo1.maven.org/maven2/io/delta/delta-storage/3.2.1/delta-storage-3.2.1.jar /opt/delta/
RUN chmod -R a+r /opt/delta
USER spark
