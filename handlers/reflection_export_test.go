package handlers

import (
	"crypto/sha256"
	"database/sql"
	"encoding/json"
	"fmt"
	"net/http/httptest"
	"os"
	"reflect"
	"strings"
	"testing"

	"L2EStudyLink/middleware"
	"github.com/gin-gonic/gin"
)

const (
	exportPath       = "/api/v1/reflections/export"
	exportQuery      = "?start=2026-11-29&end_exclusive=2026-12-06"
	exportTestSecret = "0123456789abcdef0123456789abcdef"
)

func exportExec(t *testing.T, db *sql.DB, query string) {
	t.Helper()
	if _, err := db.Exec(query); err != nil {
		t.Fatal(err)
	}
}

func exportDB(t *testing.T) *sql.DB {
	t.Helper()
	db := timetableTestDB(t, false)
	exportExec(t, db, `
        INSERT INTO users(id,name,email,password_hash) VALUES
        (1,'Alex','alex@example.invalid','test'), (2,'Blair','blair@example.invalid','test');
        INSERT INTO timetable(id,user_id,day_of_week,start_time,end_time,activity,goal) VALUES
        (17,1,1,'08:00','09:00','Current label','Current goal'),
        (18,1,2,'09:00','10:00','Current label','Current goal'),
        (19,2,3,'10:00','11:00','Other label','Other goal');`)
	return db
}

func exportRouter(t *testing.T, db *sql.DB, handler gin.HandlerFunc) *gin.Engine {
	t.Helper()
	t.Setenv("JWT_SECRET", "test-weekly-reflection-session-key")
	t.Setenv("L2E_REFLECTION_EXPORT_SECRET", exportTestSecret)
	router := gin.New()
	router.Use(func(c *gin.Context) { c.Set("db", db) }, middleware.AuthRequired)
	router.GET(exportPath, RequireReflectionWeek, RequireReflectionAccount, handler)
	router.GET("/api/v1/reflections", RequireReflectionAccount, GetReflections)
	return router
}

func exportRequest(t *testing.T, r *gin.Engine, owner int64, path, body string, want int) []byte {
	t.Helper()
	req := httptest.NewRequest("GET", path, strings.NewReader(body))
	if owner != 0 {
		req.Header.Set("Authorization", "Bearer "+reflectionTestToken(t, owner))
	}
	w := httptest.NewRecorder()
	r.ServeHTTP(w, req)
	if w.Code != want {
		t.Fatalf("response status %d, want %d", w.Code, want)
	}
	if owner != 0 && w.Header().Get("Cache-Control") != "private, no-store" {
		t.Fatal("missing private response policy")
	}
	if want != 200 && (strings.Contains(w.Body.String(), "reflections") || strings.Contains(w.Body.String(), "canary")) {
		t.Fatal("records returned on failure")
	}
	return w.Body.Bytes()
}

