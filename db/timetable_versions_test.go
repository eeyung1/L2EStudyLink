package db

import (
	"database/sql"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/stdlib"
)

func versionDatabase(t *testing.T) *sql.DB {
	t.Helper()
	dsn := os.Getenv("TEST_DATABASE_URL")
	if dsn == "" {
		t.Fatal("TEST_DATABASE_URL must point to a disposable PostgreSQL database")
	}
	config, err := pgx.ParseConfig(dsn)
	if err != nil {
		t.Fatal("invalid TEST_DATABASE_URL")
	}
	name := fmt.Sprintf("versions_test_%d", time.Now().UnixNano())
	config.RuntimeParams["search_path"] = name
	config.DefaultQueryExecMode = pgx.QueryExecModeSimpleProtocol
	database := stdlib.OpenDB(*config)
	t.Cleanup(func() { database.Close() })
	versionExec(t, database, "CREATE SCHEMA "+name)
	t.Cleanup(func() { versionExec(t, database, "DROP SCHEMA "+name+" CASCADE") })
	return database
}

func versionExec(t *testing.T, database *sql.DB, query string) {
	t.Helper()
	if _, err := database.Exec(query); err != nil {
		t.Fatal(err)
	}
}

func versionAssert(t *testing.T, database *sql.DB, query string) {
	t.Helper()
	var ok bool
	if err := database.QueryRow(query).Scan(&ok); err != nil || !ok {
		t.Fatalf("assertion failed (%v): %s", err, query)
	}
}

func versionSchema(t *testing.T, legacy bool) string {
	t.Helper()
	source, err := os.ReadFile("../schema.sql")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(source), timetableVersionSchema) {
		t.Fatal("schema.sql and migration differ")
	}
	if legacy {
		return strings.Replace(string(source), timetableVersionSchema, "", 1)
	}
	return string(source)
}

const versionFixture = `
INSERT INTO users (name,email,password_hash) VALUES ('A','a@example.test','test'),('B','b@example.test','test');
INSERT INTO timetable (user_id,day_of_week,start_time,end_time,activity,goal,created_at)
VALUES (1,5,'09:00','10:00','Reading','One chapter','2000-01-01'),
       (2,NULL,'12:00','13:00','Practice',NULL,'2000-01-01');
INSERT INTO activity_logs (user_id,timetable_id,activity_name,summary,log_date)
VALUES (1,1,'Original','Linked','2000-01-01'),(1,NULL,'Retired','Detached','2000-01-02');`

func TestTimetableVersionsMigration(t *testing.T) {
	database := versionDatabase(t)
	migrate := func() {
		t.Helper()
		if err := MigrateTimetableVersions(t.Context(), database); err != nil {
			t.Fatal(err)
		}
	}
	migrate()
	versionAssert(t, database, `SELECT to_regclass('timetable_rules') IS NULL`)
	versionExec(t, database, versionSchema(t, true)+versionFixture)
	// Force the final snapshot query to fail after installing the trigger.
	versionExec(t, database, `ALTER TABLE timetable RENAME COLUMN goal TO missing_goal`)
	var pgErr *pgconn.PgError
	if err := MigrateTimetableVersions(t.Context(), database); !errors.As(err, &pgErr) || pgErr.Code != "42703" {
		t.Fatalf("expected missing column, got %v", err)
	}
	versionAssert(t, database, `SELECT to_regclass('timetable_rules') IS NULL AND to_regclass('timetable_versions') IS NULL
        AND NOT EXISTS (SELECT FROM pg_trigger WHERE tgrelid='timetable'::regclass AND tgname='capture_timetable_rule')`)
	versionExec(t, database, `ALTER TABLE timetable RENAME COLUMN missing_goal TO goal;
        CREATE TABLE boundary AS SELECT clock_timestamp() AS earliest`)
	migrate()
	versionExec(t, database, `UPDATE timetable SET activity='Later edit' WHERE id=1`)
	migrate()
	versionAssert(t, database, `SELECT count(*)=2 AND bool_and(origin='observed' AND observed_from>=earliest
        AND effective_from=observed_from AND effective_to IS NULL AND kind='rule')
        FROM timetable_version_intervals JOIN timetable_rules USING(user_id,rule_id) CROSS JOIN boundary`)
	versionAssert(t, database, `SELECT activity='Reading' AND goal='One chapter' AND timezone='Africa/Lagos'
        AND day_of_week=5 AND start_time='09:00' AND end_time='10:00' FROM timetable_versions WHERE rule_id=1`)
	versionAssert(t, database, `SELECT day_of_week IS NULL AND goal IS NULL FROM timetable_versions WHERE rule_id=2`)
	versionAssert(t, database, `SELECT count(*)=2 AND bool_and((summary='Linked' AND timetable_id=1 AND activity_name='Original')
        OR (summary='Detached' AND timetable_id IS NULL AND activity_name='Retired')) FROM activity_logs`)
	versionExec(t, database, `INSERT INTO timetable(user_id,day_of_week,start_time,end_time,activity)
        VALUES (1,6,'10:00','11:00','New block')`)
	versionAssert(t, database, `SELECT origin='created' AND activity='New block' FROM timetable_rules
        JOIN timetable_versions USING(user_id,rule_id) WHERE rule_id=3`)
}

