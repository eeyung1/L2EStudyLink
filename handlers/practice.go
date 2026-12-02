package handlers

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"L2EStudyLink/practice"
	"github.com/gin-gonic/gin"
)

// practiceService holds the per-process state for the practice room feature.
type practiceService struct {
	AI *practice.PracticeAIService

	mu      sync.Mutex
	streams map[int64]int
	totalInt int
}

var practiceSvc *practiceService
var practiceSvcMu sync.Mutex

func PracticeServiceFromEnv() *practiceService {
	practiceSvcMu.Lock()
	defer practiceSvcMu.Unlock()
	if practiceSvc == nil {
		practiceSvc = &practiceService{
			AI:      practice.PracticeServiceFromEnv(),
			streams: make(map[int64]int),
		}
	}
	return practiceSvc
}

func (s *practiceService) acquireStream(id int64) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.totalInt >= 64 || s.streams[id] >= 2 {
		return false
	}
	s.totalInt++
	s.streams[id]++
	return true
}

func (s *practiceService) releaseStream(id int64) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.totalInt--
	s.streams[id]--
	if s.streams[id] == 0 {
		delete(s.streams, id)
	}
}

func practiceActor(c *gin.Context) (*sql.DB, int64, bool) {
	return notificationActor(c)
}

func practiceInviteCode() (string, error) {
	buf := make([]byte, 8)
	if _, err := rand.Read(buf); err != nil {
		return "", err
	}
	const charset = "ABCDEFGHJKLMNPQRSTUVWXYZ23456789"
	out := make([]byte, 8)
	for i := 0; i < 8; i++ {
		out[i] = charset[int(buf[i])%len(charset)]
	}
	return string(out), nil
}

// RegisterPracticeRoutes wires all /api/v1/practice routes.
func RegisterPracticeRoutes(protected *gin.RouterGroup) {
	svc := PracticeServiceFromEnv()
	protected.GET("/groups/:id/stream", svc.stream)
	protected.GET("/groups", svc.listGroups)
	protected.POST("/groups", svc.createGroup)
	protected.POST("/groups/join", svc.joinGroup)
	protected.DELETE("/groups/:id/membership", svc.leaveGroup)
	protected.GET("/groups/:id", svc.getGroup)
	protected.POST("/groups/:id/start", svc.startSession)
	protected.POST("/groups/:id/advance", svc.advancePhase)
	protected.POST("/groups/:id/complete", svc.completeSession)
	protected.POST("/groups/:id/rounds/:roundId/submit", svc.submit)
}

func PracticePage(c *gin.Context) {
	if _, _, ok := practiceActor(c); !ok {
		return
	}
	c.Header("Cache-Control", "no-store")
	c.HTML(http.StatusOK, "practice.html", nil)
}

// --- practiceGroupView and helpers -----------------------------------------

type practiceGroupView struct {
	ID            int64      `json:"id"`
	HostID        int64      `json:"host_id"`
	HostName      string     `json:"host_name"`
	Title         string     `json:"title"`
	InviteCode    string     `json:"invite_code"`
	MinMembers    int        `json:"min_members"`
	MaxMembers    int        `json:"max_members"`
	DomainMode    string     `json:"domain_mode"`
	AnswerSeconds int        `json:"answer_seconds"`
	TeachbackSecs int        `json:"teachback_seconds"`
	CurrentDomain string     `json:"current_domain,omitempty"`
	Status        string     `json:"status"`
	CreatedAt     time.Time  `json:"created_at"`
	UpdatedAt     time.Time  `json:"updated_at"`
	MemberCount   int        `json:"member_count"`
}

type practiceMemberView struct {
	UserID      int64  `json:"user_id"`
	DisplayName string `json:"display_name"`
	Role        string `json:"role"`
	Submitted   bool   `json:"submitted"`
}

type practiceRoundView struct {
	ID         int64     `json:"id"`
	GroupID    int64     `json:"group_id"`
	Domain     string    `json:"domain"`
	Question   string    `json:"question"`
	Phase      string    `json:"phase"`
	StartedAt  time.Time `json:"started_at"`
	DeadlineAt time.Time `json:"deadline_at"`
}

type practiceSubmissionView struct {
	ID           int64     `json:"id"`
	RoundID      int64     `json:"round_id"`
	UserID       int64     `json:"user_id"`
	Phase        string    `json:"phase"`
	ResponseText string    `json:"response_text,omitempty"`
	Verdict      string    `json:"verdict,omitempty"`
	Submitted    bool      `json:"submitted"`
	CreatedAt    time.Time `json:"created_at"`
}

type practiceProgressEntry struct {
	Domain string `json:"domain"`
	Status string `json:"status"`
}

func (s *practiceService) fetchGroup(ctx context.Context, database *sql.DB, id int64) (*practiceGroupView, error) {
	var g practiceGroupView
	err := database.QueryRowContext(ctx, `
		SELECT g.id, g.host_id, u.name, g.title, g.invite_code,
		       g.min_members, g.max_members, g.domain_mode,
		       g.answer_seconds, g.teachback_seconds,
		       COALESCE(g.current_domain,''), g.status,
		       g.created_at, g.updated_at,
		       (SELECT COUNT(*) FROM practice_group_members m WHERE m.group_id = g.id)
		FROM practice_groups g
		JOIN users u ON u.id = g.host_id
		WHERE g.id = $1`,
		id,
	).Scan(&g.ID, &g.HostID, &g.HostName, &g.Title, &g.InviteCode,
		&g.MinMembers, &g.MaxMembers, &g.DomainMode, &g.AnswerSeconds, &g.TeachbackSecs,
		&g.CurrentDomain, &g.Status, &g.CreatedAt, &g.UpdatedAt, &g.MemberCount)
	if err != nil {
		return nil, err
	}
	return &g, nil
}

