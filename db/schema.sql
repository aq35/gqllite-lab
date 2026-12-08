-- gqllite サンプル用テーブル（MySQL 8.0）
-- すべてのテーブルに tenant_id を持たせ、行スコープ認可の対象にする。

DROP TABLE IF EXISTS pilots;
DROP TABLE IF EXISTS drones;
DROP TABLE IF EXISTS carriers;

CREATE TABLE carriers (
  id                   BIGINT       NOT NULL AUTO_INCREMENT PRIMARY KEY,
  tenant_id            VARCHAR(64)  NOT NULL,
  name                 VARCHAR(255) NOT NULL,
  status               VARCHAR(32)  NOT NULL,
  speed_kmh            DOUBLE       NOT NULL,
  created_at           DATETIME(6)  NOT NULL,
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
  KEY idx_pilots_tenant_carrier (tenant_id, carrier_id, id)
);
