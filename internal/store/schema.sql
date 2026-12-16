CREATE TABLE IF NOT EXISTS match_map (
  provider          TEXT NOT NULL,
  provider_match_id TEXT NOT NULL,
  match_id          TEXT NOT NULL,
  PRIMARY KEY (provider, provider_match_id)
);

-- Latest applied snapshot per provider per match.
CREATE TABLE IF NOT EXISTS snapshots (
  match_id    TEXT    NOT NULL,
  provider    TEXT    NOT NULL,
  seq         INTEGER NOT NULL,
  rev         INTEGER NOT NULL,
  status      TEXT    NOT NULL,
  innings     INTEGER NOT NULL,
  runs        INTEGER NOT NULL,
  wickets     INTEGER NOT NULL,
  overs       TEXT    NOT NULL,
  source_time TEXT,
  received_at TEXT    NOT NULL,
  PRIMARY KEY (match_id, provider)
);

-- One row per logical ball per provider, holding its newest applied revision.
CREATE TABLE IF NOT EXISTS commentary (
  match_id    TEXT    NOT NULL,
  provider    TEXT    NOT NULL,
  ball_id     TEXT    NOT NULL,
  seq         INTEGER NOT NULL,
  rev         INTEGER NOT NULL,
  innings     INTEGER NOT NULL,
  over_no     INTEGER NOT NULL,
  ball_no     INTEGER NOT NULL,
  text        TEXT    NOT NULL,
  source_time TEXT,
  received_at TEXT    NOT NULL,
  PRIMARY KEY (match_id, provider, ball_id)
);
CREATE INDEX IF NOT EXISTS commentary_by_seq ON commentary (match_id, provider, seq);

CREATE TABLE IF NOT EXISTS deliveries (
  provider    TEXT NOT NULL,
  delivery_id TEXT NOT NULL,
  received_at TEXT NOT NULL,
  PRIMARY KEY (provider, delivery_id)
);

INSERT OR IGNORE INTO match_map (provider, provider_match_id, match_id) VALUES
  ('provider-a', 'a-match-1001', 'match-1001'),
  ('provider-b', 'b-match-1001', 'match-1001');
