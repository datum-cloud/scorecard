CREATE TABLE results (
    key           TEXT    NOT NULL,
    week_start    TEXT    NOT NULL,
    value         REAL    NOT NULL,
    numerator     REAL    NOT NULL,
    denominator   REAL    NOT NULL,
    partial       INTEGER NOT NULL,
    note          TEXT    NOT NULL,
    query         TEXT    NOT NULL,
    query_version INTEGER NOT NULL,
    pulled_at     TEXT    NOT NULL,
    PRIMARY KEY (key, week_start)
);

CREATE INDEX results_week_start ON results (week_start, key);
