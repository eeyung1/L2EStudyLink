package handlers

import (
	"database/sql"
	"log"
	"net/http"
	"strconv"
    "time"
    "strings"

	"github.com/gin-gonic/gin"
)

type TimeBlock struct {
	ID        int    `json:"id"`
	DayOfWeek int    `json:"day_of_week"`
	StartTime string `json:"start_time"`
	EndTime   string `json:"end_time"`
	Activity  string `json:"activity"`
	Goal      string `json:"goal"`
}

type ActivityLog struct {
	ID          int    `json:"id"`
	TimetableID int    `json:"timetable_id"`
	LogDate     string `json:"log_date"`
	Summary     string `json:"summary"`
	Challenges  string `json:"challenges"`
	Learnings   string `json:"learnings"`
	Completed   bool   `json:"completed"`
	AudioURL    string `json:"audio_url,omitempty"`
}

func GetTimetable(c *gin.Context) {
	userID := c.GetInt64("user_id")
	db := c.MustGet("db").(*sql.DB)

	rows, err := db.QueryContext(c.Request.Context(), `
        SELECT id, day_of_week, to_char(start_time, 'HH24:MI'), to_char(end_time, 'HH24:MI'), activity, COALESCE(goal, '')
        FROM timetable
        WHERE user_id = $1
        ORDER BY day_of_week, start_time
    `, userID)

	if err != nil {
		log.Printf("GetTimetable query: %v", err)
		c.JSON(http.StatusInternalServerError, gin.H{"error": "Unable to load timetable"})
		return
	}
	defer rows.Close()

	blocks := make([]TimeBlock, 0)
	for rows.Next() {
		var b TimeBlock
		if err := rows.Scan(&b.ID, &b.DayOfWeek, &b.StartTime, &b.EndTime, &b.Activity, &b.Goal); err != nil {
			log.Printf("GetTimetable scan: %v", err)
			c.JSON(http.StatusInternalServerError, gin.H{"error": "Unable to load timetable"})
			return
		}
		blocks = append(blocks, b)
	}

	if err := rows.Err(); err != nil {
		log.Printf("GetTimetable rows: %v", err)
		c.JSON(http.StatusInternalServerError, gin.H{"error": "Unable to load timetable"})
		return
	}
	c.JSON(http.StatusOK, blocks)
}

func AddTimeBlock(c *gin.Context) {
	userID := c.GetInt64("user_id")
	db := c.MustGet("db").(*sql.DB)

	var input TimeBlock
	if err := c.ShouldBindJSON(&input); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
		return
	}

	id, err := createTimeBlock(c.Request.Context(), db, userID, input)
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "Failed to add time block"})
		return
	}

	c.JSON(http.StatusCreated, gin.H{"message": "Time block added", "id": id})
}

func DeleteTimeBlock(c *gin.Context) {
	userID := c.GetInt64("user_id")
	blockID, err := strconv.ParseInt(c.Param("id"), 10, 32)
	if err != nil {
		c.JSON(http.StatusNotFound, gin.H{"error": "Time block not found"})
		return
	}
	db := c.MustGet("db").(*sql.DB)

	ctx := c.Request.Context()
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		c.JSON(http.StatusServiceUnavailable, gin.H{"error": "Deletion is unavailable. Please try again."})
		return
	}
	defer tx.Rollback()
	if _, err = tx.ExecContext(ctx, "LOCK TABLE activity_logs IN SHARE ROW EXCLUSIVE MODE"); err != nil || !reflectionRetentionReady(ctx, tx) {
		c.JSON(http.StatusServiceUnavailable, gin.H{"error": "Reflection retention could not be verified. Your block is unchanged."})
		return
	}
	at, err := lockTimetableRule(ctx, tx, userID, blockID)
	if err == sql.ErrNoRows {
		c.JSON(http.StatusNotFound, gin.H{"error": "Time block not found"})
		return
	}
	if err == nil {
		// Capture the actual deleted row, including nullable legacy fields.
		err = tx.QueryRowContext(ctx, `
			WITH removed AS (
				DELETE FROM timetable WHERE id=$2 AND user_id=$1 RETURNING *
			)
			INSERT INTO timetable_versions (user_id, rule_id, kind, effective_from,
				day_of_week, start_time, end_time, activity, goal)
			SELECT user_id, id, 'deleted', $3, day_of_week, start_time, end_time, activity, goal
			FROM removed RETURNING rule_id`, userID, blockID, at).Scan(&blockID)
	}
	if err != nil || tx.Commit() != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "Could not confirm deletion"})
		return
	}
	c.JSON(http.StatusOK, gin.H{"message": "Deleted"})
}