func TestTimetableVersionsIntervalsAndRetention(t *testing.T) {
	database := versionDatabase(t)
	versionExec(t, database, versionSchema(t, false)+versionFixture)
	versionExec(t, database, `
        INSERT INTO timetable_versions (user_id,rule_id,kind,original_date,scheduled_date,effective_from,
                                        day_of_week,start_time,end_time,activity)
        SELECT user_id,rule_id,k,d::date,s::date,observed_from + n * interval '1 second',dow,'10:00','11:00','Reading'
        FROM timetable_rules CROSS JOIN (VALUES
            ('changed','2099-01-02','2099-01-02',1,5),
            ('moved','2099-01-02','2099-01-03',2,6),
            ('cancelled','2099-01-09','2099-01-09',2,5),
            ('deleted',NULL,NULL,3,5)) AS e(k,d,s,n,dow)
        WHERE rule_id=1;
        DELETE FROM timetable WHERE id=1`)
	versionAssert(t, database, `SELECT count(*)=5 AND bool_and(CASE kind
        WHEN 'rule' THEN effective_to IS NOT DISTINCT FROM observed_from + interval '3 seconds'
        WHEN 'changed' THEN effective_to IS NOT DISTINCT FROM observed_from + interval '2 seconds'
        ELSE effective_to IS NULL END)
        FROM timetable_version_intervals JOIN timetable_rules USING(user_id,rule_id) WHERE rule_id=1`)
	versionAssert(t, database, `SELECT count(*)=2 AND count(timetable_id)=0 FROM activity_logs`)
	versionExec(t, database, `DELETE FROM users WHERE id=1`)
	versionAssert(t, database, `SELECT count(*)=1 AND min(user_id)=2 FROM timetable_versions`)
	versionAssert(t, database, `SELECT count(*)=1 AND min(user_id)=2 FROM timetable_rules`)
}

func TestTimetableVersionsGuards(t *testing.T) {
	database := versionDatabase(t)
	versionExec(t, database, versionSchema(t, false)+versionFixture)
	versionAssert(t, database, `SELECT count(*)=2 AND bool_and(relrowsecurity) FROM pg_class
        WHERE oid IN ('timetable_versions'::regclass,'timetable_rules'::regclass)`)
	versionAssert(t, database, `SELECT 'security_invoker=true'=ANY(reloptions) FROM pg_class
        WHERE oid='timetable_version_intervals'::regclass`)
	for _, tc := range []struct{ fields, code string }{
		{"2,'rule',NULL,NULL,observed_from,'Africa/Lagos'", "23503"},
		{"1,'rule',NULL,NULL,observed_from,'Africa/Lagos'", "23505"},
		{"1,'deleted',NULL,NULL,observed_from - interval '1 day','Africa/Lagos'", "23514"},
		{"1,'moved','2099-01-02','2099-01-02',observed_from,'Africa/Lagos'", "23514"},
		{"1,'changed','2099-01-02','2099-01-03',observed_from,'Africa/Lagos'", "23514"},
		{"1,'cancelled',NULL,'2099-01-03',observed_from,'Africa/Lagos'", "23514"},
		{"1,'rule',NULL,NULL,clock_timestamp(),'UTC'", "23514"},
	} {
		_, err := database.Exec(`INSERT INTO timetable_versions
            (user_id,kind,original_date,scheduled_date,effective_from,timezone,rule_id,start_time,end_time,activity)
            SELECT ` + tc.fields + `,rule_id,'10:00','11:00','Invalid' FROM timetable_rules WHERE rule_id=1`)
		var pgErr *pgconn.PgError
		if !errors.As(err, &pgErr) || pgErr.Code != tc.code {
			t.Fatalf("%s: %v, expected %s", tc.fields, err, tc.code)
		}
	}
}

func TestTimetableVersionsSQLite(t *testing.T) {
	script := `
import sqlite3
db=sqlite3.connect(':memory:')
db.execute('PRAGMA foreign_keys=ON')
schema=open('../schema.sqlite').read()
db.executescript(schema.split('-- Store UTC instants')[0])
db.executescript("""` + versionFixture + `""")
db.executescript(schema)
db.executescript(schema)
assert db.execute("SELECT origin,day_of_week FROM timetable_rules JOIN timetable_versions USING(user_id,rule_id) ORDER BY rule_id").fetchall()==[('observed',5),('observed',None)]
db.execute("INSERT INTO timetable(user_id,day_of_week,start_time,end_time,activity) VALUES(1,5,'10:00','11:00','New')")
assert db.execute("SELECT origin FROM timetable_rules WHERE rule_id=3").fetchone()==('created',)
insert="""INSERT INTO timetable_versions(user_id,rule_id,kind,original_date,scheduled_date,effective_from,start_time,end_time,activity)
          VALUES(?,1,?,?,?,?,'10:00','11:00','Reading')"""
first=db.execute('SELECT observed_from FROM timetable_rules WHERE rule_id=1').fetchone()[0]
later='2098-01-01T00:00:00.000Z'
day='2099-01-02'
for fields in [(1,'rule',None,None,first),(2,'rule',None,None,later),(1,'rule',None,None,'2000-01-01T00:00:00.000Z'),
               (1,'moved',day,day,later),(1,'changed',day,'2099-01-03',later),(1,'cancelled',day,None,later),
               (1,'cancelled','2099-02-30','2099-02-30',later)]:
    try: db.execute(insert,fields)
    except sqlite3.IntegrityError: pass
    else: raise AssertionError(fields)
db.execute(insert,(1,'moved',day,'2099-01-03',later))
db.execute(insert,(1,'deleted',None,None,later))
db.execute('DELETE FROM timetable WHERE id=1')
assert db.execute('SELECT count(*),count(timetable_id) FROM activity_logs').fetchone()==(2,0)
assert db.execute("SELECT effective_to FROM timetable_version_intervals WHERE rule_id=1 AND kind='rule'").fetchone()==(later,)
db.execute('DELETE FROM users WHERE id=1')
assert db.execute('SELECT user_id FROM timetable_versions').fetchall()==[(2,)]
`
	if out, err := exec.Command("python3", "-c", script).CombinedOutput(); err != nil {
		t.Fatalf("SQLite: %v %s", err, out)
	}
}
