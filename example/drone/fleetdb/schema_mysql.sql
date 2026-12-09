-- ドローンのフリートの DB 版（MySQL 8.0）。fleetdb.Store が読む。
-- gqllite は DDL を実行しない。マイグレーションはアプリ側の責務（このファイルはテストとサンプルのためのもの）。
-- 並び順をメモリの実装（Go のバイト順の比較）と揃えるため、名前と ID は utf8mb4_bin で比べる。

DROP TABLE IF EXISTS fleet_flights;
DROP TABLE IF EXISTS fleet_diagnostics;
DROP TABLE IF EXISTS fleet_snapshots;
DROP TABLE IF EXISTS fleet_drones;

CREATE TABLE fleet_drones (
  tenant_id        VARCHAR(64)  NOT NULL,
  id               VARCHAR(64)  COLLATE utf8mb4_bin NOT NULL,
  name             VARCHAR(255) COLLATE utf8mb4_bin NOT NULL,
  model            VARCHAR(64)  NOT NULL,
  serial_number    VARCHAR(64)  NOT NULL,
  maintenance_note TEXT         NOT NULL,
  PRIMARY KEY (tenant_id, id),
  KEY fleet_drones_order (tenant_id, name, id)
);

CREATE TABLE fleet_snapshots (
  tenant_id   VARCHAR(64) NOT NULL,
  drone_id    VARCHAR(64) COLLATE utf8mb4_bin NOT NULL,
  version     BIGINT      NOT NULL,
  captured_at DATETIME(6) NOT NULL,
  observed_at DATETIME(6) NOT NULL,
  battery_pct INT         NOT NULL,
  mode        VARCHAR(16) NOT NULL,
  lat         DOUBLE      NOT NULL,
  lng         DOUBLE      NOT NULL,
  altitude_m  DOUBLE      NOT NULL,
  PRIMARY KEY (tenant_id, drone_id, version)
);

CREATE TABLE fleet_diagnostics (
  tenant_id     VARCHAR(64) NOT NULL,
  drone_id      VARCHAR(64) COLLATE utf8mb4_bin NOT NULL,
  version       BIGINT      NOT NULL,
  motor_temps_c TEXT        NOT NULL, -- JSON の配列
  error_codes   TEXT        NOT NULL, -- JSON の配列
  PRIMARY KEY (tenant_id, drone_id, version)
);

CREATE TABLE fleet_flights (
  tenant_id  VARCHAR(64) NOT NULL,
  id         VARCHAR(64) COLLATE utf8mb4_bin NOT NULL,
  drone_id   VARCHAR(64) COLLATE utf8mb4_bin NOT NULL,
  started_at DATETIME(6) NOT NULL,
  distance_m INT         NOT NULL,
  PRIMARY KEY (tenant_id, id),
  KEY fleet_flights_order (tenant_id, drone_id, started_at, id)
);