func AddReflection(c *gin.Context) {
	userID := c.GetInt64("user_id")
	db := c.MustGet("db").(*sql.DB)

	var input ActivityLog
	if err := c.ShouldBindJSON(&input); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
		return
	}

	// 1. Verify user owns the timetable block and snapshot activity name
	var activityName string
	err := db.QueryRowContext(c.Request.Context(), `
		SELECT activity FROM timetable WHERE id = $1 AND user_id = $2
	`, input.TimetableID, userID).Scan(&activityName)
	if err == sql.ErrNoRows {
		c.JSON(http.StatusNotFound, gin.H{"error": "Time block not found"})
		return
	}
	if err != nil {
		log.Printf("AddReflection check block: %v", err)
		c.JSON(http.StatusInternalServerError, gin.H{"error": "Failed to save reflection"})
		return
	}

    if strings.TrimSpace(input.Summary)=="" || len([]rune(input.Summary))>2000 || len([]rune(input.Challenges))>1000 || len([]rune(input.Learnings))>1000 {
        c.JSON(400,gin.H{"error":"Add a summary under 2000 characters; challenges and learnings must be under 1000 characters"});return
    }
    if _,err:=time.Parse("2006-01-02",input.LogDate);err!=nil {c.JSON(400,gin.H{"error":"Choose a valid reflection date"});return}
    if input.AudioURL!="" && (!voiceOwned(c,input.AudioURL)||!voiceExists(input.AudioURL)) {
        c.JSON(400,gin.H{"error":"Choose a recording uploaded by your account"});return
    }

	// 2. Check if a reflection already exists for this block, user, and date
	var existingID int64
	err = db.QueryRowContext(c.Request.Context(), `
		SELECT id FROM activity_logs
		WHERE timetable_id = $1 AND user_id = $2 AND log_date = $3::date
	`, input.TimetableID, userID, input.LogDate).Scan(&existingID)

	if err == nil {
		// Existing reflection: update it, keeping the originally captured activity name
		_, err = db.ExecContext(c.Request.Context(), `
			UPDATE activity_logs
			SET summary = $1, challenges = $2, learnings = $3,
			    audio_url = COALESCE(NULLIF($4, ''), audio_url),
			    completed = true
			WHERE id = $5 AND user_id = $6
		`, input.Summary, input.Challenges, input.Learnings, input.AudioURL, existingID, userID)
		if err != nil {
			log.Printf("AddReflection update: %v", err)
			c.JSON(http.StatusInternalServerError, gin.H{"error": "Failed to save reflection"})
			return
		}
		c.JSON(http.StatusOK, gin.H{"message": "Reflection updated", "id": existingID})
		return
	} else if err != sql.ErrNoRows {
		log.Printf("AddReflection check existing: %v", err)
		c.JSON(http.StatusInternalServerError, gin.H{"error": "Failed to save reflection"})
		return
	}

	// 3. New reflection: insert with captured activity_name snapshot
	var newID int64
	err = db.QueryRowContext(c.Request.Context(), `
		INSERT INTO activity_logs (timetable_id, user_id, log_date, summary, challenges, learnings, audio_url, completed, activity_name)
		VALUES ($1, $2, $3::date, $4, $5, $6, $7, true, $8)
		RETURNING id
	`, input.TimetableID, userID, input.LogDate, input.Summary, input.Challenges, input.Learnings, input.AudioURL, activityName).Scan(&newID)
	if err != nil {
		// Handle concurrent insert race condition gracefully
		var raceID int64
		retryErr := db.QueryRowContext(c.Request.Context(), `
			SELECT id FROM activity_logs
			WHERE timetable_id = $1 AND user_id = $2 AND log_date = $3::date
		`, input.TimetableID, userID, input.LogDate).Scan(&raceID)
		if retryErr == nil {
			_, updateErr := db.ExecContext(c.Request.Context(), `
				UPDATE activity_logs
				SET summary = $1, challenges = $2, learnings = $3,
				    audio_url = COALESCE(NULLIF($4, ''), audio_url), completed = true
				WHERE id = $5 AND user_id = $6
			`, input.Summary, input.Challenges, input.Learnings, input.AudioURL, raceID, userID)
			if updateErr == nil {
				c.JSON(http.StatusOK, gin.H{"message": "Reflection updated", "id": raceID})
				return
			}
		}
		log.Printf("AddReflection insert: %v", err)
		c.JSON(http.StatusInternalServerError, gin.H{"error": "Failed to save reflection"})
		return
	}

	c.JSON(http.StatusCreated, gin.H{"message": "Reflection saved", "id": newID})
}