func TestWeeklyReflectionExportContract(t *testing.T) {
	// ChronicleRAG C1 4ed56ab, including the final newline.
	fixture, err := os.ReadFile("testdata/reflection_export/v1.json")
	if err != nil {
		t.Fatal(err)
	}
	if fmt.Sprintf("%x", sha256.Sum256(fixture)) != "7900772a33b30deeee3aa6e656b9fc1680c551c55216b4ed5a7b60dfc9ab0697" {
		t.Fatal("C1 fixture changed")
	}
	var examples struct {
		Valid map[string]any `json:"valid"`
	}
	if err := json.Unmarshal(fixture, &examples); err != nil {
		t.Fatal(err)
	}

	db := exportDB(t)
	r := exportRouter(t, db, func(c *gin.Context) {
		weeklyReflectionExport(c, func(id int64) string { return map[int64]string{1: "fiction-a", 2: "fiction-b"}[id] })
	})
	check := func(name string, owner int64) {
		t.Run(name, func(t *testing.T) {
			var got any
			data := exportRequest(t, r, owner, exportPath+exportQuery, "", 200)
			if err := json.Unmarshal(data, &got); err != nil {
				t.Fatal(err)
			}
			if !reflect.DeepEqual(got, examples.Valid[name]) {
				t.Fatalf("output differs from C1 valid.%s", name)
			}
		})
	}
	exportExec(t, db, `INSERT INTO activity_logs(id,user_id,log_date,summary) VALUES
        (97,1,'2026-11-28','Before'), (98,1,'2026-12-06','After'), (99,2,'2026-11-29','Other owner')`)
	check("empty", 1)
	exportExec(t, db, `INSERT INTO activity_logs(id,user_id,timetable_id,log_date,summary,completed,audio_url)
        VALUES (101,1,17,'2026-11-29','Built a model.',NULL,'/uploads/canary.webm')`)
	check("unknown_flag", 1)
	exportExec(t, db, `UPDATE activity_logs SET completed=true WHERE id=101;
        INSERT INTO activity_logs(id,user_id,timetable_id,log_date,summary,challenges,learnings,completed,activity_name)
        VALUES (103,1,NULL,'2026-12-05','Added windows.','','',true,'Detail work'),
               (102,1,18,'2026-11-29','Painted the model.','Uneven finish.','Mix first.',false,'Painting')`)
	exportExec(t, db, "SET default_transaction_read_only=on")
	check("week29", 1)
	check("replay", 1)
	exportExec(t, db, "SET default_transaction_read_only=off")
	legacy := exportRequest(t, r, 1, "/api/v1/reflections", "", 200)
	var history []any
	if json.Unmarshal(legacy, &history) != nil || len(history) != 5 || !strings.Contains(string(legacy), "/uploads/canary.webm") {
		t.Fatal("legacy full history changed")
	}
	exportExec(t, db, "UPDATE activity_logs SET learnings='Stir gently.' WHERE id=102")
	check("correction", 1)
	exportExec(t, db, "UPDATE activity_logs SET learnings='Mix first.' WHERE id=102; DELETE FROM timetable WHERE id=17")
	check("detached", 1)
	exportExec(t, db, `DELETE FROM activity_logs WHERE id IN (99,101);
        INSERT INTO activity_logs(id,user_id,log_date,summary,completed) VALUES(101,2,'2026-11-29','Sanded a wheel.',true)`)
	check("other_account", 2)
}

func TestWeeklyReflectionExportRequest(t *testing.T) {
	// A nil database makes any accidental call to the account guard fail.
	r := exportRouter(t, nil, GetWeeklyReflectionExport)
	for _, query := range []string{"", "?start=2026-11-29", "?end_exclusive=2026-12-06",
		exportQuery + "&start=2026-11-29", exportQuery + "&end_exclusive=2026-12-06",
		exportQuery + "&account=fiction-b", exportQuery + "&user_id=2", exportQuery + "&", exportQuery + "&bad=%ZZ",
		"?start=2026-11-30&end_exclusive=2026-12-07", "?start=2026-11-31&end_exclusive=2026-12-08",
		"?start=2026-11-29&end_exclusive=2026-12-05", "?start=2026-11-29&end_exclusive=2026-12-13",
		"?start=2026-11-29&end_exclusive=2026-11-22", "?start=2026-11-29&end_exclusive=2026-12-6",
		"?start=2026-11-29T00:00:00Z&end_exclusive=2026-12-06", "?start=0000-01-02&end_exclusive=0000-01-09"} {
		exportRequest(t, r, 1, exportPath+query, "", 400)
	}
	exportRequest(t, r, 1, exportPath+exportQuery, `{"account":"fiction-b"}`, 400)
	exportRequest(t, r, 0, exportPath+exportQuery, "", 401)
	req := httptest.NewRequest("GET", exportPath+exportQuery, strings.NewReader("x"))
	req.Header.Set("Authorization", "Bearer "+reflectionTestToken(t, 1))
	req.ContentLength = 0
	w := httptest.NewRecorder()
	r.ServeHTTP(w, req)
	if w.Code != 400 {
		t.Fatal("unexpected body accepted")
	}
}