func (s *practiceService) fetchMembers(ctx context.Context, database *sql.DB, groupID, currentUserID int64) ([]practiceMemberView, error) {
	var roundID sql.NullInt64
	err := database.QueryRowContext(ctx, `
		SELECT id FROM practice_rounds
		WHERE group_id=$1 AND phase <> 'completed'
		ORDER BY id DESC LIMIT 1`,
		groupID,
	).Scan(&roundID)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return nil, err
	}

	rows, err := database.QueryContext(ctx, `
		SELECT m.user_id, u.name, m.role,
		       CASE
		         WHEN $2::bigint = 0 THEN FALSE
		         ELSE EXISTS(
		           SELECT 1 FROM practice_submissions s
		           WHERE s.round_id=$2 AND s.user_id=m.user_id AND s.phase='initial'
		         )
		       END
		FROM practice_group_members m
		JOIN users u ON u.id = m.user_id
		WHERE m.group_id = $1
		ORDER BY CASE m.role WHEN 'host' THEN 0 ELSE 1 END, m.joined_at`,
		groupID, roundID.Int64,
	)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	members := make([]practiceMemberView, 0)
	for rows.Next() {
		var m practiceMemberView
		if err := rows.Scan(&m.UserID, &m.DisplayName, &m.Role, &m.Submitted); err != nil {
			return nil, err
		}
		members = append(members, m)
	}
	if rows.Err() != nil {
		return nil, rows.Err()
	}
	return members, nil
}

func (s *practiceService) fetchRoundAndSubmissions(ctx context.Context, database *sql.DB, groupID, userID int64) (*practiceRoundView, []practiceSubmissionView, []practiceProgressEntry, error) {
	var round practiceRoundView
	err := database.QueryRowContext(ctx, `
		SELECT r.id, r.domain, r.question, r.phase, r.started_at, r.deadline_at
		FROM practice_rounds r
		WHERE r.group_id=$1 AND r.phase <> 'completed'
		ORDER BY r.id DESC
		LIMIT 1`,
		groupID,
	).Scan(&round.ID, &round.Domain, &round.Question, &round.Phase, &round.StartedAt, &round.DeadlineAt)
	if errors.Is(err, sql.ErrNoRows) {
		progressLog, err2 := s.fetchProgressLog(ctx, database, groupID)
		return nil, nil, progressLog, err2
	}
	if err != nil {
		return nil, nil, nil, err
	}
	round.GroupID = groupID
	currentRound := &round

	rows, err := database.QueryContext(ctx, `
		SELECT s.id, s.round_id, s.user_id, s.phase, s.response_text, COALESCE(s.verdict,''), s.created_at
		FROM practice_submissions s
		WHERE s.round_id = $1
		ORDER BY s.id`,
		round.ID,
	)
	if err != nil {
		return currentRound, nil, nil, err
	}
	defer rows.Close()
	submissions := make([]practiceSubmissionView, 0)
	for rows.Next() {
		var sub practiceSubmissionView
		if err := rows.Scan(&sub.ID, &sub.RoundID, &sub.UserID, &sub.Phase,
			&sub.ResponseText, &sub.Verdict, &sub.CreatedAt); err != nil {
			return currentRound, submissions, nil, err
		}
		sub.Submitted = true
		if round.Phase == "answering" && sub.UserID != userID {
			sub.ResponseText = ""
		}
		submissions = append(submissions, sub)
	}
	if rows.Err() != nil {
		return currentRound, submissions, nil, rows.Err()
	}

	progressLog, err := s.fetchProgressLog(ctx, database, groupID)
	return currentRound, submissions, progressLog, err
}

func (s *practiceService) fetchProgressLog(ctx context.Context, database *sql.DB, groupID int64) ([]practiceProgressEntry, error) {
	rows, err := database.QueryContext(ctx, `
		SELECT r.domain,
		       CASE
		         WHEN (SELECT COUNT(*) FROM practice_submissions s
		                 WHERE s.round_id = r.id AND s.phase = 'teach_back'
		                   AND s.verdict = 'mastered') > 0
		           AND (SELECT COUNT(*) FROM practice_submissions s
		                 WHERE s.round_id = r.id AND s.phase = 'teach_back'
		                   AND s.verdict = 'missed') = 0
		         THEN 'mastered'
		         WHEN (SELECT COUNT(*) FROM practice_submissions s
		                 WHERE s.round_id = r.id AND s.phase = 'teach_back'
		                   AND s.verdict = 'missed') > 0
		         THEN 'missed'
		         ELSE 'needs_review'
		       END
		FROM practice_rounds r
		WHERE r.group_id=$1 AND r.phase='completed'
		GROUP BY r.id, r.domain
		ORDER BY r.id`,
		groupID,
	)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	entries := make([]practiceProgressEntry, 0)
	for rows.Next() {
		var entry practiceProgressEntry
		if err := rows.Scan(&entry.Domain, &entry.Status); err != nil {
			return nil, err
		}
		entries = append(entries, entry)
	}
	if rows.Err() != nil {
		return nil, rows.Err()
	}
	return entries, nil
}

// --- listGroups -------------------------------------------------------------

