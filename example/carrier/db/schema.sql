-- Carrier サンプルのテーブル（MySQL 8.0）。gqllite は DDL を実行しない。マイグレーションはアプリ側の責務。
-- すべてのテーブルに tenant_id を持たせ、行スコープ認可（WHERE tenant_id = ?）の対象にする。

DROP TABLE IF EXISTS pilots;
DROP TABLE IF EXISTS drones;
DROP TABLE IF EXISTS carriers;
DROP TABLE IF EXISTS models;

-- 機種マスタ：全テナント共通（tenant_id を持たない。gqllite では NewUnscopedTable で登録する）
CREATE TABLE models (
  code           VARCHAR(32)  NOT NULL PRIMARY KEY,
  name           VARCHAR(255) NOT NULL,
  max_payload_kg DOUBLE       NOT NULL
);

CREATE TABLE carriers (
  id                   BIGINT       NOT NULL AUTO_INCREMENT PRIMARY KEY,
  tenant_id            VARCHAR(64)  NOT NULL,
  name                 VARCHAR(255) NOT NULL,
  code                 VARCHAR(32)  NOT NULL,
  status               VARCHAR(32)  NOT NULL,
  battery_pct          INT          NOT NULL,
  lat                  DOUBLE       NOT NULL,
  lng                  DOUBLE       NOT NULL,
  created_at           DATETIME(6)  NOT NULL,
  model_code           VARCHAR(32)  NOT NULL,
  mounted_drone_id     BIGINT       NULL,
  internal_secret_code VARCHAR(64)  NULL,
  KEY idx_carriers_tenant_created (tenant_id, created_at, id)
);

CREATE TABLE drones (
  id         BIGINT       NOT NULL AUTO_INCREMENT PRIMARY KEY,
  tenant_id  VARCHAR(64)  NOT NULL,
  carrier_id BIGINT       NOT NULL,
  name       VARCHAR(255) NOT NULL,
  battery    INT          NOT NULL,
  created_at DATETIME(6)  NOT NULL,
  KEY idx_drones_tenant_carrier_created (tenant_id, carrier_id, created_at, id)
);

CREATE TABLE pilots (
  id         BIGINT       NOT NULL AUTO_INCREMENT PRIMARY KEY,
  tenant_id  VARCHAR(64)  NOT NULL,
  carrier_id BIGINT       NOT NULL,
  name       VARCHAR(255) NOT NULL,
  license    VARCHAR(64)  NULL,
  assigned_type VARCHAR(16) NULL,
  assigned_id   BIGINT      NULL,
  KEY idx_pilots_tenant_carrier (tenant_id, carrier_id, id)
);
