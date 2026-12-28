CREATE TABLE IF NOT EXISTS model_settings (
        id INTEGER PRIMARY KEY CHECK(id=1),
        overrides TEXT NOT NULL CHECK(json_valid(overrides) AND json_type(overrides)='object')
     );
     INSERT OR IGNORE INTO model_settings(id,overrides) VALUES(1,'{}');
