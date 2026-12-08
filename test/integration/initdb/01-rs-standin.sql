-- Redshift 的替身库(ADR 0033):普通字符串里反斜杠是转义符,与 Redshift 一致
CREATE DATABASE rs_standin;
ALTER DATABASE rs_standin SET standard_conforming_strings = off;
