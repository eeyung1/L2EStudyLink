package handlers

import (
	"context"
	"database/sql"
	"errors"
	"time"
)

// The creation trigger also covers direct imports. Confirm it captured this
// exact block before committing, including when the trigger has been disabled.
func createTimeBlock(ctx context.Context, db *sql.DB, owner int64, input TimeBlock) (int64, error) {
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return 0, err
	}
	defer tx.Rollback()

	var id int64
	err = tx.QueryRowContext(ctx, `
		INSERT INTO timetable (user_id, day_of_week, start_time, end_time, activity, goal)
		VALUES ($1,$2,$3,$4,$5,$6) RETURNING id`,
		owner, input.DayOfWeek, input.StartTime, input.EndTime, input.Activity, input.Goal).Scan(&id)
	if err != nil {
		return 0, err
	}
	err = tx.QueryRowContext(ctx, `
		SELECT v.rule_id FROM timetable_rules r JOIN timetable_versions v USING (user_id,rule_id)
		JOIN timetable t ON t.user_id=r.user_id AND t.id=r.rule_id
		WHERE r.user_id=$1 AND r.rule_id=$2 AND r.origin='created'
		  AND v.kind='rule' AND v.effective_from=r.observed_from
		  AND (v.day_of_week,v.start_time,v.end_time,v.activity,v.goal) IS NOT DISTINCT FROM
		      (t.day_of_week,t.start_time,t.end_time,t.activity,t.goal)`, owner, id).Scan(&id)
	if err != nil {
		return 0, err
	}
	return id, tx.Commit()
}

// Serialize all writers for a live rule. The second statement gets a fresh
// READ COMMITTED snapshot after any wait, even for edits on different dates.
func lockTimetableRule(ctx context.Context, tx *sql.Tx, owner, id int64) (time.Time, error) {
	var ruleID int64
	err := tx.QueryRowContext(ctx, `
		SELECT r.rule_id FROM timetable_rules r
		JOIN timetable t ON t.id=r.rule_id AND t.user_id=r.user_id
		WHERE r.user_id=$1 AND r.rule_id=$2 FOR UPDATE OF r,t`, owner, id).Scan(&ruleID)
	if err != nil {
		return time.Time{}, err
	}
	var at time.Time
	err = tx.QueryRowContext(ctx, `
		SELECT GREATEST(clock_timestamp(),max(effective_from) + interval '1 microsecond')
		FROM timetable_versions WHERE user_id=$1 AND rule_id=$2
		HAVING bool_or(kind='rule') AND NOT bool_or(kind='deleted')`, owner, ruleID).Scan(&at)
	return at, err
}

// editTimetableRule changes the recurring template. Replaying the current
// values leaves both the live row and the interval boundary unchanged.
func editTimetableRule(ctx context.Context, db *sql.DB, owner, id int64, next TimeBlock) error {
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	at, err := lockTimetableRule(ctx, tx, owner, id)
	if err != nil {
		return err
	}
	_, err = tx.ExecContext(ctx, `
		WITH edited AS (
			UPDATE timetable SET day_of_week=$3,start_time=$4,end_time=$5,activity=$6,goal=$7
			WHERE user_id=$1 AND id=$2 AND
			    (day_of_week,start_time,end_time,activity,goal) IS DISTINCT FROM ($3,$4,$5,$6,$7)
			RETURNING *
		)
		INSERT INTO timetable_versions (user_id,rule_id,kind,effective_from,
		    day_of_week,start_time,end_time,activity,goal)
		SELECT user_id,id,'rule',$8,day_of_week,start_time,end_time,activity,goal FROM edited`,
		owner, id, next.DayOfWeek, next.StartTime, next.EndTime, next.Activity, next.Goal, at)
	if err != nil {
		return err
	}
	return tx.Commit()
}

type timetableOccurrence struct {
	kind, scheduled, start, end, activity, observedDay string
	goal                                               *string
}