func (s *practiceService) listGroups(c *gin.Context) {
	database, user, ok := practiceActor(c)
	if !ok {
		return
	}
	ctx, cancel := context.WithTimeout(c.Request.Context(), 5*time.Second)
	defer cancel()
	rows, err := database.QueryContext(ctx, `
		SELECT g.id, g.host_id, u.name, g.title, g.invite_code,
		       g.min_members, g.max_members, g.domain_mode,
		       g.answer_seconds, g.teachback_seconds,
		       COALESCE(g.current_domain,''), g.status,
		       g.created_at, g.updated_at,
		       (SELECT COUNT(*) FROM practice_group_members m WHERE m.group_id = g.id)
		FROM practice_groups g
		JOIN users u ON u.id = g.host_id
		WHERE NOT COALESCE(u.is_suspended, FALSE)
		  AND g.id IN (
		    SELECT group_id FROM practice_group_members WHERE user_id = $1
		  )
		ORDER BY g.id DESC
		LIMIT 50`, user)
	if err != nil {
		c.JSON(503, gin.H{"error": "Could not load practice groups"})
		return
	}
	defer rows.Close()
	groups := make([]practiceGroupView, 0)
	for rows.Next() {
		var g practiceGroupView
		if err := rows.Scan(&g.ID, &g.HostID, &g.HostName, &g.Title, &g.InviteCode,
			&g.MinMembers, &g.MaxMembers, &g.DomainMode, &g.AnswerSeconds, &g.TeachbackSecs,
			&g.CurrentDomain, &g.Status, &g.CreatedAt, &g.UpdatedAt, &g.MemberCount); err != nil {
			c.JSON(503, gin.H{"error": "Could not load practice groups"})
			return
		}
		groups = append(groups, g)
	}
	if rows.Err() != nil {
		c.JSON(503, gin.H{"error": "Could not load practice groups"})
		return
	}
	c.JSON(200, gin.H{"groups": groups})
}

// --- createGroup -------------------------------------------------------------

type practiceCreateInput struct {
	Title         string `json:"title"`
	DomainMode    string `json:"domain_mode"`
	AnswerSeconds int    `json:"answer_seconds"`
	TeachbackSecs int    `json:"teachback_seconds"`
}

func (s *practiceService) createGroup(c *gin.Context) {
	database, user, ok := practiceActor(c)
	if !ok {
		return
	}
	var input practiceCreateInput
	c.Request.Body = http.MaxBytesReader(c.Writer, c.Request.Body, 2048)
	decoder := json.NewDecoder(c.Request.Body)
	decoder.DisallowUnknownFields()
	if decoder.Decode(&input) != nil || decoder.Decode(new(any)) != io.EOF {
		c.JSON(400, gin.H{"error": "Invalid request body"})
		return
	}
	input.Title = strings.TrimSpace(input.Title)
	if utf8.RuneCountInString(input.Title) < 3 || utf8.RuneCountInString(input.Title) > 100 {
		c.JSON(400, gin.H{"error": "Title must be 3–100 characters"})
		return
	}
	if input.DomainMode == "" {
		input.DomainMode = "cycle"
	}
	if input.DomainMode != "cycle" && input.DomainMode != "random" {
		c.JSON(400, gin.H{"error": "domain_mode must be 'cycle' or 'random'"})
		return
	}
	if input.AnswerSeconds <= 0 {
		input.AnswerSeconds = 120
	}
	if input.AnswerSeconds < 60 || input.AnswerSeconds > 300 {
		c.JSON(400, gin.H{"error": "answer_seconds must be 60–300"})
		return
	}
	if input.TeachbackSecs <= 0 {
		input.TeachbackSecs = 90
	}
	if input.TeachbackSecs < 60 || input.TeachbackSecs > 300 {
		c.JSON(400, gin.H{"error": "teachback_seconds must be 60–300"})
		return
	}

	inviteCode, err := practiceInviteCode()
	if err != nil {
		c.JSON(503, gin.H{"error": "Could not generate invite code"})
		return
	}

	ctx, cancel := context.WithTimeout(c.Request.Context(), 5*time.Second)
	defer cancel()
	var id int64
	err = database.QueryRowContext(ctx, `
		INSERT INTO practice_groups(
			host_id, title, invite_code, min_members, max_members,
			domain_mode, answer_seconds, teachback_seconds
		)
		VALUES($1, $2, $3, 2, 5, $4, $5, $6)
		RETURNING id`,
		user, input.Title, inviteCode, input.DomainMode, input.AnswerSeconds, input.TeachbackSecs,
	).Scan(&id)
	if err != nil {
		c.JSON(503, gin.H{"error": "Could not create practice group"})
		return
	}

	if _, err = database.ExecContext(ctx,
		`INSERT INTO practice_group_members(group_id, user_id, role) VALUES($1, $2, 'host')`,
		id, user); err != nil {
		c.JSON(503, gin.H{"error": "Could not add host to group"})
		return
	}

	group, err := s.fetchGroup(ctx, database, id)
	if err != nil {
		c.JSON(503, gin.H{"error": "Could not load created group"})
		return
	}
	c.JSON(201, gin.H{"group": group})
}

// --- joinGroup -------------------------------------------------------------

type practiceJoinInput struct {
	Code string `json:"code"`
}

