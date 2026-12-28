package handlers

import (
	"database/sql"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"reflect"
	"strings"
	"testing"

	"L2EStudyLink/middleware"
	"github.com/gin-gonic/gin"
)

const bindingPath = "/api/v1/reflections/binding"

func bindingRouter(t *testing.T, db *sql.DB) *gin.Engine {
	t.Helper()
	t.Setenv("JWT_SECRET", "test-reflection-binding-session-key")
	t.Setenv("L2E_REFLECTION_EXPORT_SECRET", exportTestSecret)
	r := gin.New()
	// Mirror the application-level privacy policy before AuthRequired runs.
	r.Use(func(c *gin.Context) {
		c.Header("Cache-Control", "private, no-store")
		c.Set("db", db)
	})
	protected := r.Group("/", middleware.AuthRequired)
	protected.GET(bindingPath, RequireBindingRequest, RequireReflectionAccount, GetReflectionBinding)
	protected.GET(exportPath, RequireReflectionWeek, RequireReflectionAccount, GetWeeklyReflectionExport)
	return r
}

func checkBinding(t *testing.T, r *gin.Engine, req *http.Request, token string, want int) []byte {
	t.Helper()
	if token != "" {
		req.AddCookie(&http.Cookie{Name: middleware.SessionCookieName, Value: token})
	}
	w := httptest.NewRecorder()
	r.ServeHTTP(w, req)
	if w.Code != want {
		t.Fatalf("status %d, expected %d", w.Code, want)
	}
	if w.Header().Get("Cache-Control") != "private, no-store" || len(w.Header().Values("Set-Cookie")) != 0 {
		t.Fatal("unexpected cache or cookie policy")
	}
	if want == http.StatusOK && w.Header().Get("Content-Type") != "application/json; charset=utf-8" {
		t.Fatal("unexpected binding content type")
	}
	if want != http.StatusOK && w.Body.Len() > 0 {
		var body map[string]string
		if json.Unmarshal(w.Body.Bytes(), &body) != nil || len(body) != 1 || body["error"] == "" ||
			strings.Contains(body["error"], "canary") || (token != "" && strings.Contains(body["error"], token)) {
			t.Fatal("unexpected denial payload")
		}
	}
	return w.Body.Bytes()
}

func TestReflectionBindingRequest(t *testing.T) {
	// Invalid requests must be refused before the first query.
	r := bindingRouter(t, nil)
	request := func() *http.Request { return httptest.NewRequest("GET", bindingPath, nil) }
	for _, token := range []string{"", "canary", reflectionTestToken(t, 0)} {
		checkBinding(t, r, request(), token, 401)
	}
	token := reflectionTestToken(t, 1)
	for _, suffix := range []string{"?", "?user_id=2", "?account=canary", "?bad=%ZZ", exportQuery} {
		checkBinding(t, r, httptest.NewRequest("GET", bindingPath+suffix, nil), token, 400)
	}
	for _, length := range []int64{6, 0, -1} {
		req := httptest.NewRequest("GET", bindingPath, strings.NewReader("canary"))
		req.ContentLength = length
		checkBinding(t, r, req, token, 400)
	}
	req := request()
	req.TransferEncoding = []string{"chunked"}
	checkBinding(t, r, req, token, 400)
	w := httptest.NewRecorder()
	r.ServeHTTP(w, httptest.NewRequest("POST", bindingPath, nil))
	if w.Code != 404 || w.Header().Get("Cache-Control") != "private, no-store" {
		t.Fatal("unexpected method must be rejected privately")
	}
}

func TestReflectionBindingSession(t *testing.T) {
	db := exportDB(t)
	r := bindingRouter(t, db)
	accounts := make(map[int64]string)
	for _, id := range []int64{1, 2} {
		var exported struct{ Account string }
		data := exportRequest(t, r, id, exportPath+exportQuery, "", 200)
		if json.Unmarshal(data, &exported) != nil || len(exported.Account) != 43 {
			t.Fatal("unexpected export account")
		}
		accounts[id] = exported.Account
	}
	if accounts[1] == accounts[2] {
		t.Fatal("distinct owners share an account")
	}
	// Binding must work independently of the report tables, without any writes.
	exportExec(t, db, "ALTER TABLE activity_logs RENAME TO hidden_logs; ALTER TABLE timetable RENAME TO hidden_timetable")
	exportExec(t, db, "SET default_transaction_read_only=on")
	for _, id := range []int64{1, 2, 1} {
		req := httptest.NewRequest("GET", bindingPath, nil)
		req.Header.Set("X-User-ID", "99")
		data := checkBinding(t, r, req, reflectionTestToken(t, id), 200)
		var got map[string]any
		want := map[string]any{"version": "l2e.binding.v1", "user_id": float64(id), "account": accounts[id]}
		if json.Unmarshal(data, &got) != nil || !reflect.DeepEqual(got, want) {
			t.Fatal("binding must contain only the authenticated user ID, version and matching export account")
		}
	}
	exportExec(t, db, "SET default_transaction_read_only=off")
}

func TestReflectionBindingDenials(t *testing.T) {
	db := exportDB(t)
	r := bindingRouter(t, db)
	token := reflectionTestToken(t, 1)
	check := func(status int) {
		t.Helper()
		checkBinding(t, r, httptest.NewRequest("GET", bindingPath, nil), token, status)
	}
	for _, key := range []string{"", "short", strings.Repeat(" ", 32), os.Getenv("JWT_SECRET")} {
		t.Setenv("L2E_REFLECTION_EXPORT_SECRET", key)
		check(503)
	}
	t.Setenv("L2E_REFLECTION_EXPORT_SECRET", exportTestSecret)
	check(200)
	exportExec(t, db, "UPDATE users SET is_suspended=true WHERE id=1")
	check(401)
	exportExec(t, db, "DELETE FROM users WHERE id=1")
	check(401)
	exportExec(t, db, "ALTER TABLE users RENAME TO unavailable_users")
	check(503)
}