// Resolve one original Lagos date from evidence available at the requested
// instant. A deleted rule suppresses even an open exception. A later template
// must never supply a plan for a date before that template was observed.
func timetableOccurrenceAt(ctx context.Context, tx *sql.Tx, owner, id int64, original string, at time.Time) (timetableOccurrence, error) {
	var occ timetableOccurrence
	err := tx.QueryRowContext(ctx, `
		WITH active AS (
			SELECT v.*, (r.observed_from AT TIME ZONE v.timezone)::date AS observed_day
			FROM timetable_version_intervals v JOIN timetable_rules r USING(user_id,rule_id)
			WHERE user_id=$1 AND rule_id=$2 AND (original_date IS NULL OR original_date=$3::date)
			  AND effective_from <= $4 AND (effective_to IS NULL OR $4 < effective_to)
		)
		SELECT kind,to_char(coalesce(scheduled_date,$3::date),'YYYY-MM-DD'),
		       start_time::text,end_time::text,activity,goal,to_char(observed_day,'YYYY-MM-DD')
		FROM active WHERE EXISTS (SELECT FROM active WHERE kind='rule')
		  AND $3::date >= observed_day AND coalesce(scheduled_date,$3::date) >= observed_day
		  AND (original_date IS NOT NULL OR
		       (day_of_week=extract(isodow FROM $3::date)-1
		        AND $3::date >= (effective_from AT TIME ZONE timezone)::date))
		ORDER BY original_date NULLS LAST LIMIT 1`, owner, id, original, at).
		Scan(&occ.kind, &occ.scheduled, &occ.start, &occ.end, &occ.activity, &occ.goal, &occ.observedDay)
	return occ, err
}

// A replacement always names its destination explicitly. A nil replacement
// cancels the last known schedule without losing a prior move or its duration.
func changeTimetableOccurrence(ctx context.Context, db *sql.DB, owner, id int64, original, scheduled string, next *TimeBlock) error {
	if _, err := time.Parse(time.DateOnly, original); err != nil {
		return err
	}
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	at, err := lockTimetableRule(ctx, tx, owner, id)
	if err != nil {
		return err
	}
	occ, err := timetableOccurrenceAt(ctx, tx, owner, id, original, at)
	if err != nil {
		return err
	}
	kind := "cancelled"
	if next == nil {
		if scheduled != "" {
			return errors.New("cancellation cannot reschedule a block")
		}
		if occ.kind == kind {
			return nil
		}
	} else {
		if _, err := time.Parse(time.DateOnly, scheduled); err != nil {
			return err
		}
		if scheduled < occ.observedDay {
			return errors.New("destination precedes timetable observation")
		}
		kind = "changed"
		if scheduled != original {
			kind = "moved"
		}
		occ.scheduled, occ.start, occ.end = scheduled, next.StartTime, next.EndTime
		occ.activity, occ.goal = next.Activity, &next.Goal
	}
	// Compare typed wall times, so replaying 09:00 as 09:00:00 is a no-op.
	_, err = tx.ExecContext(ctx, `
		INSERT INTO timetable_versions (user_id,rule_id,original_date,scheduled_date,kind,
			effective_from,day_of_week,start_time,end_time,activity,goal)
		SELECT $1,$2,$3::date,$4::date,$5,$6,extract(isodow FROM $4::date)-1,$7,$8,$9,$10
		WHERE NOT EXISTS (
			SELECT FROM timetable_version_intervals WHERE user_id=$1 AND rule_id=$2
			  AND original_date=$3::date AND effective_to IS NULL
			  AND (scheduled_date,kind,start_time,end_time,activity,goal)
			      IS NOT DISTINCT FROM ($4::date,$5,$7,$8,$9,$10)
		)`, owner, id, original, occ.scheduled, kind, at, occ.start, occ.end, occ.activity, occ.goal)
	if err != nil {
		return err
	}
	return tx.Commit()
}
