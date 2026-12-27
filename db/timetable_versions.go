package db

import (
	"context"
	"database/sql"
)

// MigrateTimetableVersions serializes startup and live writes while installing
// the capture trigger and observing existing rules. It never reads activity logs.
func MigrateTimetableVersions(ctx context.Context, database *sql.DB) error {
	tx, err := database.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	var present bool
	if err := tx.QueryRowContext(ctx, "SELECT to_regclass('timetable') IS NOT NULL").Scan(&present); err != nil || !present {
		return err
	}
	if _, err := tx.ExecContext(ctx, "LOCK TABLE timetable IN SHARE ROW EXCLUSIVE MODE"); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, timetableVersionSchema); err != nil {
		return err
	}
	return tx.Commit()
}

// Keep this PostgreSQL 15+ definition identical to schema.sql.
const timetableVersionSchema = `
-- A rule survives deletion of its live timetable row. History before
-- observed_from is unknown, even if the live row has an older created_at.
CREATE TABLE IF NOT EXISTS timetable_rules (
    rule_id INT PRIMARY KEY,
    user_id INT NOT NULL REFERENCES users(id) ON DELETE CASCADE,
    observed_from TIMESTAMPTZ NOT NULL DEFAULT clock_timestamp() CHECK (isfinite(observed_from)),
    origin TEXT NOT NULL CHECK (origin IN ('observed','created')),
    UNIQUE (user_id, rule_id)
);

CREATE TABLE IF NOT EXISTS timetable_versions (
    user_id INT NOT NULL,
    rule_id INT NOT NULL,
    original_date DATE CHECK (isfinite(original_date)),
    scheduled_date DATE CHECK (isfinite(scheduled_date)),
    kind TEXT NOT NULL,
    effective_from TIMESTAMPTZ NOT NULL DEFAULT clock_timestamp() CHECK (isfinite(effective_from)),
    day_of_week INT CHECK (day_of_week BETWEEN 0 AND 6),
    start_time TIME NOT NULL,
    end_time TIME NOT NULL,
    activity TEXT NOT NULL,
    goal TEXT,
    timezone TEXT NOT NULL DEFAULT 'Africa/Lagos' CHECK (timezone = 'Africa/Lagos'),
    FOREIGN KEY (user_id, rule_id) REFERENCES timetable_rules(user_id, rule_id) ON DELETE CASCADE,
    CHECK ((kind IN ('rule','deleted') AND original_date IS NULL AND scheduled_date IS NULL)
        OR (kind IN ('changed','moved','cancelled') AND original_date IS NOT NULL AND scheduled_date IS NOT NULL)),
    CHECK (kind <> 'changed' OR scheduled_date = original_date),
    CHECK (kind <> 'moved' OR scheduled_date <> original_date),
    UNIQUE NULLS NOT DISTINCT (user_id, rule_id, original_date, effective_from)
);

-- Each recurring rule and each dated exception has its own half-open intervals.
CREATE OR REPLACE VIEW timetable_version_intervals WITH (security_invoker = true) AS
SELECT v.*, lead(effective_from) OVER (
    PARTITION BY user_id, rule_id, original_date ORDER BY effective_from
) AS effective_to
FROM timetable_versions v;

ALTER TABLE timetable_rules ENABLE ROW LEVEL SECURITY;
ALTER TABLE timetable_versions ENABLE ROW LEVEL SECURITY;
REVOKE ALL ON timetable_rules, timetable_versions, timetable_version_intervals FROM PUBLIC;
DO $$ BEGIN
    IF EXISTS (SELECT 1 FROM pg_roles WHERE rolname='anon') THEN
        REVOKE ALL ON timetable_rules, timetable_versions, timetable_version_intervals FROM anon;
    END IF;
    IF EXISTS (SELECT 1 FROM pg_roles WHERE rolname='authenticated') THEN
        REVOKE ALL ON timetable_rules, timetable_versions, timetable_version_intervals FROM authenticated;
    END IF;
END $$;

CREATE OR REPLACE FUNCTION check_timetable_observation() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
    IF NEW.effective_from < (SELECT observed_from FROM timetable_rules
                             WHERE user_id=NEW.user_id AND rule_id=NEW.rule_id) THEN
        RAISE EXCEPTION 'Version precedes timetable observation' USING ERRCODE='23514';
    END IF;
    RETURN NEW;
END $$;
CREATE OR REPLACE TRIGGER check_timetable_observation
BEFORE INSERT OR UPDATE ON timetable_versions
FOR EACH ROW EXECUTE FUNCTION check_timetable_observation();

CREATE OR REPLACE FUNCTION capture_timetable_rule() RETURNS trigger LANGUAGE plpgsql AS $$
DECLARE
    boundary TIMESTAMPTZ;
BEGIN
    INSERT INTO timetable_rules (rule_id, user_id, origin)
    VALUES (NEW.id, NEW.user_id, 'created') RETURNING observed_from INTO boundary;
    INSERT INTO timetable_versions (user_id, rule_id, kind, effective_from,
                                    day_of_week, start_time, end_time, activity, goal)
    VALUES (NEW.user_id, NEW.id, 'rule', boundary,
            NEW.day_of_week, NEW.start_time, NEW.end_time, NEW.activity, NEW.goal);
    RETURN NEW;
END $$;
CREATE OR REPLACE TRIGGER capture_timetable_rule
AFTER INSERT ON timetable FOR EACH ROW EXECUTE FUNCTION capture_timetable_rule();

-- Only newly observed rules receive an initial snapshot, never a later edit.
WITH observed AS (
    INSERT INTO timetable_rules (rule_id, user_id, origin)
    SELECT id, user_id, 'observed' FROM timetable
    ON CONFLICT (rule_id) DO NOTHING
    RETURNING user_id, rule_id, observed_from
)
INSERT INTO timetable_versions (user_id, rule_id, kind, effective_from,
                                day_of_week, start_time, end_time, activity, goal)
SELECT t.user_id, t.id, 'rule', o.observed_from, t.day_of_week, t.start_time, t.end_time, t.activity, t.goal
FROM observed o JOIN timetable t ON t.id=o.rule_id AND t.user_id=o.user_id;
`
