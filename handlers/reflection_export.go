package handlers

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"database/sql"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/url"
	"os"
	"strconv"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/gin-gonic/gin"
)

const (
	reflectionExportVersion = "l2e.reflections.v1"
	reflectionExportRows    = 512
	reflectionExportBytes   = 1 << 20
)

type reflectionWeek struct {
	Start        string `json:"start"`
	EndExclusive string `json:"end_exclusive"`
}

type exportedReflection struct {
	ID          string  `json:"log_id"`
	Date        string  `json:"log_date"`
	Summary     string  `json:"summary"`
	Challenges  string  `json:"challenges"`
	Learnings   string  `json:"learnings"`
	Completed   *bool   `json:"source_completed"`
	Activity    *string `json:"captured_activity"`
	TimetableID *string `json:"timetable_id"`
}

// RequireReflectionWeek validates the complete request before any database read.
// These are civil dates in Lagos, never instants converted between time zones.
func RequireReflectionWeek(c *gin.Context) {
	c.Header("Cache-Control", "private, no-store")
	req := c.Request
	q, err := url.ParseQuery(req.URL.RawQuery)
	if err != nil || len(q) != 2 || len(q["start"]) != 1 || len(q["end_exclusive"]) != 1 ||
		strings.Count(req.URL.RawQuery, "&") != 1 || req.ContentLength != 0 || len(req.TransferEncoding) != 0 {
		c.AbortWithStatus(http.StatusBadRequest)
		return
	}
	if req.Body != nil {
		var first [1]byte
		if n, err := req.Body.Read(first[:]); n != 0 || err != io.EOF {
			c.AbortWithStatus(http.StatusBadRequest)
			return
		}
	}
	week := reflectionWeek{Start: q.Get("start"), EndExclusive: q.Get("end_exclusive")}
	start, err := time.Parse(time.DateOnly, week.Start)
	if err != nil || start.Year() < 1 || start.Weekday() != time.Sunday ||
		len(week.EndExclusive) != len(time.DateOnly) || start.AddDate(0, 0, 7).Format(time.DateOnly) != week.EndExclusive {
		c.AbortWithStatus(http.StatusBadRequest)
		return
	}
	c.Set("reflection_week", week)
	c.Next()
}

// A stable server-only export key keeps the session owner opaque and independent
// of JWT rotation. Missing or reused keys disable only this endpoint.
func reflectionAccountBinding(id int64) string {
	secret := os.Getenv("L2E_REFLECTION_EXPORT_SECRET")
	if id <= 0 || len(strings.TrimSpace(secret)) < 32 || strings.TrimSpace(secret) == strings.TrimSpace(os.Getenv("JWT_SECRET")) {
		return ""
	}
	mac := hmac.New(sha256.New, []byte(secret))
	mac.Write([]byte(reflectionExportVersion + ":" + strconv.FormatInt(id, 10)))
	return base64.RawURLEncoding.EncodeToString(mac.Sum(nil))
}

func GetWeeklyReflectionExport(c *gin.Context) {
	weeklyReflectionExport(c, reflectionAccountBinding)
}

func weeklyReflectionExport(c *gin.Context, bind func(int64) string) {
	db := c.MustGet("db").(*sql.DB)
	id := c.GetInt64("user_id")
	week := c.MustGet("reflection_week").(reflectionWeek)
	account := bind(id)
	if account == "" {
		c.AbortWithStatus(http.StatusServiceUnavailable)
		return
	}
	ctx := c.Request.Context()
	reports, err := readReflectionWeek(ctx, db, id, week)
	if err != nil {
		c.AbortWithStatus(http.StatusServiceUnavailable)
		return
	}
	body, err := json.Marshal(gin.H{
		"version": reflectionExportVersion, "source": "l2e", "timezone": "Africa/Lagos",
		"account": account, "start": week.Start, "end_exclusive": week.EndExclusive,
		"reflection_coverage": "complete", "plan_coverage": "unknown", "reflections": reports,
	})
	if err != nil || len(body) > reflectionExportBytes {
		c.AbortWithStatus(http.StatusServiceUnavailable)
		return
	}
	// Recheck against a fresh snapshot after the entire response is buffered.
	var active bool
	err = db.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM users
        WHERE id=$1 AND COALESCE(is_suspended,FALSE)=FALSE)`, id).Scan(&active)
	if err != nil || ctx.Err() != nil {
		c.AbortWithStatus(http.StatusServiceUnavailable)
		return
	}
	if !active {
		c.AbortWithStatus(http.StatusUnauthorized)
		return
	}
	c.Data(http.StatusOK, "application/json; charset=utf-8", body)
}

// Match the consumer's Unicode whitespace test, including ASCII separators.
func blankExportText(s string) bool {
	return strings.TrimFunc(s, func(r rune) bool {
		return unicode.IsSpace(r) || (r >= 0x1c && r <= 0x1f)
	}) == ""
}

func readReflectionWeek(ctx context.Context, db *sql.DB, id int64, week reflectionWeek) ([]exportedReflection, error) {
	// An oversized field becomes a scan error, never a shortened value. The
	// extra row distinguishes a complete full week from overflow.
	rows, err := db.QueryContext(ctx, `
        SELECT l.id, to_char(l.log_date, 'YYYY-MM-DD'),
               CASE WHEN octet_length(l.summary) <= $5 THEN l.summary END,
               CASE WHEN octet_length(l.challenges) <= $5 THEN l.challenges END,
               CASE WHEN octet_length(l.learnings) <= $5 THEN l.learnings END,
               l.completed, l.activity_name,
               CASE WHEN EXISTS (SELECT 1 FROM timetable t
                    WHERE t.id=l.timetable_id AND t.user_id=l.user_id) THEN l.timetable_id END
        FROM activity_logs l
        WHERE l.user_id=$1 AND l.log_date >= $2::date AND l.log_date < $3::date
        ORDER BY l.log_date, l.id::text COLLATE "C"
        LIMIT $4`, id, week.Start, week.EndExclusive, reflectionExportRows+1, reflectionExportBytes)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	reports := make([]exportedReflection, 0)
	rawBytes := 0
	for rows.Next() {
		if len(reports) == reflectionExportRows {
			return nil, errors.New("too many reflections")
		}
		var report exportedReflection
		var logID int64
		var link *int64
		if err := rows.Scan(&logID, &report.Date, &report.Summary, &report.Challenges, &report.Learnings,
			&report.Completed, &report.Activity, &link); err != nil {
			return nil, err
		}
		rawBytes += len(report.Summary) + len(report.Challenges) + len(report.Learnings)
		if rawBytes > reflectionExportBytes || logID <= 0 || blankExportText(report.Summary) ||
			!utf8.ValidString(report.Summary) || !utf8.ValidString(report.Challenges) || !utf8.ValidString(report.Learnings) {
			return nil, errors.New("invalid reflection")
		}
		report.ID = strconv.FormatInt(logID, 10)
		if report.Activity != nil {
			if !utf8.ValidString(*report.Activity) {
				return nil, errors.New("invalid activity")
			}
			if blankExportText(*report.Activity) {
				report.Activity = nil
			}
		}
		if link != nil {
			if *link <= 0 {
				return nil, errors.New("invalid timetable reference")
			}
			value := strconv.FormatInt(*link, 10)
			report.TimetableID = &value
		}
		reports = append(reports, report)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return reports, nil
}
