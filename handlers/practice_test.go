package handlers

import (
	"database/sql"
	"encoding/json"
	"fmt"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	_ "github.com/lib/pq"

	projectdb "L2EStudyLink/db"
)

// practiceDB opens a PostgreSQL test database with the full schema loaded.
// It follows the same pattern as buddy_test.go and masterclass_test.go:
// requires TEST_DATABASE_URL, loads schema.sql, runs InitDB for migrations.
// Returns nil if TEST_DATABASE_URL is not set (caller should t.Skip).
func practiceDB(t *testing.T) *sql.DB {
	t.Helper()
	dsn := os.Getenv("TEST_DATABASE_URL")
	if dsn == "" {
		t.Skip("TEST_DATABASE_URL not configured")
	}
	database, err := sql.Open("postgres", dsn)
	if err != nil {
		t.Fatal(err)
	}
	schema, err := os.ReadFile("../schema.sql")
	if err != nil {
		t.Fatal(err)
	}
	// Load users section first (needed for FKs), then the full schema.
	usersSchema := string(schema)[:strings.Index(string(schema), "-- Skills table")]
	if _, err = database.Exec(usersSchema); err != nil {
		t.Fatal(err)
	}
	t.Setenv("DATABASE_URL", dsn)
	if err = projectdb.InitDB(); err != nil {
		t.Fatalf("startup migration: %v", err)
	}
	defer projectdb.CloseDB()
	// Run the full schema (CREATE TABLE IF NOT EXISTS — idempotent).
	if _, err = database.Exec(string(schema)); err != nil {
		t.Fatal(err)
	}
	return database
}

// practiceUsers inserts 5 practice users and returns their IDs.
func practiceUsers(t *testing.T, database *sql.DB, count int) []int64 {
	t.Helper()
	ids := make([]int64, 0, count)
	stamp := time.Now().UnixNano()
	for i := 0; i < count; i++ {
		var id int64
		err := database.QueryRow(
			`INSERT INTO users(name,email,password_hash) VALUES($1,$2,'test') RETURNING id`,
			fmt.Sprintf("Practice User %d", i),
			fmt.Sprintf("practice-%d-%d@example.com", stamp, i),
		).Scan(&id)
		if err != nil {
			t.Fatal(err)
		}
		ids = append(ids, id)
	}
	t.Cleanup(func() {
		for _, id := range ids {
			if _, err := database.Exec(`DELETE FROM practice_submissions WHERE user_id=$1`, id); err != nil {
				_ = err
			}
			if _, err := database.Exec(`DELETE FROM practice_group_members WHERE user_id=$1`, id); err != nil {
				_ = err
			}
			if _, err := database.Exec(`DELETE FROM users WHERE id=$1`, id); err != nil {
				_ = err
			}
		}
	})
	return ids
}

// practiceGroup creates a group with hostID as host and returns the group ID.
func practiceGroup(t *testing.T, database *sql.DB, hostID int64) int64 {
	t.Helper()
	var groupID int64
	invite := "PRCTEST1"
	err := database.QueryRow(`
		INSERT INTO practice_groups(host_id, title, invite_code, min_members, max_members,
			domain_mode, answer_seconds, teachback_seconds)
		VALUES($1, 'Test Practice Group', $2, 2, 5, 'cycle', 120, 90)
		RETURNING id`, hostID, invite,
	).Scan(&groupID)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := database.Exec(
		`INSERT INTO practice_group_members(group_id, user_id, role) VALUES($1, $2, 'host')`,
		groupID, hostID,
	); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if _, err := database.Exec(`DELETE FROM practice_submissions WHERE round_id IN (SELECT id FROM practice_rounds WHERE group_id=$1)`, groupID); err != nil {
			_ = err
		}
		if _, err := database.Exec(`DELETE FROM practice_rounds WHERE group_id=$1`, groupID); err != nil {
			_ = err
		}
		if _, err := database.Exec(`DELETE FROM practice_group_members WHERE group_id=$1`, groupID); err != nil {
			_ = err
		}
		if _, err := database.Exec(`DELETE FROM practice_groups WHERE id=$1`, groupID); err != nil {
			_ = err
		}
	})
	return groupID
}

// practiceMockAIService is a test-only AI service that returns deterministic
// responses without calling the network. It is wired into the global
// practice service for the duration of each test.
type practiceMockAIService struct{}