func (s *practiceService) joinGroup(c *gin.Context) {
	database, user, ok := practiceActor(c)
	if !ok {
		return
	}
	var input practiceJoinInput
	c.Request.Body = http.MaxBytesReader(c.Writer, c.Request.Body, 256)
	decoder := json.NewDecoder(c.Request.Body)
	decoder.DisallowUnknownFields()
	if decoder.Decode(&input) != nil || decoder.Decode(new(any)) != io.EOF {
		c.JSON(400, gin.H{"error": "Invalid request body"})
		return
	}
	input.Code = strings.ToUpper(strings.TrimSpace(input.Code))
	if len(input.Code) != 8 {
		c.JSON(400, gin.H{"error": "Invite code must be exactly 8 characters"})
		return
	}

	ctx, cancel := context.WithTimeout(c.Request.Context(), 5*time.Second)
	defer cancel()

	var groupID int64
	err := database.QueryRowContext(ctx,
		`SELECT id FROM practice_groups WHERE invite_code = $1`,
		input.Code,
	).Scan(&groupID)
	if errors.Is(err, sql.ErrNoRows) {
		c.JSON(404, gin.H{"error": "Group not found for this invite code"})
		return
	}
	if err != nil {
		c.JSON(503, gin.H{"error": "Could not load group"})
		return
	}

	tx, err := database.BeginTx(ctx, nil)
	if err != nil {
		c.JSON(503, gin.H{"error": "Reservations are temporarily unavailable"})
		return
	}
	defer tx.Rollback()

	var maxMembers int
	err = tx.QueryRowContext(ctx,
		`SELECT max_members FROM practice_groups WHERE id = $1 FOR UPDATE`, groupID,
	).Scan(&maxMembers)
	if err != nil {
		c.JSON(503, gin.H{"error": "Could not lock group"})
		return
	}

	var memberCount int
	err = tx.QueryRowContext(ctx,
		`SELECT COUNT(*) FROM practice_group_members WHERE group_id = $1`, groupID,
	).Scan(&memberCount)
	if err != nil {
		c.JSON(503, gin.H{"error": "Could not check membership"})
		return
	}
	if memberCount >= maxMembers {
		c.JSON(409, gin.H{"error": "Group is full"})
		return
	}

	var exists bool
	err = tx.QueryRowContext(ctx,
		`SELECT EXISTS(SELECT 1 FROM practice_group_members WHERE group_id=$1 AND user_id=$2)`,
		groupID, user,
	).Scan(&exists)
	if err != nil {
		c.JSON(503, gin.H{"error": "Could not check membership"})
		return
	}
	if exists {
		c.JSON(409, gin.H{"error": "You are already a member of this group"})
		return
	}

	_, err = tx.ExecContext(ctx,
		`INSERT INTO practice_group_members(group_id, user_id, role) VALUES($1, $2, 'member')`,
		groupID, user,
	)
	if err != nil {
		c.JSON(503, gin.H{"error": "Could not add member"})
		return
	}
	if err = tx.Commit(); err != nil {
		c.JSON(503, gin.H{"error": "Could not confirm membership"})
		return
	}

	group, err := s.fetchGroup(ctx, database, groupID)
	if err != nil {
		c.JSON(503, gin.H{"error": "Could not load group"})
		return
	}
	c.JSON(200, gin.H{"group": group})
}

// --- leaveGroup -------------------------------------------------------------

func (s *practiceService) leaveGroup(c *gin.Context) {
	database, user, ok := practiceActor(c)
	if !ok {
		return
	}
	id, err := strconv.ParseInt(c.Param("id"), 10, 64)
	if err != nil || id <= 0 {
		c.JSON(400, gin.H{"error": "Invalid group ID"})
		return
	}
	ctx, cancel := context.WithTimeout(c.Request.Context(), 5*time.Second)
	defer cancel()

	var role string
	err = database.QueryRowContext(ctx,
		`SELECT role FROM practice_group_members WHERE group_id=$1 AND user_id=$2`, id, user,
	).Scan(&role)
	if errors.Is(err, sql.ErrNoRows) {
		c.JSON(404, gin.H{"error": "Not a member of this group"})
		return
	}
	if err != nil {
		c.JSON(503, gin.H{"error": "Could not check membership"})
		return
	}

	if role == "host" {
		var status string
		if err = database.QueryRowContext(ctx,
			`SELECT status FROM practice_groups WHERE id=$1`, id,
		).Scan(&status); err == nil && status == "active" {
			c.JSON(409, gin.H{"error": "The host cannot leave an active session"})
			return
		}
	}

	if _, err = database.ExecContext(ctx,
		`DELETE FROM practice_group_members WHERE group_id=$1 AND user_id=$2`, id, user,
	); err != nil {
		c.JSON(503, gin.H{"error": "Could not leave group"})
		return
	}
	c.Status(200)
}

// --- getGroup -------------------------------------------------------------

func (s *practiceService) getGroup(c *gin.Context) {
	database, user, ok := practiceActor(c)
	if !ok {
		return
	}
	id, err := strconv.ParseInt(c.Param("id"), 10, 64)
	if err != nil || id <= 0 {
		c.JSON(400, gin.H{"error": "Invalid group ID"})
		return
	}
	ctx, cancel := context.WithTimeout(c.Request.Context(), 5*time.Second)
	defer cancel()

	var isMember bool
	err = database.QueryRowContext(ctx,
		`SELECT EXISTS(SELECT 1 FROM practice_group_members WHERE group_id=$1 AND user_id=$2)`,
		id, user,
	).Scan(&isMember)
	if err != nil {
		c.JSON(503, gin.H{"error": "Could not check membership"})
		return
	}
	if !isMember {
		c.JSON(403, gin.H{"error": "Not a member of this group"})
		return
	}

	group, err := s.fetchGroup(ctx, database, id)
	if err != nil {
		c.JSON(503, gin.H{"error": "Could not load group"})
		return
	}
	members, err := s.fetchMembers(ctx, database, id, user)
	if err != nil {
		c.JSON(503, gin.H{"error": "Could not load members"})
		return
	}
	currentRound, submissions, progressLog, err := s.fetchRoundAndSubmissions(ctx, database, id, user)
	if err != nil {
		c.JSON(503, gin.H{"error": "Could not load round data"})
		return
	}
	c.JSON(200, gin.H{
		"group":         group,
		"members":       members,
		"current_round": currentRound,
		"submissions":   submissions,
		"progress_log":  progressLog,
	})
}

