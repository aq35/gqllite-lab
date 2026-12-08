-- テナント t1: キャリア 3 件、t2: キャリア 1 件（テナント分離の確認用）

INSERT INTO carriers (id, tenant_id, name, status, speed_kmh, created_at, mounted_drone_id, internal_secret_code) VALUES
  (1, 't1', 'Alpha',   'ACTIVE',      120.5, '2026-01-01 00:00:00.000000', 11,   'SECRET-A'),
  (2, 't1', 'Bravo',   'MAINTENANCE',  80.0, '2026-01-02 00:00:00.000000', NULL, 'SECRET-B'),
  (3, 't1', 'Charlie', 'ACTIVE',      150.0, '2026-01-02 00:00:00.000000', 31,   NULL),
  (4, 't2', 'Other',   'ACTIVE',       99.0, '2026-01-03 00:00:00.000000', 41,   'SECRET-X');

INSERT INTO drones (id, tenant_id, carrier_id, name, battery, created_at) VALUES
  (11, 't1', 1, 'A-1', 90, '2026-02-01 00:00:00.000000'),
  (12, 't1', 1, 'A-2', 80, '2026-02-02 00:00:00.000000'),
  (13, 't1', 1, 'A-3', 70, '2026-02-03 00:00:00.000000'),
  (21, 't1', 2, 'B-1', 60, '2026-02-01 00:00:00.000000'),
  (31, 't1', 3, 'C-1', 50, '2026-02-01 00:00:00.000000'),
  (32, 't1', 3, 'C-2', 40, '2026-02-01 00:00:00.000000'),
  (41, 't2', 4, 'X-1', 30, '2026-02-01 00:00:00.000000');

INSERT INTO pilots (id, tenant_id, carrier_id, name, license) VALUES
  (101, 't1', 1, 'Pilot A1', 'L-001'),
  (102, 't1', 1, 'Pilot A2', NULL),
  (201, 't1', 2, 'Pilot B1', 'L-201'),
  (401, 't2', 4, 'Pilot X1', 'L-401');
