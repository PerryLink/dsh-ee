CREATE TABLE dsh_plugin_inventory (
  device_key VARCHAR(80) CHARACTER SET ascii COLLATE ascii_bin NOT NULL,
  name VARCHAR(214) CHARACTER SET ascii COLLATE ascii_bin NOT NULL,
  user_id BIGINT NOT NULL,
  token_id BIGINT NOT NULL,
  version VARCHAR(64) NOT NULL DEFAULT '',
  enabled TINYINT(1) NOT NULL DEFAULT 0,
  official TINYINT(1) NOT NULL DEFAULT 0,
  source_kind VARCHAR(16) NOT NULL DEFAULT '',
  reported_at DATETIME(3) NOT NULL,
  PRIMARY KEY (device_key, name),
  KEY idx_dsh_plugin_inventory_name (name, reported_at),
  KEY idx_dsh_plugin_inventory_reported (reported_at)
);