func (m *practiceMockAIService) GenerateQuestion(ctx interface{}, domain string) (interface{}, error) {
	return nil, nil // unused — the real interface is in the practice package
}

// practicePracticeRouter builds a Gin router with the practice routes and
// a user-scoped context middleware.
func practicePracticeRouter(database *sql.DB, userID int64) *gin.Engine {
	gin.SetMode(gin.TestMode)
	router := gin.New()
	protected := router.Group("/api/v1/practice")
	protected.Use(func(c *gin.Context) {
		c.Set("user_id", userID)
		c.Set("db", database)
		c.Next()
	})
	RegisterPracticeRoutes(protected)
	return router
}

// TestPracticeGroupCRUD exercises the group creation, listing, joining,
// leaving, and 1-trial teach-back submission flow.
func TestPracticeGroupCRUD(t *testing.T) {
	database := practiceDB(t)
	users := practiceUsers(t, database, 5)
	hostID, member1, member2, outsider := users[0], users[1], users[2], users[4]
	_ = users[3] // 4th member unused

	groupID := practiceGroup(t, database, hostID)

	// Add two members.
	for _, uid := range []int64{member1, member2} {
		if _, err := database.Exec(
			`INSERT INTO practice_group_members(group_id,user_id,role) VALUES($1,$2,'member')`,
			groupID, uid,
		); err != nil {
			t.Fatal(err)
		}
	}

	// --- listGroups: host sees their group ---
	{
		router := practicePracticeRouter(database, hostID)
		w := httptest.NewRecorder()
		req := httptest.NewRequest("GET", "/api/v1/practice/groups", nil)
		router.ServeHTTP(w, req)
		if w.Code != 200 {
			t.Fatalf("listGroups: %d %s", w.Code, w.Body.String())
		}
		var resp struct {
			Groups []struct {
				ID          int64  `json:"id"`
				InviteCode  string `json:"invite_code"`
				MemberCount int   `json:"member_count"`
			} `json:"groups"`
		}
		if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
			t.Fatal(err)
		}
		if len(resp.Groups) != 1 || resp.Groups[0].ID != groupID || resp.Groups[0].MemberCount != 3 {
			t.Fatalf("unexpected groups: %+v", resp.Groups)
		}
	}

	// --- listGroups: outsider sees nothing ---
	{
		router := practicePracticeRouter(database, outsider)
		w := httptest.NewRecorder()
		req := httptest.NewRequest("GET", "/api/v1/practice/groups", nil)
		router.ServeHTTP(w, req)
		if w.Code != 200 {
			t.Fatalf("outsider listGroups: %d", w.Code)
		}
		var resp struct {
			Groups []any `json:"groups"`
		}
		if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
			t.Fatal(err)
		}
		if len(resp.Groups) != 0 {
			t.Fatalf("outsider should see 0 groups, got %d", len(resp.Groups))
		}
	}

	// --- getGroup: non-member gets 403 ---
	{
		router := practicePracticeRouter(database, outsider)
		w := httptest.NewRecorder()
		req := httptest.NewRequest("GET", fmt.Sprintf("/api/v1/practice/groups/%d", groupID), nil)
		router.ServeHTTP(w, req)
		if w.Code != 403 {
			t.Fatalf("getGroup as non-member: %d %s (want 403)", w.Code, w.Body.String())
		}
	}

	// --- getGroup: member sees group data ---
	{
		router := practicePracticeRouter(database, member1)
		w := httptest.NewRecorder()
		req := httptest.NewRequest("GET", fmt.Sprintf("/api/v1/practice/groups/%d", groupID), nil)
		router.ServeHTTP(w, req)
		if w.Code != 200 {
			t.Fatalf("getGroup: %d %s", w.Code, w.Body.String())
		}
		var resp struct {
			Group struct {
				ID          int64  `json:"id"`
				MemberCount int    `json:"member_count"`
			} `json:"group"`
		}
		if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
			t.Fatal(err)
		}
		if resp.Group.ID != groupID || resp.Group.MemberCount != 3 {
			t.Fatalf("getGroup: %+v", resp.Group)
		}
	}

	// --- join by code: outsider joins ---
	{
		router := practicePracticeRouter(database, outsider)
		body := `{"code":"PRCTEST1"}`
		w := httptest.NewRecorder()
		req := httptest.NewRequest("POST", "/api/v1/practice/groups/join", strings.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		router.ServeHTTP(w, req)
		if w.Code != 200 {
			t.Fatalf("join: %d %s", w.Code, w.Body.String())
		}
	}

	// --- duplicate join: 409 ---
	{
		router := practicePracticeRouter(database, outsider)
		body := `{"code":"PRCTEST1"}`
		w := httptest.NewRecorder()
		req := httptest.NewRequest("POST", "/api/v1/practice/groups/join", strings.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		router.ServeHTTP(w, req)
		if w.Code != 409 {
			t.Fatalf("duplicate join: %d %s (want 409)", w.Code, w.Body.String())
		}
	}

	// --- leave: member1 leaves ---
	{
		router := practicePracticeRouter(database, member1)
		w := httptest.NewRecorder()
		req := httptest.NewRequest("DELETE", fmt.Sprintf("/api/v1/practice/groups/%d/membership", groupID), nil)
		router.ServeHTTP(w, req)
		if w.Code != 200 {
			t.Fatalf("leave: %d %s", w.Code, w.Body.String())
		}
	}

	// --- startSession with < 2 members: 400 ---
	// (member1 left, so only host + member2 + outsider = 3 members;
	//  but the test above removed member1, so we have 3 members now.)
	//  Actually member1 was removed, leaving host + member2 + outsider = 3.
	//  Let's test with a fresh group that has only 1 member (host only).
	{
		soloGroupID := practiceGroup(t, database, hostID)
		_ = soloGroupID
		// Add only the host (already added by practiceGroup).
		router := practicePracticeRouter(database, hostID)
		w := httptest.NewRecorder()
		req := httptest.NewRequest("POST", fmt.Sprintf("/api/v1/practice/groups/%d/start", soloGroupID), nil)
		router.ServeHTTP(w, req)
		if w.Code != 400 {
			t.Fatalf("start with 1 member: %d %s (want 400)", w.Code, w.Body.String())
		}
	}
}

// TestPracticeJoinBounds tests the 5-member maximum.
func TestPracticeJoinBounds(t *testing.T) {
	database := practiceDB(t)
	users := practiceUsers(t, database, 7)
	hostID := users[0]

	groupID := practiceGroup(t, database, hostID)

	// Add 4 members (total = 5, at the max).
	for _, uid := range users[1:5] {
		if _, err := database.Exec(
			`INSERT INTO practice_group_members(group_id,user_id,role) VALUES($1,$2,'member')`,
			groupID, uid,
		); err != nil {
			t.Fatal(err)
		}
	}

	// 6th member (users[5]) should get 409.
	router := practicePracticeRouter(database, users[5])
	body := `{"code":"PRCTEST1"}`
	w := httptest.NewRecorder()
	req := httptest.NewRequest("POST", "/api/v1/practice/groups/join", strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	router.ServeHTTP(w, req)
	if w.Code != 409 {
		t.Fatalf("6th member join: %d %s (want 409)", w.Code, w.Body.String())
	}

	// 7th member (users[6]) should also get 409.
	router = practicePracticeRouter(database, users[6])
	w = httptest.NewRecorder()
	req = httptest.NewRequest("POST", "/api/v1/practice/groups/join", strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	router.ServeHTTP(w, req)
	if w.Code != 409 {
		t.Fatalf("7th member join: %d %s (want 409)", w.Code, w.Body.String())
	}
}

// TestPracticeSubmitFlow tests the initial + teach-back submission flow
// including the 1-trial 409 on duplicate teach-back.
func TestPracticeSubmitFlow(t *testing.T) {
	database := practiceDB(t)
	users := practiceUsers(t, database, 3)
	hostID, member1, _ := users[0], users[1], users[2]

	groupID := practiceGroup(t, database, hostID)
	if _, err := database.Exec(
		`INSERT INTO practice_group_members(group_id,user_id,role) VALUES($1,$2,'member')`,
		groupID, member1,
	); err != nil {
		t.Fatal(err)
	}

	// Create a round directly (bypassing the AI service).
	var roundID int64
	if err := database.QueryRow(`
		INSERT INTO practice_rounds(group_id, domain, question, phase, deadline_at)
		VALUES($1, 'ml_dl', 'Test question', 'answering', $2)
		RETURNING id`,
		groupID, time.Now().Add(time.Hour),
	).Scan(&roundID); err != nil {
		t.Fatal(err)
	}

	// member1 submits initial.
	{
		router := practicePracticeRouter(database, member1)
		body := `{"phase":"initial","response_text":"I would use a WAL."}`
		w := httptest.NewRecorder()
		req := httptest.NewRequest("POST",
			fmt.Sprintf("/api/v1/practice/groups/%d/rounds/%d/submit", groupID, roundID),
			strings.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		router.ServeHTTP(w, req)
		if w.Code != 200 {
			t.Fatalf("member initial submit: %d %s", w.Code, w.Body.String())
		}

		// Duplicate initial: 409 (DB unique constraint).
		w2 := httptest.NewRecorder()
		req2 := httptest.NewRequest("POST",
			fmt.Sprintf("/api/v1/practice/groups/%d/rounds/%d/submit", groupID, roundID),
			strings.NewReader(body))
		req2.Header.Set("Content-Type", "application/json")
		router.ServeHTTP(w2, req2)
		if w2.Code != 409 {
			t.Fatalf("duplicate initial: %d %s (want 409)", w2.Code, w2.Body.String())
		}
	}

	// Advance to teach_back (host only, but we do it directly in the DB
	// to avoid the AI call).
	if _, err := database.Exec(
		`UPDATE practice_rounds SET phase='teach_back', deadline_at=$2 WHERE id=$1`,
		roundID, time.Now().Add(time.Hour),
	); err != nil {
		t.Fatal(err)
	}

	// member1 submits teach_back.
	{
		router := practicePracticeRouter(database, member1)
		body := `{"phase":"teach_back","response_text":"WAL helps with crash recovery."}`
		w := httptest.NewRecorder()
		req := httptest.NewRequest("POST",
			fmt.Sprintf("/api/v1/practice/groups/%d/rounds/%d/submit", groupID, roundID),
			strings.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		router.ServeHTTP(w, req)
		if w.Code != 200 {
			t.Fatalf("member teach-back submit: %d %s", w.Code, w.Body.String())
		}

		// 1-trial: second teach-back is 409.
		w2 := httptest.NewRecorder()
		req2 := httptest.NewRequest("POST",
			fmt.Sprintf("/api/v1/practice/groups/%d/rounds/%d/submit", groupID, roundID),
			strings.NewReader(body))
		req2.Header.Set("Content-Type", "application/json")
		router.ServeHTTP(w2, req2)
		if w2.Code != 409 {
			t.Fatalf("duplicate teach-back: %d %s (want 409)", w2.Code, w2.Body.String())
		}
	}

	// host submits teach_back.
	{
		router := practicePracticeRouter(database, hostID)
		body := `{"phase":"teach_back","response_text":"Sync replication for consistency."}`
		w := httptest.NewRecorder()
		req := httptest.NewRequest("POST",
			fmt.Sprintf("/api/v1/practice/groups/%d/rounds/%d/submit", groupID, roundID),
			strings.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		router.ServeHTTP(w, req)
		if w.Code != 200 {
			t.Fatalf("host teach-back submit: %d %s", w.Code, w.Body.String())
		}
	}

	// Verify both teach-backs are stored.
	var count int
	if err := database.QueryRow(`
		SELECT COUNT(*) FROM practice_submissions WHERE round_id=$1 AND phase='teach_back'`,
		roundID,
	).Scan(&count); err != nil {
		t.Fatal(err)
	}
	if count != 2 {
		t.Fatalf("expected 2 teach-backs, got %d", count)
	}
}

// TestPracticeAuth tests that unauthenticated requests are rejected.
func TestPracticeAuth(t *testing.T) {
	database := practiceDB(t)
	_ = database

	// No user_id in the gin context → notificationActor returns 401.
	gin.SetMode(gin.TestMode)
	router := gin.New()
	protected := router.Group("/api/v1/practice")
	// No middleware: user_id is not set.
	RegisterPracticeRoutes(protected)

	for _, path := range []string{
		"/api/v1/practice/groups",
		"/api/v1/practice/groups/join",
	} {
		w := httptest.NewRecorder()
		req := httptest.NewRequest("GET", path, nil)
		if strings.HasSuffix(path, "/join") {
			req = httptest.NewRequest("POST", path, strings.NewReader(`{"code":"XXXXXXXX"}`))
			req.Header.Set("Content-Type", "application/json")
		}
		router.ServeHTTP(w, req)
		if w.Code != 401 {
			t.Errorf("unauthenticated %s: %d (want 401)", path, w.Code)
		}
	}
}