func GetReflections(c *gin.Context) {
    c.Header("Cache-Control", "private, no-store")
	userID := c.GetInt64("user_id")
	db := c.MustGet("db").(*sql.DB)

	rows, err := db.QueryContext(c.Request.Context(), `
        SELECT al.id, al.timetable_id, to_char(al.log_date, 'YYYY-MM-DD'), al.summary,
               al.challenges, al.learnings, al.completed, COALESCE(al.audio_url, ''),
               COALESCE(NULLIF(al.activity_name, ''), t.activity, ''),
               COALESCE(t.day_of_week, EXTRACT(DOW FROM al.log_date)::int),
               COALESCE(to_char(t.start_time, 'HH24:MI'), ''), COALESCE(to_char(t.end_time, 'HH24:MI'), '')
        FROM activity_logs al
        LEFT JOIN timetable t ON al.timetable_id = t.id AND t.user_id = al.user_id
        WHERE al.user_id = $1
        ORDER BY al.log_date DESC
    `, userID)

	if err != nil {
		log.Printf("GetReflections query: %v", err)
		c.JSON(http.StatusInternalServerError, gin.H{"error": "Unable to load reflections"})
		return
	}
	defer rows.Close()

	reflections := make([]gin.H, 0)
	for rows.Next() {
		var id int
		var timetableID *int
		var logDate string
		var summary, challenges, learnings string
		var completed bool
		var audioURL string
		var activity string
		var dayOfWeek int
		var startTime, endTime string

		if err := rows.Scan(&id, &timetableID, &logDate, &summary, &challenges, &learnings, &completed, &audioURL,
			&activity, &dayOfWeek, &startTime, &endTime); err != nil {
			log.Printf("GetReflections scan: %v", err)
			c.JSON(http.StatusInternalServerError, gin.H{"error": "Unable to load reflections"})
			return
		}

		reflections = append(reflections, gin.H{
			"id":            id,
			"timetable_id":  timetableID,
			"log_date":      logDate,
			"summary":       summary,
			"challenges":    challenges,
			"learnings":     learnings,
			"completed":     completed,
			"audio_url":     audioURL,
			"activity":      activity,
			"activity_name": activity,
			"day_of_week":   dayOfWeek,
			"start_time":    startTime,
			"end_time":      endTime,
		})
	}

	if err := rows.Err(); err != nil {
		log.Printf("GetReflections rows: %v", err)
		c.JSON(http.StatusInternalServerError, gin.H{"error": "Unable to load reflections"})
		return
	}
	c.JSON(http.StatusOK, reflections)
}
