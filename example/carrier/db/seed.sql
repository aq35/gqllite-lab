-- テナント t1: キャリア 3 件、t2: キャリア 1 件（テナント分離の確認用）。
-- example/carrier/fixture の Rows() と同じ内容。

INSERT INTO models (code, name, max_payload_kg) VALUES
  ('M1', 'Heavy Lifter', 25.5),
  ('M2', 'Scout', 3.0);

INSERT INTO carriers (id, tenant_id, name, code, status, battery_pct, lat, lng, created_at, model_code, mounted_drone_id, internal_secret_code) VALUES
  (1, 't1', 'Alpha',   'AL-1', 'ACTIVE',      85, 35.68, 139.76, '2026-01-01 00:00:00.000000', 'M1', 11,   'SECRET-A'),
  (2, 't1', 'Bravo',   'BR-2', 'MAINTENANCE', 90, 35.69, 139.70, '2026-01-02 00:00:00.000000', 'M2', NULL, 'SECRET-B'),
  (3, 't1', 'Charlie', 'CH-3', 'ACTIVE',      25, 35.66, 139.73, '2026-01-02 00:00:00.000000', 'M1', 31,   NULL),
  (4, 't2', 'Other',   'OT-4', 'ACTIVE',      99, 34.69, 135.50, '2026-01-03 00:00:00.000000', 'M2', 41,   'SECRET-X');

INSERT INTO drones (id, tenant_id, carrier_id, name, battery, created_at) VALUES
  (11, 't1', 1, 'A-1', 90, '2026-02-01 00:00:00.000000'),
  (12, 't1', 1, 'A-2', 50, '2026-02-02 00:00:00.000000'),
  (13, 't1', 1, 'A-3', 20, '2026-02-03 00:00:00.000000'),
  (21, 't1', 2, 'B-1', 60, '2026-02-01 00:00:00.000000'),
  (31, 't1', 3, 'C-1', 50, '2026-02-01 00:00:00.000000'),
  (32, 't1', 3, 'C-2', 40, '2026-02-01 00:00:00.000000'),
  (41, 't2', 4, 'X-1', 30, '2026-02-01 00:00:00.000000');

INSERT INTO pilots (id, tenant_id, carrier_id, name, license, assigned_type, assigned_id) VALUES
  (101, 't1', 1, 'Pilot A1', 'L-001', 'CARRIER', 2),
  (102, 't1', 1, 'Pilot A2', NULL, 'DRONE', 12),
  (201, 't1', 2, 'Pilot B1', 'L-201', NULL, NULL),
  (401, 't2', 4, 'Pilot X1', 'L-401', 'DRONE', 41);
