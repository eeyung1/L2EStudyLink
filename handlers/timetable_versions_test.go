package handlers

import (
	"database/sql"
	"fmt"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/stdlib"
)

const fridayBlock = `{"id":700,"day_of_week":4,"start_time":"09:00","end_time":"10:00","activity":"Physics","goal":"Read"}`

func versionRequest(t *testing.T, db *sql.DB, user int64, method, path, body string, status int) {
	t.Helper()
	r := gin.New()
	r.Use(func(c *gin.Context) {
		c.Set("db", db)
		c.Set("user_id", user)
	})
	r.POST("/blocks", AddTimeBlock)
	r.DELETE("/blocks/:id", DeleteTimeBlock)
	out := httptest.NewRecorder()
	r.ServeHTTP(out, httptest.NewRequest(method, path, strings.NewReader(body)))
	if out.Code != status {
		t.Fatalf("%s %s: %d %s", method, path, out.Code, out.Body.String())
	}
}

func versionFixture(t *testing.T) *sql.DB {
	t.Helper()
	db := timetableTestDB(t, false)
	var schema string
	if err := db.QueryRow("SELECT current_schema()").Scan(&schema); err != nil {
		t.Fatal(err)
	}
	// The fixture pool pins one connection. Use the production driver with
	// the same private search_path on every concurrent connection.
	cfg, err := pgx.ParseConfig(os.Getenv("TEST_DATABASE_URL"))
	if err != nil {
		t.Fatal("invalid test configuration")
	}
	cfg.RuntimeParams["search_path"] = schema
	cfg.DefaultQueryExecMode = pgx.QueryExecModeSimpleProtocol
	pool := stdlib.OpenDB(*cfg)
	t.Cleanup(func() { pool.Close() })
	db = pool
	if _, err := db.Exec(`INSERT INTO users(name,email,password_hash)
		VALUES ('A','one@example.test','test'), ('B','two@example.test','test')`); err != nil {
		t.Fatal(err)
	}
	versionRequest(t, db, 1, "POST", "/blocks", fridayBlock, 201)
	return db
}

func checkVersion(t *testing.T, db *sql.DB, query string) {
	t.Helper()
	var ok bool
	if err := db.QueryRow(query).Scan(&ok); err != nil || !ok {
		t.Fatalf("failed (%v): %s", err, query)
	}
}

func TestTimetableVersionWritesOccurrences(t *testing.T) {
	db := versionFixture(t)
	ctx := t.Context()
	const first, second = "2099-01-02", "2099-01-09"
	last := func() time.Time {
		t.Helper()
		var at time.Time
		if err := db.QueryRow("SELECT max(effective_from) FROM timetable_versions").Scan(&at); err != nil {
			t.Fatal(err)
		}
		return at
	}
	read := func(user int64, original string, at time.Time, kind, scheduled, end string) {
		t.Helper()
		tx, err := db.Begin()
		if err != nil {
			t.Fatal(err)
		}
		defer tx.Rollback()
		occ, err := timetableOccurrenceAt(ctx, tx, user, 1, original, at)
		if kind == "" && err == sql.ErrNoRows {
			return
		}
		if err != nil || occ.kind != kind || occ.scheduled != scheduled || occ.end != end {
			t.Fatalf("%s: got %+v %v, want %s %s %s", original, occ, err, kind, scheduled, end)
		}
	}
	initial := last()
	read(1, first, initial.Add(-time.Microsecond), "", "", "")
	read(1, "2000-01-07", initial, "", "", "")
	read(1, "2099-01-03", initial, "", "", "")
	read(2, first, initial, "", "", "")
	next := TimeBlock{DayOfWeek: 4, StartTime: "09:00", EndTime: "10:15", Activity: "Physics", Goal: "Review"}
	for range 2 {
		if err := editTimetableRule(ctx, db, 1, 1, next); err != nil {
			t.Fatal(err)
		}
	}
	edited := last()
	next.EndTime = "10:45"
	for range 2 {
		if err := changeTimetableOccurrence(ctx, db, 1, 1, first, first, &next); err != nil {
			t.Fatal(err)
		}
	}
	changed := last()
	next.EndTime = "11:30"
	for range 2 {
		if err := changeTimetableOccurrence(ctx, db, 1, 1, first, "2099-01-03", &next); err != nil {
			t.Fatal(err)
		}
		next.EndTime = "11:30:00"
	}
	moved := last()
	read(1, second, moved, "rule", second, "10:15:00")
	for _, date := range []string{first, second} {
		for range 2 {
			if err := changeTimetableOccurrence(ctx, db, 1, 1, date, "", nil); err != nil {
				t.Fatal(err)
			}
		}
	}
	cancelled := last()
	read(1, first, cancelled, "cancelled", "2099-01-03", "11:30:00")
	read(1, second, cancelled, "cancelled", second, "10:15:00")
	checkVersion(t, db, `SELECT count(*)=6 AND count(DISTINCT original_date)=2
		AND bool_and(day_of_week=CASE WHEN scheduled_date='2099-01-03' THEN 5 ELSE 4 END)
		FROM timetable_versions`)
	checkVersion(t, db, `SELECT end_time='10:15' AND goal='Review' FROM timetable WHERE id=1`)
	versionRequest(t, db, 1, "DELETE", "/blocks/1", "", 200)
	read(1, first, last(), "", "", "")
	read(1, first, initial, "rule", first, "10:00:00")
	read(1, first, edited, "rule", first, "10:15:00")
	read(1, first, changed, "changed", first, "10:45:00")
	read(1, first, moved, "moved", "2099-01-03", "11:30:00")
	if err := changeTimetableOccurrence(ctx, db, 1, 1, first, first, &next); err == nil {
		t.Fatal("deleted block accepted an edit")
	}
}