// --- startSession -------------------------------------------------------------

func (s *practiceService) startSession(c *gin.Context) {
	database, user, ok := practiceActor(c)
	if !ok {
		return
	}
	id, err := strconv.ParseInt(c.Param("id"), 10, 64)
	if err != nil || id <= 0 {
		c.JSON(400, gin.H{"error": "Invalid group ID"})
		return
	}
	ctx, cancel := context.WithTimeout(c.Request.Context(), 35*time.Second)
	defer cancel()

	var role string
	err = database.QueryRowContext(ctx,
		`SELECT role FROM practice_group_members WHERE group_id=$1 AND user_id=$2`, id, user,
	).Scan(&role)
	if errors.Is(err, sql.ErrNoRows) {
		c.JSON(404, gin.H{"error": "Not a member of this group"})
		return
	}
	if err != nil {
		c.JSON(503, gin.H{"error": "Could not check membership"})
		return
	}
	if role != "host" {
		c.JSON(403, gin.H{"error": "Only the host can start a session"})
		return
	}

	var memberCount int
	err = database.QueryRowContext(ctx,
		`SELECT COUNT(*) FROM practice_group_members WHERE group_id=$1`, id,
	).Scan(&memberCount)
	if err != nil {
		c.JSON(503, gin.H{"error": "Could not check membership count"})
		return
	}
	if memberCount < 2 {
		c.JSON(400, gin.H{"error": "Need at least 2 members to start a session"})
		return
	}

	var activeCount int
	err = database.QueryRowContext(ctx,
		`SELECT COUNT(*) FROM practice_rounds WHERE group_id=$1 AND phase <> 'completed'`, id,
	).Scan(&activeCount)
	if err != nil {
		c.JSON(503, gin.H{"error": "Could not check active sessions"})
		return
	}
	if activeCount > 0 {
		c.JSON(409, gin.H{"error": "A session is already in progress"})
		return
	}

	group, err := s.fetchGroup(ctx, database, id)
	if err != nil {
		c.JSON(503, gin.H{"error": "Could not load group"})
		return
	}
	domain := practice.NextDomain(group.CurrentDomain, map[string]bool{})
	question, err := s.AI.GenerateQuestion(ctx, domain)
	if err != nil {
		c.JSON(503, gin.H{"error": "Could not generate question. Please try again."})
		return
	}

	deadline := time.Now().Add(time.Duration(group.AnswerSeconds) * time.Second)
	var roundID int64
	err = database.QueryRowContext(ctx, `
		INSERT INTO practice_rounds(group_id, domain, question, phase, deadline_at)
		VALUES($1, $2, $3, 'answering', $4)
		RETURNING id`,
		id, domain, question.Question, deadline,
	).Scan(&roundID)
	if err != nil {
		c.JSON(503, gin.H{"error": "Could not create round"})
		return
	}

	if _, err = database.ExecContext(ctx,
		`UPDATE practice_groups SET status='active', current_domain=$2, updated_at=NOW() WHERE id=$1`,
		id, domain,
	); err != nil {
		c.JSON(503, gin.H{"error": "Could not update group status"})
		return
	}

	round := &practiceRoundView{
		ID:         roundID,
		GroupID:    id,
		Domain:     domain,
		Question:   question.Question,
		Phase:      "answering",
		StartedAt:  time.Now(),
		DeadlineAt: deadline,
	}
	progressLog, _ := s.fetchProgressLog(ctx, database, id)

	c.JSON(200, gin.H{
		"current_round": round,
		"submissions":   []any{},
		"progress_log":  progressLog,
	})
}

// --- advancePhase -------------------------------------------------------------

