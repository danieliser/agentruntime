package api

import "github.com/gin-gonic/gin"

// RegisterRoutes wires up all HTTP and WebSocket routes.
func RegisterRoutes(r *gin.Engine, s *Server) {
	r.GET("/health", s.handleHealth)

	v1 := r.Group("/api/v1")
	v1.Use(s.requireAuth())
	{
		v1.GET("/capabilities", s.handleV1Capabilities)
		v1.GET("/plugins", s.handleV1Plugins)
		v1.PUT("/skill-bundles/:digest", s.handleV1PutSkillBundle)
		v1.POST("/sessions", s.handleV1CreateSession)
		v1.GET("/sessions", s.handleV1ListSessions)
		v1.GET("/sessions/:id", s.handleV1GetSession)
		v1.DELETE("/sessions/:id", s.handleV1PurgeSession)
		v1.POST("/sessions/purge", s.handleV1PurgeSessions)
		v1.GET("/sessions/:id/files", s.handleV1ListFiles)
		v1.GET("/sessions/:id/files/*path", s.handleV1DownloadFile)
		v1.GET("/sessions/:id/media/:sha", s.handleV1DownloadMedia)
		v1.GET("/sessions/:id/receipt", s.handleV1GetTerminalReceipt)
		v1.GET("/sessions/:id/result", s.handleV1GetStructuredResult)
		v1.POST("/sessions/:id/resume-state", s.handleV1CreateResumeState)
		v1.GET("/sessions/:id/resume-state", s.handleV1GetLatestResumeState)
		v1.GET("/sessions/:id/traces", s.handleV1SessionTraces)
		v1.POST("/sessions/:id/resume", s.handleV1ResumeSession)
		v1.POST("/sessions/:id/input", s.handleV1NativeInput)
		v1.GET("/sessions/:id/approvals", s.handleV1PendingApprovals)
		v1.POST("/sessions/:id/approvals", s.handleV1ApprovalDecision)
		v1.GET("/sessions/:id/questions", s.handleV1PendingQuestions)
		v1.POST("/sessions/:id/questions", s.handleV1QuestionAnswer)
		v1.POST("/sessions/:id/interrupt", s.handleV1NativeInterrupt)
		v1.POST("/sessions/:id/cancel", s.handleV1NativeCancel)
		v1.POST("/sessions/:id/terminate", s.handleV1NativeTerminate)
		v1.GET("/sessions/:id/events", s.handleV1EventReplay)
		v1.GET("/ws/sessions/:id/events", s.handleV1EventStream)
		v1.POST("/resume-states", s.handleV1UploadResumeState)
		v1.GET("/resume-states/:id", s.handleV1DownloadResumeState)
	}

	chats := r.Group("/chats")
	chats.Use(s.requireAuth())
	{
		chats.POST("", s.handleCreateChat)
		chats.GET("", s.handleListChats)
		chats.GET("/:name", s.handleGetChat)
		chats.POST("/:name/messages", s.handleSendMessage)
		chats.POST("/:name/attach", s.handleChatAttach)
		chats.GET("/:name/messages", s.handleGetChatMessages)
		chats.PATCH("/:name/config", s.handleUpdateChatConfig)
		chats.DELETE("/:name", s.handleDeleteChat)
	}

	// Embedded dashboard — baked into the binary, works from any working directory.
	r.StaticFS("/dashboard", DashboardHandler())

	// Redirect root and unmatched routes to dashboard.
	r.NoRoute(func(c *gin.Context) {
		if c.Request.URL.Path == "/" {
			c.Redirect(301, "/dashboard/")
			return
		}
		c.JSON(404, gin.H{"error": "not found"})
	})
}