func TestWeeklyReflectionExportSession(t *testing.T) {
	db := exportDB(t)
	exportExec(t, db, `INSERT INTO activity_logs(id,user_id,log_date,summary,timetable_id) VALUES
        (2,1,'2026-11-29','canary',19),(10,1,'2026-11-29',' Written  ',NULL),
        (3,2,'2026-11-29','second',19),(4,1,'2026-12-06','next week',NULL)`)
	r := exportRouter(t, db, GetWeeklyReflectionExport)
	read := func(owner int64, status int) string {
		return string(exportRequest(t, r, owner, exportPath+exportQuery, "", status))
	}
	first := read(1, 200)
	if first != read(1, 200) || !strings.Contains(first, `"account":"ZMaFIchd6WIUZ_CKuCd8HyjI63STGlwu9VU1DhBnDiM"`) ||
		strings.Count(first, `"timetable_id":null`) != 2 || !strings.Contains(first, `"summary":" Written  "`) ||
		!strings.Contains(first, `"log_id":"10"`) || strings.Index(first, `"log_id":"10"`) >= strings.Index(first, `"log_id":"2"`) {
		t.Fatal("unstable binding, order, text or foreign link")
	}
	second := read(2, 200)
	if strings.Contains(second, "canary") || !strings.Contains(second, `"account":"JrKha56I3sd6Tu3PjzGrWT_ZW1NX-9xWWyycOxukmJ8"`) {
		t.Fatal("wrong account")
	}
	adjacent := exportRequest(t, r, 1, exportPath+"?end_exclusive=2026-12-13&start=2026-12-06", "", 200)
	if !strings.Contains(string(adjacent), "next week") || strings.Contains(string(adjacent), "canary") {
		t.Fatal("week boundary")
	}
	for _, key := range []string{"", "short", strings.Repeat(" ", 32), os.Getenv("JWT_SECRET")} {
		t.Setenv("L2E_REFLECTION_EXPORT_SECRET", key)
		read(1, 503)
	}
	// Revoke after the initial active-account check, before the buffered release.
	r = exportRouter(t, db, func(c *gin.Context) {
		exportExec(t, db, "UPDATE users SET is_suspended=true WHERE id=1")
		GetWeeklyReflectionExport(c)
	})
	read(1, 401)
	r = exportRouter(t, db, GetWeeklyReflectionExport)
	read(1, 401)
	exportExec(t, db, "DELETE FROM users WHERE id=1")
	read(1, 401)
}

func TestWeeklyReflectionExportCompleteOrFail(t *testing.T) {
	db := exportDB(t)
	r := exportRouter(t, db, GetWeeklyReflectionExport)
	check := func(status int) []byte { return exportRequest(t, r, 1, exportPath+exportQuery, "", status) }
	exportExec(t, db, `INSERT INTO activity_logs(id,user_id,log_date,summary)
        SELECT n,1,'2026-11-29','canary' FROM generate_series(1,512) n`)
	if strings.Count(string(check(200)), `"log_id"`) != 512 {
		t.Fatal("incomplete full week")
	}
	exportExec(t, db, `INSERT INTO activity_logs(id,user_id,log_date,summary) VALUES(513,1,'2026-12-01','canary')`)
	check(503)
	exportExec(t, db, `DELETE FROM activity_logs WHERE id>2;
        UPDATE activity_logs SET summary='  ' WHERE id=2`)
	check(503)
	exportExec(t, db, `UPDATE activity_logs SET summary=repeat('x',1048577) WHERE id=2`)
	check(503)
	exportExec(t, db, `UPDATE activity_logs SET summary=repeat('"',524288) WHERE id=2`)
	check(503)
	exportExec(t, db, `UPDATE activity_logs SET summary='x' WHERE id=2`)
	size := len(check(200))
	exportExec(t, db, fmt.Sprintf("UPDATE activity_logs SET summary=repeat('x',%d) WHERE id=2", 1048576-size+1))
	if len(check(200)) != 1048576 {
		t.Fatal("exact byte limit rejected")
	}
	exportExec(t, db, `UPDATE activity_logs SET summary=summary||'x' WHERE id=2`)
	check(503)
	exportExec(t, db, "ALTER TABLE activity_logs RENAME TO unavailable_logs")
	check(503)
}
