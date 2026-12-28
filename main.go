package main

import (
    "database/sql"
    "log"
    "os"
    "slices"

    "github.com/gin-gonic/gin"
    "github.com/joho/godotenv"

    "L2EStudyLink/db"
    "L2EStudyLink/handlers"
    "L2EStudyLink/middleware"
)

func main() {
    if err := godotenv.Load(); err != nil {
        log.Println("Warning: .env file not found, using system environment")
    }

    if err := db.InitDB(); err != nil {
        log.Fatal("Failed to connect to database:", err)
    }
    defer db.CloseDB()

    router := newRouter(db.DB)

    port := os.Getenv("PORT")
    if port == "" {
        port = os.Getenv("SERVER_PORT")
    }
    if port == "" {
        port = "8080"
    }

    log.Printf("Server starting on :%s", port)
    if err := router.Run(":" + port); err != nil {
        log.Fatal("Failed to start server:", err)
    }
}

// The server and authorization tests use the same complete route registration.
func newRouter(database *sql.DB) *gin.Engine {
    // Apply both privacy protections before authentication can reject a request.
    privatePaths := []string{"/api/v1/login", "/api/v1/reflections/binding", "/api/v1/reflections/export"}
    router := gin.New()
    router.Use(gin.LoggerWithConfig(gin.LoggerConfig{SkipPaths: privatePaths}), gin.Recovery())

    router.Use(func(c *gin.Context) {
        if slices.Contains(privatePaths, c.Request.URL.Path) {
            c.Header("Cache-Control", "private, no-store")
        }
        c.Set("db", database)
        c.Next()
    })

    // Static assets (CSS, JS, images)
    router.Static("/static", "./static")
    handlers.RegisterVoiceRoutes(router)
    router.StaticFile("/sw.js", "./static/sw.js")

    // Static HTML pages
    router.LoadHTMLGlob("templates/*.html")
    
    router.GET("/", func(c *gin.Context) {
        c.HTML(200, "landing.html", nil)
    })
    router.GET("/learn", func(c *gin.Context) { c.HTML(200, "learn.html", nil) })
    router.GET("/learn/:slug", func(c *gin.Context) { c.HTML(200, "article.html", nil) })
    
    router.GET("/skills", func(c *gin.Context) { c.HTML(200, "skills.html", nil) })
    router.GET("/availability", func(c *gin.Context) { c.HTML(200, "availability.html", nil) })
    router.GET("/dashboard", func(c *gin.Context) {
        c.HTML(200, "dashboard.html", nil)
    })
    
    router.GET("/search-page", func(c *gin.Context) {
        c.HTML(200, "search-page.html", nil)
    })
    
    router.GET("/my-bookings", func(c *gin.Context) {
        c.HTML(200, "my-bookings.html", nil)
    })
    
    router.GET("/admin", func(c *gin.Context) {
        c.HTML(200, "admin.html", nil)
    })

    router.GET("/page/forgot-password", func(c *gin.Context) {
    c.HTML(200, "forgot-password.html", nil)
    })
    
    router.GET("/page/reset-password", func(c *gin.Context) {
        c.HTML(200, "reset-password.html", nil)
    })
        
    router.GET("/timetable", func(c *gin.Context) {
        c.HTML(200, "timetable.html", nil)
    })
    
    router.GET("/reflections", func(c *gin.Context) {
        c.HTML(200, "reflections.html", nil)
    })
    router.GET("/portfolio", func(c *gin.Context) {
        c.HTML(200, "portfolio.html", nil)
    })
    router.GET("/u/:handle", func(c *gin.Context) {
        c.HTML(200, "portfolio.html", nil)
    })
    router.GET("/planner", middleware.PageAuthRequired, handlers.PlannerPage)
    router.GET("/focus", middleware.PageAuthRequired, handlers.FocusPage)
    router.GET("/buddies", middleware.PageAuthRequired, handlers.BuddyPage)
    router.GET("/masterclasses", middleware.PageAuthRequired, handlers.MasterclassPage)
    router.GET("/masterclass", middleware.PageAuthRequired, handlers.MasterclassPage)
    router.GET("/projects", func(c *gin.Context) {
        c.HTML(200, "projects.html", nil)
    })
    
    router.GET("/page/:name", func(c *gin.Context) {
        name := c.Param("name")
        switch name {
        case "login", "signup", "forgot-password", "reset-password", "landing", "dashboard", "skills", "availability", "search-page", "my-bookings", "admin", "timetable", "reflections", "portfolio", "planner", "focus", "buddy", "masterclass", "projects", "learn", "article":
            c.HTML(200, name+".html", nil)
        default:
            c.Status(404)
        }
    })

    // API routes
    router.GET("/health", func(c *gin.Context) {
        c.JSON(200, gin.H{
            "status":  "ok",
            "message": "L2EStudyLink is running",
        })
    })

    api := router.Group("/api/v1")
    {
        api.POST("/signup", handlers.Signup)
        api.POST("/login", handlers.Login)
        api.POST("/forgot-password", handlers.ForgotPassword)
        api.POST("/reset-password", handlers.ResetPassword)
        api.POST("/logout", handlers.Logout)
        api.GET("/ping", func(c *gin.Context) {
            c.JSON(200, gin.H{"message": "pong"})
        })
        api.GET("/booking-clock", handlers.GetBookingClock)
        api.GET("/search", handlers.SearchTutors)
        api.GET("/search-with-availability", handlers.SearchTutorsWithAvailability)
        api.GET("/tutors/:id", handlers.GetTutorProfile)
        api.GET("/articles", handlers.ListLearningArticles)
        api.GET("/articles/:slug", handlers.GetLearningArticle)
        api.GET("/articles/:slug/comments", handlers.ListLearningComments)
        api.GET("/portfolio/:handle", handlers.GetPublicPortfolio)

        protected := api.Group("/")
        protected.Use(middleware.AuthRequired)
        {
            handlers.RegisterFocusRoutes(protected)
            handlers.RegisterNotificationRoutes(protected)
            protected.GET("/masterclasses", handlers.ListMasterclasses)
            protected.POST("/masterclasses", handlers.CreateMasterclass)
            protected.POST("/masterclasses/:id/rsvp", handlers.ReserveMasterclass)
            protected.DELETE("/masterclasses/:id/rsvp", handlers.CancelMasterclassReservation)
            protected.PUT("/masterclasses/:id/cancel", handlers.CancelMasterclass)
            protected.GET("/buddies", handlers.ListBuddies)
            protected.POST("/buddies/request", handlers.RequestBuddy)
            protected.POST("/buddies/respond", handlers.RespondBuddy)
            protected.GET("/reflections/retention", handlers.GetReflectionRetention)
            protected.GET("/me", handlers.GetProfile)
            protected.GET("/me/streaks", handlers.GetUserStreaks)
            protected.GET("/planner/week", handlers.GetPlannerWeek)
            protected.POST("/planner/analyze", handlers.AnalyzePlannerWeek)
            protected.GET("/portfolio/me", handlers.GetMyPortfolio)
            protected.PUT("/portfolio/handle", handlers.ClaimPortfolioHandle)
            protected.PUT("/portfolio/visibility", handlers.SetPortfolioVisibility)
            protected.POST("/articles/:slug/comments", handlers.AddLearningComment)
            protected.POST("/session/migrate", handlers.MigrateSession)
            protected.PUT("/profile", handlers.UpdateProfile)
            protected.PUT("/me/product-emails", handlers.SetProductEmails)
            protected.POST("/skills", handlers.AddSkill)
            protected.DELETE("/skills/:skill", handlers.RemoveSkill)
            protected.PUT("/skills/:skill", handlers.EditSkill)
            protected.GET("/availability", handlers.GetAvailability)
            protected.PUT("/availability", handlers.SetAvailability)
            protected.POST("/bookings", handlers.CreateBooking)
            protected.GET("/bookings", handlers.GetMyBookings)
            protected.DELETE("/bookings/:id", handlers.CancelBooking)
            protected.PUT("/bookings/:id/status", handlers.UpdateBookingStatus)
            protected.PUT("/bookings/:id/outcome", handlers.CompleteBooking)
            protected.POST("/bookings/:id/reviews", handlers.CreateReview)
            admin := protected.Group("/admin")
            admin.Use(middleware.AdminRequired)
            admin.GET("/stats", handlers.AdminStats)
            admin.GET("/users", handlers.AdminUsers)
            admin.GET("/product-email-audience", handlers.ProductEmailAudience)
            admin.GET("/product-email-audience.csv", handlers.ExportProductEmailAudience)
            admin.DELETE("/users/:id", handlers.AdminDeleteUser)
            admin.PUT("/users/:id/suspend", handlers.AdminToggleSuspend)
            admin.GET("/bookings", handlers.AdminBookings)
            admin.POST("/articles", handlers.PublishLearningArticle)
            admin.DELETE("/articles/comments/:id", handlers.RemoveLearningComment)
            
            // Timetable routes
            protected.GET("/timetable", handlers.GetTimetable)
            protected.POST("/timetable", handlers.AddTimeBlock)
            protected.DELETE("/timetable/:id", handlers.DeleteTimeBlock)
            protected.POST("/reflections", handlers.RequireReflectionAccount, handlers.AddReflection)
            protected.GET("/reflections", handlers.RequireReflectionAccount, handlers.GetReflections)
            protected.GET("/reflections/binding", handlers.RequireBindingRequest, handlers.RequireReflectionAccount, handlers.GetReflectionBinding)
            protected.GET("/reflections/export", handlers.RequireReflectionWeek, handlers.RequireReflectionAccount, handlers.GetWeeklyReflectionExport)
            protected.GET("/collaboration/preferences", handlers.GetCollaborationPreference)
            protected.PUT("/collaboration/preferences", handlers.SetCollaborationPreference)
            protected.GET("/collaborators", handlers.ListCollaborators)
            protected.GET("/projects", handlers.ListProjects)
            protected.POST("/projects", handlers.CreateProject)
            protected.GET("/projects/:id", handlers.GetProject)
            protected.PUT("/projects/:id/status", handlers.SetProjectStatus)
            protected.POST("/projects/:id/requests", handlers.CreateProjectRequest)
            protected.GET("/project-requests", handlers.ListProjectRequests)
            protected.PUT("/project-requests/:id/status", handlers.RespondProjectRequest)
        }
    }

    return router
}