func (s *practiceService) advancePhase(c *gin.Context) {
	database, _, ok := practiceActor(c)
	if !ok {
		return
	}
	id, err := strconv.ParseInt(c.Param("id"), 10, 64)
	if err != nil || id <= 0 {
		c.JSON(400, gin.H{"error": "Invalid group ID"})
		return
	}
	ctx, cancel := context.WithTimeout(c.Request.Context(), 35*time.Second)
	defer cancel()

	var roundID int64
	var domain, question, phase string
	var deadline sql.NullTime
	err = database.QueryRowContext(ctx, `
		SELECT r.id, r.domain, r.question, r.phase, r.deadline_at
		FROM practice_rounds r
		WHERE r.group_id=$1 AND r.phase <> 'completed'
		ORDER BY r.id DESC
		LIMIT 1`,
		id,
	).Scan(&roundID, &domain, &question, &phase, &deadline)
	if errors.Is(err, sql.ErrNoRows) {
		c.JSON(404, gin.H{"error": "No active round"})
		return
	}
	if err != nil {
		c.JSON(503, gin.H{"error": "Could not load round"})
		return
	}

	group, err := s.fetchGroup(ctx, database, id)
	if err != nil {
		c.JSON(503, gin.H{"error": "Could not load group"})
		return
	}

	switch phase {
	case "answering":
		allSubmitted, err := s.allMembersSubmitted(ctx, database, roundID, id)
		if err != nil {
			c.JSON(503, gin.H{"error": "Could not check submissions"})
			return
		}
		deadlinePassed := !deadline.Valid || deadline.Time.Before(time.Now())
		if !allSubmitted && !deadlinePassed {
			c.JSON(409, gin.H{"error": "Phase cannot advance yet: waiting for submissions or deadline"})
			return
		}
		teachbackDeadline := time.Now().Add(time.Duration(group.TeachbackSecs) * time.Second)
		if _, err = database.ExecContext(ctx,
			`UPDATE practice_rounds SET phase='teach_back', deadline_at=$2 WHERE id=$1`,
			roundID, teachbackDeadline,
		); err != nil {
			c.JSON(503, gin.H{"error": "Could not advance phase"})
			return
		}
		eval, evalErr := s.evaluateBlindSubmissions(ctx, database, roundID, domain, question, id)
		if evalErr != nil {
			c.JSON(200, gin.H{
				"current_round": map[string]any{
					"id": roundID, "domain": domain, "question": question,
					"phase": "teach_back", "deadline_at": teachbackDeadline,
				},
				"submissions":  []any{},
				"progress_log": []any{},
			})
			return
		}
		for _, mv := range eval.MemberVerdicts {
			if _, err = database.ExecContext(ctx,
				`UPDATE practice_submissions SET verdict=$2
				 WHERE round_id=$1 AND user_id=$3 AND phase='initial'`,
				roundID, string(mv.Verdict), mv.UserID,
			); err != nil {
				break
			}
		}
		c.JSON(200, gin.H{
			"current_round": map[string]any{
				"id": roundID, "domain": domain, "question": question,
				"phase": "teach_back", "deadline_at": teachbackDeadline,
			},
			"evaluation":   eval,
			"submissions":  []any{},
			"progress_log": []any{},
		})

	case "teach_back":
		allSubmitted, err := s.allMembersSubmittedTeachBack(ctx, database, roundID, id)
		if err != nil {
			c.JSON(503, gin.H{"error": "Could not check teach-back submissions"})
			return
		}
		deadlinePassed := !deadline.Valid || deadline.Time.Before(time.Now())
		if !allSubmitted && !deadlinePassed {
			c.JSON(409, gin.H{"error": "Teach-back phase cannot advance yet"})
			return
		}
		audit, err := s.auditTeachBacks(ctx, database, roundID, domain, question, id)
		if err != nil {
			c.JSON(503, gin.H{"error": "Could not audit teach-backs"})
			return
		}
		if _, err = database.ExecContext(ctx,
			`UPDATE practice_rounds SET phase='completed' WHERE id=$1`, roundID,
		); err != nil {
			c.JSON(503, gin.H{"error": "Could not complete round"})
			return
		}
		if _, err = database.ExecContext(ctx,
			`UPDATE practice_groups SET status='idle', updated_at=NOW() WHERE id=$1`, id,
		); err != nil {
			c.JSON(503, gin.H{"error": "Could not update group status"})
		}
		progressLog, _ := s.fetchProgressLog(ctx, database, id)
		c.JSON(200, gin.H{
			"audit":         audit,
			"progress_log":  progressLog,
			"current_round": map[string]any{
				"id": roundID, "domain": domain, "phase": "completed",
			},
		})

	default:
		c.JSON(409, gin.H{"error": "Round is already completed"})
	}
}

// --- completeSession -------------------------------------------------------------

func (s *practiceService) completeSession(c *gin.Context) {
	database, user, ok := practiceActor(c)
	if !ok {
		return
	}
	id, err := strconv.ParseInt(c.Param("id"), 10, 64)
	if err != nil || id <= 0 {
		c.JSON(400, gin.H{"error": "Invalid group ID"})
		return
	}
	ctx, cancel := context.WithTimeout(c.Request.Context(), 5*time.Second)
	defer cancel()

	var role string
	err = database.QueryRowContext(ctx,
		`SELECT role FROM practice_group_members WHERE group_id=$1 AND user_id=$2`, id, user,
	).Scan(&role)
	if errors.Is(err, sql.ErrNoRows) {
		c.JSON(404, gin.H{"error": "Not a member of this group"})
		return
	}
	if err != nil {
		c.JSON(503, gin.H{"error": "Could not check membership"})
		return
	}
	if role != "host" {
		c.JSON(403, gin.H{"error": "Only the host can end the session"})
		return
	}

	if _, err = database.ExecContext(ctx,
		`UPDATE practice_rounds SET phase='completed' WHERE group_id=$1 AND phase <> 'completed'`, id,
	); err != nil {
		c.JSON(503, gin.H{"error": "Could not complete rounds"})
		return
	}
	if _, err = database.ExecContext(ctx,
		`UPDATE practice_groups SET status='completed', updated_at=NOW() WHERE id=$1`, id,
	); err != nil {
		c.JSON(503, gin.H{"error": "Could not update group status"})
		return
	}
	progressLog, _ := s.fetchProgressLog(ctx, database, id)
	c.JSON(200, gin.H{"progress_log": progressLog})
}

// --- submit -------------------------------------------------------------