func TestTimetableVersionWritesOwnershipAndRetention(t *testing.T) {
	db := versionFixture(t)
	ctx := t.Context()
	next := TimeBlock{DayOfWeek: 4, StartTime: "08:00", EndTime: "09:00", Activity: "Practice"}
	if err := editTimetableRule(ctx, db, 2, 1, next); err != sql.ErrNoRows {
		t.Fatalf("foreign edit: %v", err)
	}
	if err := changeTimetableOccurrence(ctx, db, 2, 1, "2099-01-02", "", nil); err != sql.ErrNoRows {
		t.Fatalf("foreign cancellation: %v", err)
	}
	if err := changeTimetableOccurrence(ctx, db, 1, 1, "2099-01-02", "2000-01-08", &next); err == nil {
		t.Fatal("move invented a plan before observation")
	}
	for _, date := range []string{"2000-01-07", "2099-01-03", "2099-02-30"} {
		if err := changeTimetableOccurrence(ctx, db, 1, 1, date, date, &next); err == nil {
			t.Fatalf("accepted invalid occurrence %s", date)
		}
	}
	versionRequest(t, db, 2, "DELETE", "/blocks/1", "", 404)
	checkVersion(t, db, `SELECT count(*)=1 AND bool_and(kind='rule' AND rule_id=1 AND user_id=1) FROM timetable_versions`)
	if _, err := db.Exec(`INSERT INTO activity_logs(user_id,timetable_id,activity_name,summary,log_date)
		VALUES (1,1,'Original','Linked','2099-01-02'),(1,NULL,'Older','Detached','2099-01-09');
		UPDATE timetable SET goal=NULL, activity='Review', end_time='10:45' WHERE id=1`); err != nil {
		t.Fatal(err)
	}
	versionRequest(t, db, 1, "DELETE", "/blocks/1", "", 200)
	versionRequest(t, db, 1, "DELETE", "/blocks/1", "", 404)
	versionRequest(t, db, 1, "POST", "/blocks", fridayBlock, 201)
	checkVersion(t, db, `SELECT count(*)=3 AND count(DISTINCT rule_id)=2 AND count(original_date)=0 FROM timetable_versions`)
	checkVersion(t, db, `SELECT user_id=1 AND rule_id=1 AND goal IS NULL AND activity='Review' AND day_of_week=4
		AND start_time='09:00' AND end_time='10:45' AND timezone='Africa/Lagos' FROM timetable_versions WHERE kind='deleted'`)
	checkVersion(t, db, `SELECT count(*)=2 AND count(timetable_id)=0 AND bool_and((activity_name,summary)
		IN (('Original','Linked'),('Older','Detached'))) FROM activity_logs`)
}

func TestTimetableVersionWritesRollback(t *testing.T) {
	db := versionFixture(t)
	if _, err := db.Exec(`ALTER TABLE timetable DISABLE TRIGGER capture_timetable_rule;
		INSERT INTO activity_logs(user_id,timetable_id,summary,log_date) VALUES (1,1,'Keep','2099-01-02');
		ALTER TABLE timetable_versions ADD CONSTRAINT fail_writes CHECK (false) NOT VALID`); err != nil {
		t.Fatal(err)
	}
	versionRequest(t, db, 1, "POST", "/blocks", fridayBlock, 500)
	if _, err := db.Exec("ALTER TABLE timetable ENABLE TRIGGER capture_timetable_rule"); err != nil {
		t.Fatal(err)
	}
	versionRequest(t, db, 1, "POST", "/blocks", fridayBlock, 500)
	if err := editTimetableRule(t.Context(), db, 1, 1, TimeBlock{StartTime: "08:00", EndTime: "09:00", Activity: "New"}); err == nil {
		t.Fatal("edit succeeded despite history failure")
	}
	versionRequest(t, db, 1, "DELETE", "/blocks/1", "", 500)
	checkVersion(t, db, `SELECT count(*)=1 AND min(activity)='Physics' FROM timetable`)
	checkVersion(t, db, `SELECT count(*)=1 FROM timetable_rules`)
	checkVersion(t, db, `SELECT count(*)=1 FROM timetable_versions`)
	checkVersion(t, db, `SELECT timetable_id=1 AND summary='Keep' FROM activity_logs`)
}

func TestTimetableVersionWritesConcurrent(t *testing.T) {
	db := versionFixture(t)
	const n = 8
	start := make(chan struct{})
	done := make(chan error, n)
	for i := range n {
		go func() {
			<-start
			next := TimeBlock{StartTime: "09:00", EndTime: "10:30", Activity: fmt.Sprintf("Task %d", i)}
			done <- changeTimetableOccurrence(t.Context(), db, 1, 1, "2099-01-02", "2099-01-03", &next)
		}()
	}
	close(start)
	for range n {
		if err := <-done; err != nil {
			t.Error(err)
		}
	}
	checkVersion(t, db, `SELECT count(DISTINCT activity)=8 AND count(*)=8 AND
		count(effective_to)=7 AND bool_and(effective_to IS NULL OR effective_to>effective_from)
		FROM timetable_version_intervals WHERE kind='moved'`)
}
