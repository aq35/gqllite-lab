-- ドローンのフリートの DB 版（PostgreSQL 13 以上）。schema_mysql.sql と同じ構造。
-- gqllite は DDL を実行しない。マイグレーションはアプリ側の責務（このファイルはテストとサンプルのためのもの）。
-- 並び順をメモリの実装（Go のバイト順の比較）と揃えるため、名前と ID は COLLATE "C" で比べる。

DROP TABLE IF EXISTS fleet_flights;
DROP TABLE IF EXISTS fleet_diagnostics;
DROP TABLE IF EXISTS fleet_snapshots;
DROP TABLE IF EXISTS fleet_drones;

CREATE TABLE fleet_drones (
  tenant_id        VARCHAR(64)  NOT NULL,
  id               VARCHAR(64)  COLLATE "C" NOT NULL,
  name             VARCHAR(255) COLLATE "C" NOT NULL,
  model            VARCHAR(64)  NOT NULL,
  serial_number    VARCHAR(64)  NOT NULL,
  maintenance_note TEXT         NOT NULL,
  PRIMARY KEY (tenant_id, id)
);
CREATE INDEX fleet_drones_order ON fleet_drones (tenant_id, name, id);

CREATE TABLE fleet_snapshots (
  tenant_id   VARCHAR(64)      NOT NULL,
  drone_id    VARCHAR(64)      COLLATE "C" NOT NULL,
  version     BIGINT           NOT NULL,
  captured_at TIMESTAMP(6)     NOT NULL,
  observed_at TIMESTAMP(6)     NOT NULL,
  battery_pct INT              NOT NULL,
  mode        VARCHAR(16)      NOT NULL,
  lat         DOUBLE PRECISION NOT NULL,
  lng         DOUBLE PRECISION NOT NULL,
  altitude_m  DOUBLE PRECISION NOT NULL,
  PRIMARY KEY (tenant_id, drone_id, version)
);

CREATE TABLE fleet_diagnostics (
  tenant_id     VARCHAR(64) NOT NULL,
  drone_id      VARCHAR(64) COLLATE "C" NOT NULL,
  version       BIGINT      NOT NULL,
  motor_temps_c TEXT        NOT NULL,
  error_codes   TEXT        NOT NULL,
  PRIMARY KEY (tenant_id, drone_id, version)
);

CREATE TABLE fleet_flights (
  tenant_id  VARCHAR(64)  NOT NULL,
  id         VARCHAR(64)  COLLATE "C" NOT NULL,
  drone_id   VARCHAR(64)  COLLATE "C" NOT NULL,
  started_at TIMESTAMP(6) NOT NULL,
  distance_m INT          NOT NULL,
  PRIMARY KEY (tenant_id, id)
);
CREATE INDEX fleet_flights_order ON fleet_flights (tenant_id, drone_id, started_at, id);