type practiceSubmitInput struct {
	Phase        string `json:"phase"`
	ResponseText string `json:"response_text"`
}

func (s *practiceService) submit(c *gin.Context) {
	database, user, ok := practiceActor(c)
	if !ok {
		return
	}
	groupID, err := strconv.ParseInt(c.Param("id"), 10, 64)
	if err != nil || groupID <= 0 {
		c.JSON(400, gin.H{"error": "Invalid group ID"})
		return
	}
	roundID, err := strconv.ParseInt(c.Param("roundId"), 10, 64)
	if err != nil || roundID <= 0 {
		c.JSON(400, gin.H{"error": "Invalid round ID"})
		return
	}
	var input practiceSubmitInput
	c.Request.Body = http.MaxBytesReader(c.Writer, c.Request.Body, 16384)
	decoder := json.NewDecoder(c.Request.Body)
	decoder.DisallowUnknownFields()
	if decoder.Decode(&input) != nil || decoder.Decode(new(any)) != io.EOF {
		c.JSON(400, gin.H{"error": "Invalid request body"})
		return
	}
	input.ResponseText = strings.TrimSpace(input.ResponseText)
	if input.ResponseText == "" {
		c.JSON(400, gin.H{"error": "response_text must not be empty"})
		return
	}
	if input.Phase != "initial" && input.Phase != "teach_back" {
		c.JSON(400, gin.H{"error": "phase must be 'initial' or 'teach_back'"})
		return
	}

	ctx, cancel := context.WithTimeout(c.Request.Context(), 5*time.Second)
	defer cancel()

	var roundPhase string
	err = database.QueryRowContext(ctx,
		`SELECT phase FROM practice_rounds WHERE id=$1 AND group_id=$2`,
		roundID, groupID,
	).Scan(&roundPhase)
	if errors.Is(err, sql.ErrNoRows) {
		c.JSON(404, gin.H{"error": "Round not found"})
		return
	}
	if err != nil {
		c.JSON(503, gin.H{"error": "Could not load round"})
		return
	}
	if input.Phase == "initial" && roundPhase != "answering" {
		c.JSON(409, gin.H{"error": "Initial submissions are only accepted during the answering phase"})
		return
	}
	if input.Phase == "teach_back" && roundPhase != "teach_back" {
		c.JSON(409, gin.H{"error": "Teach-back submissions are only accepted during the teach_back phase"})
		return
	}

	if input.Phase == "teach_back" {
		var existing int
		err = database.QueryRowContext(ctx,
			`SELECT COUNT(*) FROM practice_submissions WHERE round_id=$1 AND user_id=$2 AND phase='teach_back'`,
			roundID, user,
		).Scan(&existing)
		if err != nil {
			c.JSON(503, gin.H{"error": "Could not check submissions"})
			return
		}
		if existing > 0 {
			c.JSON(409, gin.H{"error": "Teach-back already submitted for this round"})
			return
		}
	}

	_, err = database.ExecContext(ctx,
		`INSERT INTO practice_submissions(round_id, user_id, phase, response_text) VALUES($1, $2, $3, $4)`,
		roundID, user, input.Phase, input.ResponseText,
	)
	if err != nil {
		if strings.Contains(err.Error(), "duplicate key") {
			c.JSON(409, gin.H{"error": "You already submitted for this round and phase"})
			return
		}
		c.JSON(503, gin.H{"error": "Could not submit response"})
		return
	}

	c.JSON(200, gin.H{"phase": input.Phase, "status": "submitted"})
}

// --- SSE stream -------------------------------------------------------------

func (s *practiceService) stream(c *gin.Context) {
	database, user, ok := practiceActor(c)
	if !ok {
		return
	}
	groupID, err := strconv.ParseInt(c.Param("id"), 10, 64)
	if err != nil || groupID <= 0 {
		c.JSON(400, gin.H{"error": "Invalid group ID"})
		return
	}

	ctx, cancel := context.WithTimeout(c.Request.Context(), 5*time.Second)
	defer cancel()

	var isMember bool
	err = database.QueryRowContext(ctx,
		`SELECT EXISTS(SELECT 1 FROM practice_group_members WHERE group_id=$1 AND user_id=$2)`,
		groupID, user,
	).Scan(&isMember)
	if err != nil {
		c.JSON(503, gin.H{"error": "Could not check membership"})
		return
	}
	if !isMember {
		c.JSON(403, gin.H{"error": "Not a member of this group"})
		return
	}

	if !s.acquireStream(groupID) {
		c.Header("Retry-After", "5")
		c.JSON(429, gin.H{"error": "Too many live connections. Close another practice tab and try again."})
		return
	}
	defer s.releaseStream(groupID)

	c.Header("Content-Type", "text/event-stream")
	c.Header("Cache-Control", "no-cache, no-transform")
	c.Header("X-Accel-Buffering", "no")
	controller := http.NewResponseController(c.Writer)
	defer controller.SetWriteDeadline(time.Time{})

	send := func(event string, value any) bool {
		body, err := json.Marshal(value)
		if err != nil {
			return false
		}
		_ = controller.SetWriteDeadline(time.Now().Add(10 * time.Second))
		if _, err := fmt.Fprintf(c.Writer, "event: %s\ndata: %s\n\n", event, body); err != nil {
			return false
		}
		return controller.Flush() == nil
	}

	snap, err := s.buildSnapshot(c.Request.Context(), database, groupID, user)
	if err != nil {
		return
	}
	if !send("snapshot", snap) {
		return
	}

	ticker := time.NewTicker(2 * time.Second)
	defer ticker.Stop()
	hbTicker := time.NewTicker(30 * time.Second)
	defer hbTicker.Stop()

	lastPhase := ""
	lastRoundID := int64(0)

	for {
		select {
		case <-c.Request.Context().Done():
			return
		case <-hbTicker.C:
			if !send("heartbeat", map[string]any{"ts": time.Now().UTC()}) {
				return
			}
		case <-ticker.C:
			snap, err := s.buildSnapshot(c.Request.Context(), database, groupID, user)
			if err != nil {
				continue
			}
			if cr, ok := snap["current_round"].(*practiceRoundView); ok && cr != nil {
				if cr.Phase != lastPhase || cr.ID != lastRoundID {
					lastPhase = cr.Phase
					lastRoundID = cr.ID
					if !send("phase_changed", snap) {
						return
					}
					continue
				}
			}
		}
	}
}

func (s *practiceService) buildSnapshot(ctx context.Context, database *sql.DB, groupID, userID int64) (map[string]any, error) {
	group, err := s.fetchGroup(ctx, database, groupID)
	if err != nil {
		return nil, err
	}
	members, err := s.fetchMembers(ctx, database, groupID, userID)
	if err != nil {
		return nil, err
	}
	currentRound, submissions, progressLog, err := s.fetchRoundAndSubmissions(ctx, database, groupID, userID)
	if err != nil {
		return nil, err
	}
	return map[string]any{
		"group":         group,
		"members":       members,
		"current_round": currentRound,
		"submissions":   submissions,
		"progress_log":  progressLog,
	}, nil
}

// --- helper predicates -----------------------------------------------------------

func (s *practiceService) allMembersSubmitted(ctx context.Context, database *sql.DB, roundID, groupID int64) (bool, error) {
	var memberCount, submittedCount int
	err := database.QueryRowContext(ctx,
		`SELECT
		    (SELECT COUNT(*) FROM practice_group_members WHERE group_id=$1),
		    (SELECT COUNT(DISTINCT user_id) FROM practice_submissions WHERE round_id=$2 AND phase='initial')`,
		groupID, roundID,
	).Scan(&memberCount, &submittedCount)
	if err != nil {
		return false, err
	}
	return submittedCount >= memberCount, nil
}

func (s *practiceService) allMembersSubmittedTeachBack(ctx context.Context, database *sql.DB, roundID, groupID int64) (bool, error) {
	var memberCount, submittedCount int
	err := database.QueryRowContext(ctx,
		`SELECT
		    (SELECT COUNT(*) FROM practice_group_members WHERE group_id=$1),
		    (SELECT COUNT(DISTINCT user_id) FROM practice_submissions WHERE round_id=$2 AND phase='teach_back')`,
		groupID, roundID,
	).Scan(&memberCount, &submittedCount)
	if err != nil {
		return false, err
	}
	return submittedCount >= memberCount, nil
}

func (s *practiceService) evaluateBlindSubmissions(ctx context.Context, database *sql.DB, roundID int64, domain, question string, groupID int64) (*practice.GroupEvaluation, error) {
	rows, err := database.QueryContext(ctx, `
		SELECT m.user_id, COALESCE(s.response_text, ''),
		       CASE WHEN s.user_id IS NOT NULL THEN TRUE ELSE FALSE END
		FROM practice_group_members m
		LEFT JOIN practice_submissions s
		    ON s.round_id = $1 AND s.user_id = m.user_id AND s.phase = 'initial'
		WHERE m.group_id = $2
		ORDER BY m.user_id`,
		roundID, groupID,
	)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	input := practice.EvaluationInput{
		Domain:   domain,
		Question: question,
		Members:  make([]practice.Member, 0),
	}
	for rows.Next() {
		var userID int64
		var text string
		var submitted bool
		if err := rows.Scan(&userID, &text, &submitted); err != nil {
			return nil, err
		}
		input.Members = append(input.Members, practice.Member{
			MemberID:     userID,
			Submitted:    submitted,
			ResponseText: text,
		})
	}
	if rows.Err() != nil {
		return nil, rows.Err()
	}
	return s.AI.EvaluateGroupBlind(ctx, input)
}

func (s *practiceService) auditTeachBacks(ctx context.Context, database *sql.DB, roundID int64, domain, question string, groupID int64) (*practice.TeachBackAudit, error) {
	rows, err := database.QueryContext(ctx, `
		SELECT m.user_id, COALESCE(s.response_text, ''),
		       CASE WHEN s.user_id IS NOT NULL THEN TRUE ELSE FALSE END
		FROM practice_group_members m
		LEFT JOIN practice_submissions s
		    ON s.round_id = $1 AND s.user_id = m.user_id AND s.phase = 'teach_back'
		WHERE m.group_id = $2
		ORDER BY m.user_id`,
		roundID, groupID,
	)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	input := practice.TeachBackInput{
		Domain:     domain,
		Question:   question,
		TeachBacks: make([]practice.Member, 0),
	}
	for rows.Next() {
		var userID int64
		var text string
		var submitted bool
		if err := rows.Scan(&userID, &text, &submitted); err != nil {
			return nil, err
		}
		input.TeachBacks = append(input.TeachBacks, practice.Member{
			MemberID:     userID,
			Submitted:    submitted,
			ResponseText: text,
		})
	}
	if rows.Err() != nil {
		return nil, rows.Err()
	}
	return s.AI.AuditTeachBack(ctx, input)
}
