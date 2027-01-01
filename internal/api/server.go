package api

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/edgelite/edgeagent-hub/internal/agent"
	"github.com/edgelite/edgeagent-hub/internal/config"
	"github.com/edgelite/edgeagent-hub/internal/messaging"
	"github.com/edgelite/edgeagent-hub/internal/models"
	"github.com/edgelite/edgeagent-hub/internal/observability"
	"github.com/edgelite/edgeagent-hub/internal/offline"
	"github.com/edgelite/edgeagent-hub/internal/orchestrator"
	"github.com/edgelite/edgeagent-hub/internal/ota"
	"github.com/edgelite/edgeagent-hub/internal/security"
	"github.com/edgelite/edgeagent-hub/internal/storage"
	"github.com/labstack/echo/v4"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/promhttp"
	"github.com/sirupsen/logrus"
	"os"
	"path/filepath"
)

// Server 是管理 API 服务器
type Server struct {
	cfg              *config.Config
	store            *storage.Store
	bridge           *messaging.Bridge
	registry         *agent.Registry
	orchestrator     *orchestrator.Engine
	otaManager       *ota.Manager
	offlineMgr       *offline.Manager
	authService      *security.AuthService
	rateLimiter      *security.RateLimiter
	loginProtector   *security.LoginProtector
	tokenRevocation  *security.TokenRevocationList
	builtinLLM       *agent.BuiltinLLM
	loginRateLimiter *security.RateLimiter // 登录/刷新专用更严格限流 (SEC-09)
	metrics          *observability.Metrics
	healthChecker    *observability.HealthChecker
	promRegistry     *prometheus.Registry
	logger           *logrus.Entry
}

// NewServer 创建 API 服务器
func NewServer(
	cfg *config.Config,
	store *storage.Store,
	bridge *messaging.Bridge,
	registry *agent.Registry,
	orch *orchestrator.Engine,
	otaMgr *ota.Manager,
	offlineMgr *offline.Manager,
	authSvc *security.AuthService,
	rl *security.RateLimiter,
	lp *security.LoginProtector,
	metrics *observability.Metrics,
	hc *observability.HealthChecker,
	promReg *prometheus.Registry,
	logger *logrus.Entry,
) *Server {
	// 登录/刷新接口独立限流: 10 次/分钟 (SEC-09)
	loginRL := security.NewRateLimiter(10, time.Minute)
	return &Server{
		cfg:              cfg,
		store:            store,
		bridge:           bridge,
		registry:         registry,
		orchestrator:     orch,
		otaManager:       otaMgr,
		offlineMgr:       offlineMgr,
		authService:      authSvc,
		rateLimiter:      rl,
		loginProtector:   lp,
		loginRateLimiter: loginRL,
		metrics:          metrics,
		healthChecker:    hc,
		promRegistry:     promReg,
		logger:           logger,
	}
}

// SetTokenRevocation 接入 Token 撤销列表 (SEC-05)
func (s *Server) SetTokenRevocation(trl *security.TokenRevocationList) {
	s.tokenRevocation = trl
}

// SetBuiltinLLM 注入内置 LLM 引擎（用于 LLM 配置热更新, ARCH-07）
func (s *Server) SetBuiltinLLM(llm *agent.BuiltinLLM) {
	s.builtinLLM = llm
}

// SetupRoutes 设置所有 API 路由
func (s *Server) SetupRoutes(e *echo.Echo) {
	// 健康探针 (不需要认证)
	e.GET("/health/live", s.handleLiveness)
	e.GET("/health/ready", s.handleReadiness)
	e.GET("/health/startup", s.handleStartup)

	// Prometheus 指标 (不需要认证)
	e.GET(s.cfg.Observability.MetricsPath, s.handleMetrics)

	// 前端静态文件 (Vue SPA, build output: web/dist/)
	e.Static("/assets", "web/dist/assets")
	e.File("/favicon.svg", "web/dist/favicon.svg")
	e.GET("/", func(c echo.Context) error {
		return c.File("web/dist/index.html")
	})
	// SPA 回退: 所有非 API 路由返回 index.html
	// 关键修复 (BUG-04)：使用实际请求路径 c.Request().URL.Path，
	// 而非 c.Path()（Echo 中恒等于路由模式 "/*"），未知 API 路由返回 JSON 404
	e.GET("/*", func(c echo.Context) error {
		reqPath := c.Request().URL.Path
		if strings.HasPrefix(reqPath, "/api/") || strings.HasPrefix(reqPath, "/health") || reqPath == "/metrics" {
			return c.JSON(http.StatusNotFound, map[string]string{
				"error":  "not found",
				"path":   reqPath,
				"method": c.Request().Method,
			})
		}
		return c.File("web/dist/index.html")
	})

	// 认证（登录/刷新挂载独立限流组: 10 次/分钟, SEC-09）
	authGroup := e.Group("/api/v1/auth", s.loginRateLimitMiddleware)
	authGroup.POST("/login", s.handleLogin)
	authGroup.POST("/refresh", s.handleRefreshToken)
	// 登出（需认证，吊销当前 Token）
	e.POST("/api/v1/auth/logout", s.handleLogout, s.authMiddleware)

	// API v1 组 (需要认证)
	v1 := e.Group("/api/v1", s.authMiddleware, s.rateLimitMiddleware)

	// 数据接入（标准传感器上报接口, BUG-08：补齐前端文档指引的 /data/ingest 路由）
	v1.POST("/data/ingest", s.handleDataIngest)

	// 模型管理
	v1.GET("/models", s.handleListModels)
	v1.POST("/models/load", s.handleLoadModel, s.requirePermission(security.PermModelLoad))
	v1.POST("/models/upload", s.handleUploadModel, s.requirePermission(security.PermModelLoad))
	v1.POST("/models/unload", s.handleUnloadModel, s.requirePermission(security.PermModelUnload))
	v1.POST("/models/switch", s.handleSwitchModel, s.requirePermission(security.PermModelSwitch))
	v1.POST("/models/rollback", s.handleRollbackModel, s.requirePermission(security.PermModelRollback))
	v1.GET("/models/llm-config", s.handleGetLLMConfig)
	v1.PUT("/models/llm-config", s.handleUpdateLLMConfig, s.requirePermission(security.PermModelLoad))
	v1.POST("/models/llm-config/test", s.handleTestLLMConnection, s.requirePermission(security.PermModelLoad))

	// 编排管理
	v1.GET("/workflows", s.handleListWorkflows)
	v1.POST("/workflows", s.handleCreateWorkflow, s.requirePermission(security.PermWorkflowCreate))
	v1.PUT("/workflows/:id", s.handleUpdateWorkflow, s.requirePermission(security.PermWorkflowUpdate))
	v1.POST("/workflows/:id/trigger", s.handleTriggerWorkflow, s.requirePermission(security.PermWorkflowTrigger))
	v1.GET("/workflows/executions", s.handleListExecutions)
	v1.GET("/workflows/executions/:id", s.handleGetExecution)

	// 设备管理
	v1.GET("/devices", s.handleListDevices)

	// 告警管理
	v1.GET("/alerts", s.handleListAlerts)
	v1.PUT("/alerts/:id/ack", s.handleAckAlert, s.requirePermission(security.PermAlertAck))
	v1.PUT("/alerts/:id/resolve", s.handleResolveAlert, s.requirePermission(security.PermAlertAck))

	// 知识管理
	v1.POST("/knowledge/upload", s.handleKnowledgeUpload, s.requirePermission(security.PermKnowledgeUpload))
	v1.GET("/knowledge/search", s.handleKnowledgeSearch, s.requirePermission(security.PermKnowledgeSearch))
	v1.GET("/knowledge/documents", s.handleListKnowledgeDocs)

	// OTA 管理
	v1.POST("/ota/check", s.handleOTACheck, s.requirePermission(security.PermOTACheck))
	v1.POST("/ota/apply", s.handleOTAApply, s.requirePermission(security.PermOTAApply))
	v1.GET("/ota/tasks", s.handleListOTATasks, s.requirePermission(security.PermOTACheck))

	// 系统监控
	v1.GET("/system/health", s.handleSystemHealth, s.requirePermission(security.PermSystemHealth))
	v1.GET("/system/metrics", s.handleSystemMetrics, s.requirePermission(security.PermSystemMetrics))
	v1.POST("/system/offline-mode", s.handleSetOfflineMode, s.requirePermission(security.PermSystemHealth))
	v1.GET("/system/logs/export", s.handleExportLogs, s.requirePermission(security.PermAuditLogs))  // SEC-01: 迁入认证+RBAC
	v1.POST("/system/backup", s.handleSystemBackup, s.requirePermission(security.PermUserManage))   // SEC-01: 迁入认证+RBAC
	v1.POST("/system/restore", s.handleSystemRestore, s.requirePermission(security.PermUserManage)) // SEC-01: 迁入认证+RBAC

	// 对话交互
	v1.POST("/chat", s.handleChat, s.requirePermission(security.PermChat))

	// 审计日志
	v1.GET("/audit/logs", s.handleAuditLogs, s.requirePermission(security.PermAuditLogs))

	// 安全管理
	v1.GET("/security/users", s.handleListUsers, s.requirePermission(security.PermUserManage))
	v1.POST("/security/users", s.handleCreateUser, s.requirePermission(security.PermUserManage))
	v1.DELETE("/security/users/:username", s.handleDeleteUser, s.requirePermission(security.PermUserManage))
	v1.POST("/auth/change-password", s.handleChangePassword)
	v1.POST("/security/users/:username/reset", s.handleResetUserPassword, s.requirePermission(security.PermUserManage))

	// 智能体管理
	v1.GET("/agents", s.handleListAgents)
	// SEC-04: 注册接口补齐 RBAC 权限（防止 viewer 覆盖内置智能体）
	v1.POST("/agents/register", s.handleRegisterAgent, s.requirePermission(security.PermUserManage))
}

// ── 中间件 ──

// authMiddleware JWT 认证中间件
func (s *Server) authMiddleware(next echo.HandlerFunc) echo.HandlerFunc {
	return func(c echo.Context) error {
		// 跳过认证的路径已在路由设置时排除
		authHeader := c.Request().Header.Get("Authorization")
		if authHeader == "" {
			return c.JSON(http.StatusUnauthorized, map[string]string{"error": "missing authorization header"})
		}

		parts := strings.SplitN(authHeader, " ", 2)
		if len(parts) != 2 || parts[0] != "Bearer" {
			return c.JSON(http.StatusUnauthorized, map[string]string{"error": "invalid authorization format"})
		}

		// SEC-11: 严格校验 Access Token 类型（防止 refresh token 冒充访问令牌）
		claims, err := s.authService.ValidateAccessToken(parts[1])
		if err != nil {
			return c.JSON(http.StatusUnauthorized, map[string]string{"error": "invalid token"})
		}

		// SEC-05: 检查 Token 是否已被撤销（登出/改密后立即失效）
		if s.tokenRevocation != nil {
			hash := security.HashToken(parts[1])
			if s.tokenRevocation.IsRevoked(hash, claims.Username, claims.IssuedAt.Time) {
				return c.JSON(http.StatusUnauthorized, map[string]string{"error": "token has been revoked"})
			}
		}

		// 存储用户信息到上下文
		c.Set("username", claims.Username)
		c.Set("role", claims.Role)
		return next(c)
	}
}

// loginRateLimitMiddleware 登录/刷新接口专用限流中间件 (SEC-09)
func (s *Server) loginRateLimitMiddleware(next echo.HandlerFunc) echo.HandlerFunc {
	return func(c echo.Context) error {
		ip := c.RealIP()
		if !s.loginRateLimiter.Allow(ip) {
			return c.JSON(http.StatusTooManyRequests, map[string]string{"error": "too many login attempts, please wait a minute"})
		}
		return next(c)
	}
}

// rateLimitMiddleware 请求限流中间件
func (s *Server) rateLimitMiddleware(next echo.HandlerFunc) echo.HandlerFunc {
	return func(c echo.Context) error {
		ip := c.RealIP()
		if !s.rateLimiter.Allow(ip) {
			return c.JSON(http.StatusTooManyRequests, map[string]string{"error": "rate limit exceeded"})
		}
		return next(c)
	}
}

// requirePermission 权限检查中间件
func (s *Server) requirePermission(perm security.Permission) echo.MiddlewareFunc {
	return func(next echo.HandlerFunc) echo.HandlerFunc {
		return func(c echo.Context) error {
			role, ok := c.Get("role").(models.Role)
			if !ok {
				return c.JSON(http.StatusForbidden, map[string]string{"error": "no role context"})
			}
			if !security.HasPermission(role, perm) {
				return c.JSON(http.StatusForbidden, map[string]string{"error": "insufficient permissions"})
			}
			return next(c)
		}
	}
}

// ── 健康探针 ──

func (s *Server) handleLiveness(c echo.Context) error {
	return c.JSON(http.StatusOK, s.healthChecker.Liveness())
}

func (s *Server) handleReadiness(c echo.Context) error {
	return c.JSON(http.StatusOK, s.healthChecker.Readiness())
}

func (s *Server) handleStartup(c echo.Context) error {
	return c.JSON(http.StatusOK, s.healthChecker.Startup())
}

// ── Prometheus 指标 ──

func (s *Server) handleMetrics(c echo.Context) error {
	handler := promhttp.HandlerFor(s.promRegistry, promhttp.HandlerOpts{})
	handler.ServeHTTP(c.Response(), c.Request())
	return nil
}

// ── 认证 ──

type loginRequest struct {
	Username string `json:"username"`
	Password string `json:"password"`
}

func (s *Server) handleLogin(c echo.Context) error {
	var req loginRequest
	if err := c.Bind(&req); err != nil {
		return c.JSON(http.StatusBadRequest, map[string]string{"error": "invalid request"})
	}

	// 检查锁定
	if s.loginProtector.IsLocked(req.Username) {
		return c.JSON(http.StatusLocked, map[string]string{"error": "account locked, try later"})
	}

	// 查找用户
	user, err := s.store.GetUser(req.Username)
	if err != nil {
		s.loginProtector.RecordFailure(req.Username)
		_ = s.store.RecordLoginAttempt(req.Username, c.RealIP(), false)
		return c.JSON(http.StatusUnauthorized, map[string]string{"error": "invalid credentials"})
	}

	// 验证密码
	if !security.CheckPassword(req.Password, user.PasswordHash) {
		s.loginProtector.RecordFailure(req.Username)
		_ = s.store.RecordLoginAttempt(req.Username, c.RealIP(), false)
		return c.JSON(http.StatusUnauthorized, map[string]string{"error": "invalid credentials"})
	}

	// 生成 Token
	accessToken, err := s.authService.GenerateAccessToken(user.Username, user.Role)
	if err != nil {
		return c.JSON(http.StatusInternalServerError, map[string]string{"error": "failed to generate token"})
	}

	refreshToken, err := s.authService.GenerateRefreshToken(user.Username, user.Role)
	if err != nil {
		return c.JSON(http.StatusInternalServerError, map[string]string{"error": "failed to generate token"})
	}

	s.loginProtector.RecordSuccess(req.Username)
	_ = s.store.RecordLoginAttempt(req.Username, c.RealIP(), true)
	_ = s.store.UpdateLastLogin(user.Username)

	// 审计日志
	_ = s.store.SaveAudit(&models.AuditEntry{
		Timestamp: time.Now(),
		Actor:     user.Username,
		Action:    "login",
		Resource:  "auth",
		IP:        c.RealIP(),
	})

	return c.JSON(http.StatusOK, map[string]string{
		"access_token":  accessToken,
		"refresh_token": refreshToken,
		"token_type":    "Bearer",
		"role":          string(user.Role),
	})
}

func (s *Server) handleRefreshToken(c echo.Context) error {
	var req struct {
		RefreshToken string `json:"refresh_token"`
	}
	if err := c.Bind(&req); err != nil {
		return c.JSON(http.StatusBadRequest, map[string]string{"error": "invalid request"})
	}

	// SEC-11: 严格校验 Refresh Token 类型（防止 access token 无限续签）
	claims, err := s.authService.ValidateRefreshToken(req.RefreshToken)
	if err != nil {
		return c.JSON(http.StatusUnauthorized, map[string]string{"error": "invalid refresh token"})
	}

	// SEC-05: 校验 Refresh Token 是否已被撤销
	if s.tokenRevocation != nil {
		hash := security.HashToken(req.RefreshToken)
		if s.tokenRevocation.IsRevoked(hash, claims.Username, claims.IssuedAt.Time) {
			return c.JSON(http.StatusUnauthorized, map[string]string{"error": "refresh token has been revoked"})
		}
	}

	accessToken, err := s.authService.GenerateAccessToken(claims.Username, claims.Role)
	if err != nil {
		return c.JSON(http.StatusInternalServerError, map[string]string{"error": "failed to generate token"})
	}

	return c.JSON(http.StatusOK, map[string]string{
		"access_token": accessToken,
		"token_type":   "Bearer",
	})
}

// handleLogout 登出并吊销当前 Token (SEC-05)
func (s *Server) handleLogout(c echo.Context) error {
	authHeader := c.Request().Header.Get("Authorization")
	parts := strings.SplitN(authHeader, " ", 2)
	if len(parts) == 2 && s.tokenRevocation != nil {
		username, _ := c.Get("username").(string)
		claims, err := s.authService.ValidateAccessToken(parts[1])
		expiry := time.Now().Add(30 * time.Minute) // 兜底: access token 最长有效期
		if err == nil {
			expiry = claims.ExpiresAt.Time
			username = claims.Username
		}
		s.tokenRevocation.RevokeToken(parts[1], expiry)
		_ = s.store.SaveAudit(&models.AuditEntry{
			Timestamp: time.Now(),
			Actor:     username,
			Action:    "auth:logout",
			Resource:  "auth",
			IP:        c.RealIP(),
		})
	}
	return c.JSON(http.StatusOK, map[string]string{"status": "logged_out"})
}

// handleUploadModel 处理模型文件上传
func (s *Server) handleUploadModel(c echo.Context) error {
	file, err := c.FormFile("file")
	if err != nil {
		return c.JSON(http.StatusBadRequest, map[string]string{"error": "no file provided"})
	}

	// SEC-08: 扩展名白名单 + 大小上限 (2GB)
	maxModelSize := int64(2 << 30)
	ext := strings.ToLower(filepath.Ext(file.Filename))
	if ext != ".onnx" && ext != ".gguf" {
		return c.JSON(http.StatusBadRequest, map[string]string{"error": "unsupported file type: only .onnx / .gguf allowed"})
	}
	if file.Size > maxModelSize {
		return c.JSON(http.StatusBadRequest, map[string]string{"error": "file too large: max 2GB"})
	}

	// 获取表单参数
	modelID := c.FormValue("model_id")
	if modelID == "" {
		modelID = strings.TrimSuffix(file.Filename, filepath.Ext(file.Filename))
	}

	// 确定模型类型和目录
	modelType := "onnx"
	modelDir := s.cfg.Inference.ONNX.ModelDir
	if modelDir == "" {
		modelDir = "models/onnx"
	}
	if ext == ".gguf" {
		modelType = "gguf"
		modelDir = "models/llm"
	}

	// 确保目录存在
	if err := os.MkdirAll(modelDir, 0o750); err != nil {
		return c.JSON(http.StatusInternalServerError, map[string]string{"error": fmt.Sprintf("failed to create model dir: %v", err)})
	}

	// 保存文件（filepath.Base 防路径穿越）
	safeName := filepath.Base(file.Filename)
	dst := filepath.Join(modelDir, safeName)
	src, err := file.Open()
	if err != nil {
		return c.JSON(http.StatusInternalServerError, map[string]string{"error": err.Error()})
	}
	defer src.Close()

	out, err := os.Create(dst)
	if err != nil {
		return c.JSON(http.StatusInternalServerError, map[string]string{"error": err.Error()})
	}
	defer out.Close()

	// SEC-08: 流式复制使用 io.LimitReader 限制最大字节数
	if _, err := io.Copy(out, io.LimitReader(src, maxModelSize+1)); err != nil {
		return c.JSON(http.StatusInternalServerError, map[string]string{"error": err.Error()})
	}

	// 获取文件大小
	stat, _ := os.Stat(dst)
	var sizeBytes int64
	if stat != nil {
		sizeBytes = stat.Size()
	}

	// 写入数据库
	now := time.Now()
	m := &models.ModelInfo{
		ID:        modelID,
		Name:      modelID,
		Version:   "1.0.0",
		Type:      modelType,
		FilePath:  dst,
		Partition: s.cfg.OTA.ActivePartition,
		Active:    false,
		SizeBytes: sizeBytes,
		LoadedAt:  &now,
	}
	if err := s.store.SaveModel(m); err != nil {
		return c.JSON(http.StatusInternalServerError, map[string]string{"error": fmt.Sprintf("failed to save model: %v", err)})
	}

	// 如果是 ONNX 模型，尝试通过 NATS 通知 sidecar 加载
	if modelType == "onnx" {
		subject := "agent.onnx.load"
		payload, _ := json.Marshal(map[string]string{"model_id": modelID, "file_path": dst})
		_, natsErr := s.bridge.RequestNATS(subject, payload, 5*time.Second)
		if natsErr != nil {
			// sidecar 离线，数据库层面已加载
			_ = s.store.SaveAudit(&models.AuditEntry{
				Timestamp: time.Now(),
				Actor:     getUsername(c),
				Action:    "model:upload",
				Resource:  modelID,
				IP:        c.RealIP(),
			})
			return c.JSON(http.StatusOK, map[string]any{
				"status":    "uploaded",
				"model_id":  modelID,
				"file_path": dst,
				"warning":   "sidecar offline, model saved to database. Start sidecar to enable inference.",
			})
		}
	}

	_ = s.store.SaveAudit(&models.AuditEntry{
		Timestamp: time.Now(),
		Actor:     getUsername(c),
		Action:    "model:upload",
		Resource:  modelID,
		IP:        c.RealIP(),
	})

	return c.JSON(http.StatusCreated, map[string]any{
		"status":    "uploaded",
		"model_id":  modelID,
		"file_path": dst,
		"type":      modelType,
		"size":      sizeBytes,
	})
}

// handleGetLLMConfig 获取 LLM API 配置
func (s *Server) handleGetLLMConfig(c echo.Context) error {
	return c.JSON(http.StatusOK, map[string]any{
		"api_enabled":   s.cfg.Inference.LLM.APIEnabled,
		"api_base_url":  s.cfg.Inference.LLM.APIBaseURL,
		"api_model":     s.cfg.Inference.LLM.APIModel,
		"api_key":       maskAPIKey(s.cfg.Inference.LLM.APIKey),
		"has_api_key":   s.cfg.Inference.LLM.APIKey != "",
		"temperature":   s.cfg.Inference.LLM.Temperature,
		"max_tokens":    s.cfg.Inference.LLM.MaxTokens,
		"system_prompt": s.cfg.Inference.LLM.APISystemPrompt,
	})
}

// handleUpdateLLMConfig 更新 LLM API 配置
// ARCH-07: 持久化到 data/llm_config.json 并即时热更新 builtinLLM 客户端，无需重启
func (s *Server) handleUpdateLLMConfig(c echo.Context) error {
	var req struct {
		APIEnabled   *bool    `json:"api_enabled"`
		APIBaseURL   *string  `json:"api_base_url"`
		APIKey       *string  `json:"api_key"`
		APIModel     *string  `json:"api_model"`
		Temperature  *float64 `json:"temperature"`
		MaxTokens    *int     `json:"max_tokens"`
		SystemPrompt *string  `json:"system_prompt"`
	}
	if err := c.Bind(&req); err != nil {
		return c.JSON(http.StatusBadRequest, map[string]string{"error": "invalid request"})
	}

	if req.APIEnabled != nil {
		s.cfg.Inference.LLM.APIEnabled = *req.APIEnabled
	}
	if req.APIBaseURL != nil {
		s.cfg.Inference.LLM.APIBaseURL = *req.APIBaseURL
	}
	if req.APIKey != nil && *req.APIKey != "" {
		s.cfg.Inference.LLM.APIKey = *req.APIKey
	}
	if req.APIModel != nil {
		s.cfg.Inference.LLM.APIModel = *req.APIModel
	}
	if req.Temperature != nil {
		s.cfg.Inference.LLM.Temperature = *req.Temperature
	}
	if req.MaxTokens != nil {
		s.cfg.Inference.LLM.MaxTokens = *req.MaxTokens
	}
	if req.SystemPrompt != nil && *req.SystemPrompt != "" {
		s.cfg.Inference.LLM.APISystemPrompt = *req.SystemPrompt
	}

	// 持久化到磁盘（重启后配置不丢失）
	if err := s.persistLLMConfig(); err != nil {
		s.logger.Warnf("Failed to persist LLM config: %v", err)
	}

	// 热更新内置 LLM 客户端（保存即刻生效）
	s.rebuildLLMApiClient()

	_ = s.store.SaveAudit(&models.AuditEntry{
		Timestamp: time.Now(),
		Actor:     getUsername(c),
		Action:    "llm_config:update",
		Resource:  "llm_api",
		IP:        c.RealIP(),
	})

	return c.JSON(http.StatusOK, map[string]any{
		"status":       "updated",
		"message":      "配置已保存并即时生效，无需重启服务",
		"api_enabled":  s.cfg.Inference.LLM.APIEnabled,
		"api_base_url": s.cfg.Inference.LLM.APIBaseURL,
		"api_model":    s.cfg.Inference.LLM.APIModel,
		"has_api_key":  s.cfg.Inference.LLM.APIKey != "",
	})
}

// handleTestLLMConnection 测试 LLM API 连通性（UX-07）
func (s *Server) handleTestLLMConnection(c echo.Context) error {
	start := time.Now()
	client := agent.NewLLMApiClient(
		s.cfg.Inference.LLM.APIBaseURL,
		s.cfg.Inference.LLM.APIKey,
		s.cfg.Inference.LLM.APIModel,
		s.cfg.Inference.LLM.APISystemPrompt,
		s.cfg.Inference.LLM.Temperature,
		32, // 测试用少量 token
		s.cfg.Inference.LLM.APITimeout.Duration,
	)
	resp, err := client.Chat("ping", "")
	elapsed := time.Since(start).Milliseconds()
	if err != nil {
		return c.JSON(http.StatusOK, map[string]any{
			"success":    false,
			"error":      err.Error(),
			"elapsed_ms": elapsed,
		})
	}
	return c.JSON(http.StatusOK, map[string]any{
		"success":    true,
		"model":      s.cfg.Inference.LLM.APIModel,
		"reply":      resp,
		"elapsed_ms": elapsed,
	})
}

// llmConfigPath 返回 LLM 运行时配置持久化路径
func (s *Server) llmConfigPath() string {
	return filepath.Join("data", "llm_config.json")
}

// persistLLMConfig 将 LLM 运行时配置持久化到磁盘
func (s *Server) persistLLMConfig() error {
	if err := os.MkdirAll("data", 0o750); err != nil {
		return err
	}
	data, err := json.Marshal(map[string]any{
		"api_enabled":   s.cfg.Inference.LLM.APIEnabled,
		"api_base_url":  s.cfg.Inference.LLM.APIBaseURL,
		"api_key":       s.cfg.Inference.LLM.APIKey,
		"api_model":     s.cfg.Inference.LLM.APIModel,
		"temperature":   s.cfg.Inference.LLM.Temperature,
		"max_tokens":    s.cfg.Inference.LLM.MaxTokens,
		"system_prompt": s.cfg.Inference.LLM.APISystemPrompt,
	})
	if err != nil {
		return err
	}
	return os.WriteFile(s.llmConfigPath(), data, 0600)
}

// LoadLLMRuntimeConfig 启动时加载持久化的 LLM 运行时配置（main.go 调用）
func (s *Server) LoadLLMRuntimeConfig() {
	data, err := os.ReadFile(s.llmConfigPath())
	if err != nil {
		return // 无持久化配置，使用 config.yaml 默认值
	}
	var saved map[string]any
	if err := json.Unmarshal(data, &saved); err != nil {
		s.logger.Warnf("Failed to parse saved LLM config: %v", err)
		return
	}
	if v, ok := saved["api_enabled"].(bool); ok {
		s.cfg.Inference.LLM.APIEnabled = v
	}
	if v, ok := saved["api_base_url"].(string); ok && v != "" {
		s.cfg.Inference.LLM.APIBaseURL = v
	}
	if v, ok := saved["api_key"].(string); ok && v != "" {
		s.cfg.Inference.LLM.APIKey = v
	}
	if v, ok := saved["api_model"].(string); ok && v != "" {
		s.cfg.Inference.LLM.APIModel = v
	}
	if v, ok := saved["temperature"].(float64); ok {
		s.cfg.Inference.LLM.Temperature = v
	}
	if v, ok := saved["max_tokens"].(float64); ok {
		s.cfg.Inference.LLM.MaxTokens = int(v)
	}
	if v, ok := saved["system_prompt"].(string); ok && v != "" {
		s.cfg.Inference.LLM.APISystemPrompt = v
	}
	s.logger.Info("Loaded persisted LLM runtime config from data/llm_config.json")
}

// RebuildLLMApiClient 用当前配置重建 builtinLLM 的 API 客户端（线程安全，main.go 启动时调用）
func (s *Server) RebuildLLMApiClient() {
	s.rebuildLLMApiClient()
}

// rebuildLLMApiClient 用当前配置重建 builtinLLM 的 API 客户端（线程安全）
func (s *Server) rebuildLLMApiClient() {
	if s.builtinLLM == nil {
		return
	}
	if s.cfg.Inference.LLM.APIEnabled && s.cfg.Inference.LLM.APIBaseURL != "" {
		client := agent.NewLLMApiClient(
			s.cfg.Inference.LLM.APIBaseURL,
			s.cfg.Inference.LLM.APIKey,
			s.cfg.Inference.LLM.APIModel,
			s.cfg.Inference.LLM.APISystemPrompt,
			s.cfg.Inference.LLM.Temperature,
			s.cfg.Inference.LLM.MaxTokens,
			s.cfg.Inference.LLM.APITimeout.Duration,
		)
		s.builtinLLM.SetAPIClient(client)
	} else {
		s.builtinLLM.SetAPIClient(nil)
	}
}

// maskAPIKey 掩码 API Key
func maskAPIKey(key string) string {
	if key == "" {
		return ""
	}
	if len(key) <= 8 {
		return strings.Repeat("*", len(key))
	}
	return key[:4] + strings.Repeat("*", len(key)-8) + key[len(key)-4:]
}

// ── 模型管理 ──

func (s *Server) handleListModels(c echo.Context) error {
	modelList, err := s.store.ListModels()
	if err != nil {
		return c.JSON(http.StatusInternalServerError, map[string]string{"error": err.Error()})
	}
	if modelList == nil {
		modelList = []models.ModelInfo{}
	}
	return c.JSON(http.StatusOK, map[string]any{"models": modelList})
}

func (s *Server) handleLoadModel(c echo.Context) error {
	var req struct {
		ModelID  string `json:"model_id"`
		FilePath string `json:"file_path"`
	}
	if err := c.Bind(&req); err != nil {
		return c.JSON(http.StatusBadRequest, map[string]string{"error": "invalid request"})
	}

	// 先写入数据库
	now := time.Now()
	modelType := "onnx"
	if strings.HasSuffix(req.FilePath, ".gguf") {
		modelType = "gguf"
	}
	m := &models.ModelInfo{
		ID:        req.ModelID,
		Name:      req.ModelID,
		Version:   "1.0.0",
		Type:      modelType,
		FilePath:  req.FilePath,
		Partition: "A",
		Active:    false,
		LoadedAt:  &now,
	}
	if err := s.store.SaveModel(m); err != nil {
		return c.JSON(http.StatusInternalServerError, map[string]string{"error": fmt.Sprintf("failed to save model: %v", err)})
	}

	// 尝试通过 NATS 通知 sidecar 加载，失败不阻塞（sidecar 可离线）
	subject := "agent.onnx.load"
	payload, _ := json.Marshal(map[string]string{"model_id": req.ModelID, "file_path": req.FilePath})
	_, natsErr := s.bridge.RequestNATS(subject, payload, 5*time.Second)
	if natsErr != nil {
		// sidecar 离线，数据库层面已加载，返回部分成功
		_ = s.store.SaveAudit(&models.AuditEntry{
			Timestamp: time.Now(),
			Actor:     getUsername(c),
			Action:    "model:load",
			Resource:  req.ModelID,
			IP:        c.RealIP(),
		})
		return c.JSON(http.StatusOK, map[string]string{"status": "loaded", "warning": "sidecar offline, model registered in database"})
	}

	_ = s.store.SaveAudit(&models.AuditEntry{
		Timestamp: time.Now(),
		Actor:     getUsername(c),
		Action:    "model:load",
		Resource:  req.ModelID,
		IP:        c.RealIP(),
	})

	return c.JSON(http.StatusOK, map[string]string{"status": "loaded"})
}

func (s *Server) handleUnloadModel(c echo.Context) error {
	var req struct {
		ModelID string `json:"model_id"`
	}
	if err := c.Bind(&req); err != nil {
		return c.JSON(http.StatusBadRequest, map[string]string{"error": "invalid request"})
	}

	// 尝试通过 NATS 通知 sidecar 卸载，失败不阻塞
	subject := "agent.onnx.unload"
	payload, _ := json.Marshal(map[string]string{"model_id": req.ModelID})
	_, natsErr := s.bridge.RequestNATS(subject, payload, 5*time.Second)

	// 无论 sidecar 是否在线，都从数据库中删除模型记录
	if err := s.store.DeleteModel(req.ModelID); err != nil {
		return c.JSON(http.StatusInternalServerError, map[string]string{"error": fmt.Sprintf("failed to delete model: %v", err)})
	}

	_ = s.store.SaveAudit(&models.AuditEntry{
		Timestamp: time.Now(),
		Actor:     getUsername(c),
		Action:    "model:unload",
		Resource:  req.ModelID,
		IP:        c.RealIP(),
	})

	if natsErr != nil {
		return c.JSON(http.StatusOK, map[string]string{"status": "unloaded", "warning": "sidecar offline, model removed from database"})
	}
	return c.JSON(http.StatusOK, map[string]string{"status": "unloaded"})
}

func (s *Server) handleSwitchModel(c echo.Context) error {
	var req struct {
		ModelID string `json:"model_id"`
	}
	if err := c.Bind(&req); err != nil {
		return c.JSON(http.StatusBadRequest, map[string]string{"error": "invalid request"})
	}

	activated, err := s.store.ToggleModel(req.ModelID)
	if err != nil {
		return c.JSON(http.StatusInternalServerError, map[string]string{"error": err.Error()})
	}

	_ = s.store.SaveAudit(&models.AuditEntry{
		Timestamp: time.Now(),
		Actor:     getUsername(c),
		Action:    "model:switch",
		Resource:  req.ModelID,
		IP:        c.RealIP(),
	})

	action := "deactivated"
	if activated {
		action = "activated"
	}
	return c.JSON(http.StatusOK, map[string]string{"status": action})
}

func (s *Server) handleRollbackModel(c echo.Context) error {
	if err := s.otaManager.Rollback(); err != nil {
		return c.JSON(http.StatusInternalServerError, map[string]string{"error": err.Error()})
	}
	return c.JSON(http.StatusOK, map[string]string{"status": "rolled_back"})
}

// ── 编排管理 ──

func (s *Server) handleListWorkflows(c echo.Context) error {
	wfList := s.orchestrator.ListWorkflows()
	if wfList == nil {
		wfList = []*models.Workflow{}
	}
	return c.JSON(http.StatusOK, map[string]any{"workflows": wfList})
}

func (s *Server) handleCreateWorkflow(c echo.Context) error {
	var wf models.Workflow
	if err := c.Bind(&wf); err != nil {
		return c.JSON(http.StatusBadRequest, map[string]string{"error": "invalid request"})
	}

	s.orchestrator.AddWorkflow(&wf)

	// 持久化
	data, _ := json.Marshal(wf)
	_ = s.store.SaveWorkflow(wf.Name, data)

	return c.JSON(http.StatusCreated, wf)
}

func (s *Server) handleUpdateWorkflow(c echo.Context) error {
	name := c.Param("id")
	var wf models.Workflow
	if err := c.Bind(&wf); err != nil {
		return c.JSON(http.StatusBadRequest, map[string]string{"error": "invalid request"})
	}
	wf.Name = name
	s.orchestrator.AddWorkflow(&wf)

	data, _ := json.Marshal(wf)
	_ = s.store.SaveWorkflow(name, data)

	return c.JSON(http.StatusOK, wf)
}

func (s *Server) handleTriggerWorkflow(c echo.Context) error {
	name := c.Param("id")
	var triggerData map[string]any
	if err := c.Bind(&triggerData); err != nil {
		triggerData = make(map[string]any)
	}

	execution, err := s.orchestrator.Trigger(name, triggerData)
	if err != nil {
		return c.JSON(http.StatusBadRequest, map[string]string{"error": err.Error()})
	}

	return c.JSON(http.StatusAccepted, execution)
}

func (s *Server) handleListExecutions(c echo.Context) error {
	execList := s.orchestrator.ListExecutions()
	if execList == nil {
		execList = []*models.WorkflowExecution{}
	}
	return c.JSON(http.StatusOK, map[string]any{"executions": execList})
}

func (s *Server) handleGetExecution(c echo.Context) error {
	id := c.Param("id")
	exec, ok := s.orchestrator.GetExecution(id)
	if !ok {
		return c.JSON(http.StatusNotFound, map[string]string{"error": "execution not found"})
	}
	return c.JSON(http.StatusOK, exec)
}

// ── 设备管理 ──

func (s *Server) handleListDevices(c echo.Context) error {
	agentList := s.registry.List()
	if agentList == nil {
		agentList = []models.AgentInfo{}
	}
	// 将智能体映射为设备视角
	devices := make([]map[string]any, 0, len(agentList))
	for _, a := range agentList {
		deviceType := string(a.Type)
		if a.Endpoint == "internal" {
			deviceType = "internal"
		}
		devices = append(devices, map[string]any{
			"id":           a.ID,
			"type":         deviceType,
			"endpoint":     a.Endpoint,
			"capabilities": a.Capabilities,
			"status":       a.Status,
		})
	}
	return c.JSON(http.StatusOK, map[string]any{"devices": devices, "agents": agentList})
}

// ── 告警管理 ──

func (s *Server) handleListAlerts(c echo.Context) error {
	status := c.QueryParam("status")
	// PERF-06: 支持 limit/offset 分页参数（默认 50）
	limit := parseIntQueryParam(c.QueryParam("limit"), 50, 1, 500)
	offset := parseIntQueryParam(c.QueryParam("offset"), 0, 0, 1<<30)

	alertList, err := s.store.GetAlerts(status, limit, offset)
	if err != nil {
		return c.JSON(http.StatusInternalServerError, map[string]string{"error": err.Error()})
	}
	if alertList == nil {
		alertList = []models.Alert{}
	}
	total, err := s.store.CountAlerts(status)
	if err != nil {
		total = int64(len(alertList))
	}
	return c.JSON(http.StatusOK, map[string]any{
		"alerts": alertList,
		"total":  total,
		"limit":  limit,
		"offset": offset,
	})
}

// parseIntQueryParam 解析整型查询参数并做边界裁剪
func parseIntQueryParam(raw string, def, min, max int) int {
	if raw == "" {
		return def
	}
	v, err := strconv.Atoi(raw)
	if err != nil {
		return def
	}
	if v < min {
		return min
	}
	if v > max {
		return max
	}
	return v
}

// handleResolveAlert 标记告警为已解决（UX-08：告警闭环处置）
func (s *Server) handleResolveAlert(c echo.Context) error {
	id := c.Param("id")
	resolvedBy := getUsername(c)

	if err := s.store.ResolveAlert(id, resolvedBy); err != nil {
		return c.JSON(http.StatusInternalServerError, map[string]string{"error": err.Error()})
	}

	_ = s.store.SaveAudit(&models.AuditEntry{
		Timestamp: time.Now(),
		Actor:     resolvedBy,
		Action:    "alert:resolve",
		Resource:  id,
		IP:        c.RealIP(),
	})

	return c.JSON(http.StatusOK, map[string]string{"status": "resolved"})
}

func (s *Server) handleAckAlert(c echo.Context) error {
	id := c.Param("id")
	ackedBy := getUsername(c)

	if err := s.store.AckAlert(id, ackedBy); err != nil {
		return c.JSON(http.StatusInternalServerError, map[string]string{"error": err.Error()})
	}

	_ = s.store.SaveAudit(&models.AuditEntry{
		Timestamp: time.Now(),
		Actor:     ackedBy,
		Action:    "alert:ack",
		Resource:  id,
		IP:        c.RealIP(),
	})

	return c.JSON(http.StatusOK, map[string]string{"status": "acked"})
}

// ── 知识管理 ──

func (s *Server) handleKnowledgeUpload(c echo.Context) error {
	file, err := c.FormFile("file")
	if err != nil {
		return c.JSON(http.StatusBadRequest, map[string]string{"error": "no file provided"})
	}

	// UX-05/SEC-08: 扩展名白名单与后端解析能力严格一致，如实返回错误
	ext := strings.ToLower(filepath.Ext(file.Filename))
	if ext != ".txt" && ext != ".md" {
		return c.JSON(http.StatusBadRequest, map[string]string{
			"error": fmt.Sprintf("不支持的文档格式 %s：内置知识引擎当前仅支持 .txt / .md（PDF/CSV 请先转换为文本格式后上传）", ext),
		})
	}
	// SEC-08: 大小上限 10MB
	const maxKnowledgeSize = int64(10 << 20)
	if file.Size > maxKnowledgeSize {
		return c.JSON(http.StatusBadRequest, map[string]string{"error": "文件过大：知识文档最大支持 10MB"})
	}

	// 保存到知识库目录（防止路径穿越）
	knowledgeDir := "data/knowledge"
	if err := os.MkdirAll(knowledgeDir, 0o750); err != nil {
		return c.JSON(http.StatusInternalServerError, map[string]string{"error": err.Error()})
	}

	// 清理文件名，防止目录穿越攻击
	safeName := filepath.Base(file.Filename)
	dst := filepath.Join(knowledgeDir, safeName)
	src, err := file.Open()
	if err != nil {
		return c.JSON(http.StatusInternalServerError, map[string]string{"error": err.Error()})
	}
	defer src.Close()

	out, err := os.Create(dst)
	if err != nil {
		return c.JSON(http.StatusInternalServerError, map[string]string{"error": err.Error()})
	}
	defer out.Close()

	if _, err := io.Copy(out, io.LimitReader(src, maxKnowledgeSize+1)); err != nil {
		return c.JSON(http.StatusInternalServerError, map[string]string{"error": err.Error()})
	}

	// 通过 NATS 通知 RAG 服务索引文档
	subject := "agent.rag.index"
	payload, _ := json.Marshal(map[string]string{"file_path": dst})
	_ = s.bridge.PublishNATS(subject, payload)

	return c.JSON(http.StatusCreated, map[string]string{"status": "uploaded", "file": filepath.Base(file.Filename)})
}

// handleListKnowledgeDocs 列出知识库已上传文档（UX-05）
func (s *Server) handleListKnowledgeDocs(c echo.Context) error {
	knowledgeDir := "data/knowledge"
	entries, err := os.ReadDir(knowledgeDir)
	if err != nil {
		return c.JSON(http.StatusOK, map[string]any{"documents": []any{}})
	}
	docs := make([]map[string]any, 0)
	for _, entry := range entries {
		if entry.IsDir() {
			continue
		}
		ext := strings.ToLower(filepath.Ext(entry.Name()))
		if ext != ".txt" && ext != ".md" {
			continue
		}
		info, err := entry.Info()
		if err != nil {
			continue
		}
		docs = append(docs, map[string]any{
			"name":       entry.Name(),
			"size_bytes": info.Size(),
			"indexed":    true,
			"updated_at": info.ModTime(),
		})
	}
	return c.JSON(http.StatusOK, map[string]any{"documents": docs})
}

func (s *Server) handleKnowledgeSearch(c echo.Context) error {
	query := c.QueryParam("q")
	if query == "" {
		return c.JSON(http.StatusBadRequest, map[string]string{"error": "missing query parameter 'q'"})
	}

	// 通过 NATS 请求 RAG 检索
	subject := "agent.rag.search"
	payload, _ := json.Marshal(map[string]string{"query": query})

	msg, err := s.bridge.RequestNATS(subject, payload, 10*time.Second)
	if err != nil {
		// RAG Agent 离线时返回空结果而非报错
		return c.JSON(http.StatusOK, map[string]any{"results": []any{}, "message": "RAG 检索服务当前不可用，知识库引擎未启动或已离线"})
	}

	var result any
	if err := json.Unmarshal(msg.Data, &result); err != nil {
		return c.JSON(http.StatusOK, map[string]any{"results": []any{}, "message": "RAG 检索服务返回异常"})
	}
	return c.JSON(http.StatusOK, result)
}

// ── OTA 管理 ──

func (s *Server) handleOTACheck(c echo.Context) error {
	var req struct {
		ModelName string `json:"model_name"`
		Version   string `json:"version"`
	}
	if err := c.Bind(&req); err != nil {
		return c.JSON(http.StatusBadRequest, map[string]string{"error": "invalid request"})
	}

	task, err := s.otaManager.CheckUpdate(context.Background(), req.ModelName, req.Version)
	if err != nil {
		return c.JSON(http.StatusInternalServerError, map[string]string{"error": err.Error()})
	}

	return c.JSON(http.StatusOK, task)
}

func (s *Server) handleOTAApply(c echo.Context) error {
	var req struct {
		TaskID      string `json:"task_id"`
		DownloadURL string `json:"download_url"`
	}
	if err := c.Bind(&req); err != nil {
		return c.JSON(http.StatusBadRequest, map[string]string{"error": "invalid request"})
	}

	// 异步执行 OTA
	go func() {
		tasks, _ := s.otaManager.ListTasks(100)
		for _, t := range tasks {
			if t.ID == req.TaskID {
				_ = s.otaManager.ApplyUpdate(context.Background(), &t, req.DownloadURL)
				break
			}
		}
	}()

	return c.JSON(http.StatusAccepted, map[string]string{"status": "applying"})
}

func (s *Server) handleListOTATasks(c echo.Context) error {
	taskList, err := s.otaManager.ListTasks(50)
	if err != nil {
		return c.JSON(http.StatusInternalServerError, map[string]string{"error": err.Error()})
	}
	if taskList == nil {
		taskList = []models.OTATask{}
	}
	return c.JSON(http.StatusOK, map[string]any{"tasks": taskList})
}

// ── 系统监控 ──

func (s *Server) handleSystemHealth(c echo.Context) error {
	health := models.HealthStatus{
		Status:        "healthy",
		NATSConnected: s.bridge.IsNATSConnected(),
		MQTTConnected: s.bridge.IsMQTTConnected(),
		OfflineMode:   s.offlineMgr.IsOfflineMode(),
		Components:    make(map[string]string),
		Timestamp:     time.Now(),
	}

	if s.bridge.IsNATSConnected() {
		health.Components["nats"] = "connected"
	} else {
		health.Components["nats"] = "disconnected"
		health.Status = "degraded"
	}

	if s.bridge.IsMQTTConnected() {
		health.Components["mqtt"] = "connected"
	} else {
		health.Components["mqtt"] = "disconnected"
		health.Status = "degraded"
	}

	// ONNX 推理引擎：配置启用即视为可用
	if s.cfg.Inference.ONNX.Enabled {
		health.Components["onnx"] = "available"
	} else {
		health.Components["onnx"] = "unavailable"
		health.Status = "degraded"
	}
	// LLM：配置了远程 API 则可用，否则降级
	if s.cfg.Inference.LLM.APIEnabled && s.cfg.Inference.LLM.APIBaseURL != "" {
		health.Components["llm"] = "available"
	} else {
		health.Components["llm"] = "degraded"
	}
	// RAG：内置知识检索引擎始终可用
	health.Components["rag"] = "available"

	return c.JSON(http.StatusOK, health)
}

func (s *Server) handleSystemMetrics(c echo.Context) error {
	// 返回关键指标摘要
	queueLen, _ := s.store.OfflineQueueLength()
	return c.JSON(http.StatusOK, map[string]any{
		"messages_in_total":  s.bridge.MessagesIn(),
		"messages_out_total": s.bridge.MessagesOut(),
		"agents_online":      s.registry.OnlineCount(),
		"active_workflows":   s.orchestrator.ActiveExecutionCount(),
		"offline_queue":      queueLen,
		"offline_mode":       s.offlineMgr.IsOfflineMode(),
		"nats_connected":     s.bridge.IsNATSConnected(),
		"mqtt_connected":     s.bridge.IsMQTTConnected(),
	})
}

// handleSetOfflineMode 手动切换离线模式
func (s *Server) handleSetOfflineMode(c echo.Context) error {
	var req struct {
		Offline bool `json:"offline"`
	}
	if err := c.Bind(&req); err != nil {
		return c.JSON(http.StatusBadRequest, map[string]string{"error": "invalid request"})
	}

	s.offlineMgr.SetOfflineMode(req.Offline)

	_ = s.store.SaveAudit(&models.AuditEntry{
		Timestamp: time.Now(),
		Actor:     getUsername(c),
		Action:    "system:offline_mode",
		Resource:  fmt.Sprintf("offline=%v", req.Offline),
		IP:        c.RealIP(),
	})

	return c.JSON(http.StatusOK, map[string]any{
		"offline_mode": req.Offline,
		"message":      ternary(req.Offline, "已进入离线自治模式，消息将缓存到本地队列", "已退出离线模式，恢复正常通信"),
	})
}

func ternary(cond bool, a, b string) string {
	if cond {
		return a
	}
	return b
}

// ── 对话交互 ──

func (s *Server) handleChat(c echo.Context) error {
	var req models.ChatRequest
	if err := c.Bind(&req); err != nil {
		return c.JSON(http.StatusBadRequest, map[string]string{"error": "invalid request"})
	}

	// 通过 NATS 发送到 LLM Agent
	subject := "agent.llm.chat"
	payload, _ := json.Marshal(req)

	msg, err := s.bridge.RequestNATS(subject, payload, 30*time.Second)
	if err != nil {
		// LLM Agent 离线时返回友好的降级响应
		return c.JSON(http.StatusOK, models.ChatResponse{
			Response: "智能对话服务当前不可用。请前往「模型管理」页面激活 GGUF 大语言模型（如 edge_tiny_llm），并确保 AI Sidecar 服务正在运行。",
			Anchored: false,
		})
	}

	var resp models.ChatResponse
	if err := json.Unmarshal(msg.Data, &resp); err != nil {
		return c.JSON(http.StatusOK, models.ChatResponse{
			Response: "智能对话服务返回异常，请稍后重试。",
			Anchored: false,
		})
	}
	return c.JSON(http.StatusOK, resp)
}

// ── 审计日志 ──

func (s *Server) handleAuditLogs(c echo.Context) error {
	// PERF-06: 支持 limit/offset 分页参数（默认 100）
	limit := parseIntQueryParam(c.QueryParam("limit"), 100, 1, 1000)
	offset := parseIntQueryParam(c.QueryParam("offset"), 0, 0, 1<<30)

	logList, err := s.store.GetAuditLogs(limit, offset, nil, nil)
	if err != nil {
		return c.JSON(http.StatusInternalServerError, map[string]string{"error": err.Error()})
	}
	if logList == nil {
		logList = []models.AuditEntry{}
	}
	return c.JSON(http.StatusOK, map[string]any{
		"logs":   logList,
		"limit":  limit,
		"offset": offset,
	})
}

// ── 安全管理 ──

func (s *Server) handleListUsers(c echo.Context) error {
	userList, err := s.store.ListUsers()
	if err != nil {
		return c.JSON(http.StatusInternalServerError, map[string]string{"error": err.Error()})
	}
	if userList == nil {
		userList = []models.User{}
	}
	return c.JSON(http.StatusOK, map[string]any{"users": userList})
}

func (s *Server) handleCreateUser(c echo.Context) error {
	var req struct {
		Username string `json:"username"`
		Password string `json:"password"`
		Role     string `json:"role"`
	}
	if err := c.Bind(&req); err != nil {
		return c.JSON(http.StatusBadRequest, map[string]string{"error": "invalid request"})
	}

	hash, err := security.HashPassword(req.Password)
	if err != nil {
		return c.JSON(http.StatusInternalServerError, map[string]string{"error": err.Error()})
	}

	user := &models.User{
		Username:     req.Username,
		PasswordHash: hash,
		Role:         models.Role(req.Role),
		CreatedAt:    time.Now(),
	}

	if err := s.store.SaveUser(user); err != nil {
		return c.JSON(http.StatusInternalServerError, map[string]string{"error": err.Error()})
	}

	_ = s.store.SaveAudit(&models.AuditEntry{
		Timestamp: time.Now(),
		Actor:     getUsername(c),
		Action:    "user:create",
		Resource:  req.Username,
		IP:        c.RealIP(),
	})

	return c.JSON(http.StatusCreated, map[string]string{"status": "created"})
}

func (s *Server) handleDeleteUser(c echo.Context) error {
	username := c.Param("username")
	if username == "admin" {
		return c.JSON(http.StatusBadRequest, map[string]string{"error": "不能删除管理员账户"})
	}

	if err := s.store.DeleteUser(username); err != nil {
		return c.JSON(http.StatusInternalServerError, map[string]string{"error": err.Error()})
	}

	// SEC-05: 删除用户后立即吊销该用户全部已签发令牌
	if s.tokenRevocation != nil {
		s.tokenRevocation.RevokeAllForUser(username)
	}

	_ = s.store.SaveAudit(&models.AuditEntry{
		Timestamp: time.Now(),
		Actor:     getUsername(c),
		Action:    "user:delete",
		Resource:  username,
		IP:        c.RealIP(),
	})

	return c.JSON(http.StatusOK, map[string]string{"status": "deleted"})
}

// ── 智能体管理 ──

func (s *Server) handleListAgents(c echo.Context) error {
	agentList := s.registry.List()
	if agentList == nil {
		agentList = []models.AgentInfo{}
	}
	return c.JSON(http.StatusOK, map[string]any{"agents": agentList})
}

// handleChangePassword 修改当前用户密码
func (s *Server) handleChangePassword(c echo.Context) error {
	var req struct {
		OldPassword string `json:"old_password"`
		NewPassword string `json:"new_password"`
	}
	if err := c.Bind(&req); err != nil {
		return c.JSON(http.StatusBadRequest, map[string]string{"error": "invalid request"})
	}

	username := getUsername(c)
	if username == "unknown" {
		return c.JSON(http.StatusUnauthorized, map[string]string{"error": "not authenticated"})
	}

	if len(req.NewPassword) < 6 {
		return c.JSON(http.StatusBadRequest, map[string]string{"error": "new password must be at least 6 characters"})
	}

	user, err := s.store.GetUser(username)
	if err != nil {
		return c.JSON(http.StatusNotFound, map[string]string{"error": "user not found"})
	}

	if !security.CheckPassword(req.OldPassword, user.PasswordHash) {
		return c.JSON(http.StatusBadRequest, map[string]string{"error": "old password incorrect"})
	}

	newHash, err := security.HashPassword(req.NewPassword)
	if err != nil {
		return c.JSON(http.StatusInternalServerError, map[string]string{"error": "failed to hash password"})
	}

	user.PasswordHash = newHash
	if err := s.store.SaveUser(user); err != nil {
		return c.JSON(http.StatusInternalServerError, map[string]string{"error": "failed to save password"})
	}

	// SEC-05: 改密后立即吊销该用户全部已签发令牌
	if s.tokenRevocation != nil {
		s.tokenRevocation.RevokeAllForUser(username)
	}

	_ = s.store.SaveAudit(&models.AuditEntry{
		Timestamp: time.Now(),
		Actor:     username,
		Action:    "user:change_password",
		Resource:  username,
		IP:        c.RealIP(),
	})

	return c.JSON(http.StatusOK, map[string]string{"status": "ok", "message": "password changed successfully, all sessions have been invalidated"})
}

// handleResetUserPassword 管理员重置指定用户密码
func (s *Server) handleResetUserPassword(c echo.Context) error {
	username := c.Param("username")
	var req struct {
		Password string `json:"password"`
	}
	if err := c.Bind(&req); err != nil {
		return c.JSON(http.StatusBadRequest, map[string]string{"error": "invalid request"})
	}

	if len(req.Password) < 6 {
		return c.JSON(http.StatusBadRequest, map[string]string{"error": "password must be at least 6 characters"})
	}

	user, err := s.store.GetUser(username)
	if err != nil {
		return c.JSON(http.StatusNotFound, map[string]string{"error": "user not found"})
	}

	hash, err := security.HashPassword(req.Password)
	if err != nil {
		return c.JSON(http.StatusInternalServerError, map[string]string{"error": "failed to hash password"})
	}

	user.PasswordHash = hash
	if err := s.store.SaveUser(user); err != nil {
		return c.JSON(http.StatusInternalServerError, map[string]string{"error": "failed to save password"})
	}

	// SEC-05: 重置密码后立即吊销该用户全部已签发令牌
	if s.tokenRevocation != nil {
		s.tokenRevocation.RevokeAllForUser(username)
	}

	_ = s.store.SaveAudit(&models.AuditEntry{
		Timestamp: time.Now(),
		Actor:     getUsername(c),
		Action:    "user:reset_password",
		Resource:  username,
		IP:        c.RealIP(),
	})

	return c.JSON(http.StatusOK, map[string]string{"status": "ok", "message": "password reset successfully, all sessions have been invalidated"})
}

// builtinAgentIDs 内置系统智能体 ID（禁止外部覆盖, SEC-04）
var builtinAgentIDs = map[string]bool{
	"onnx.inference":          true,
	"llm.rag_anchored":        true,
	"rag.service":             true,
	"template.fallback_alert": true,
	"notify.multi_channel":    true,
	"vision.camera_check":     true,
}

func (s *Server) handleRegisterAgent(c echo.Context) error {
	var info models.AgentInfo
	if err := c.Bind(&info); err != nil {
		return c.JSON(http.StatusBadRequest, map[string]string{"error": "invalid request"})
	}

	// SEC-04: 禁止覆盖内置系统智能体 ID
	if builtinAgentIDs[info.ID] {
		return c.JSON(http.StatusForbidden, map[string]string{"error": "cannot override built-in system agent: " + info.ID})
	}
	// SEC-04: ID 必须为安全的标识符
	if info.ID == "" || len(info.ID) > 128 || !isValidAgentID(info.ID) {
		return c.JSON(http.StatusBadRequest, map[string]string{"error": "invalid agent id: use letters, digits, dot, dash, underscore"})
	}
	// SEC-04: Endpoint 协议白名单校验（防 SSRF 到 file:// 等协议）
	if info.Endpoint != "" && info.Endpoint != "internal" {
		u, err := url.Parse(info.Endpoint)
		if err != nil || (u.Scheme != "http" && u.Scheme != "https" && u.Scheme != "nats" && u.Scheme != "opc.tcp" && u.Scheme != "tcp" && u.Scheme != "mqtt") {
			return c.JSON(http.StatusBadRequest, map[string]string{"error": "invalid endpoint scheme: use http/https/nats/tcp/mqtt/opc.tcp"})
		}
	}

	s.registry.Register(&info)

	_ = s.store.SaveAudit(&models.AuditEntry{
		Timestamp: time.Now(),
		Actor:     getUsername(c),
		Action:    "agent:register",
		Resource:  info.ID,
		IP:        c.RealIP(),
	})

	return c.JSON(http.StatusCreated, info)
}

// isValidAgentID 校验智能体 ID 格式
func isValidAgentID(id string) bool {
	for _, r := range id {
		if (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') || r == '.' || r == '-' || r == '_' {
			continue
		}
		return false
	}
	return true
}

// handleDataIngest 标准数据上报接口（BUG-08：补齐前端文档指引的 POST /api/v1/data/ingest）
// 接受传感器数据 JSON，归一化后发布到 NATS 遥测总线（可自动触发工作流）
func (s *Server) handleDataIngest(c echo.Context) error {
	var raw map[string]any
	if err := c.Bind(&raw); err != nil {
		return c.JSON(http.StatusBadRequest, map[string]string{"error": "invalid JSON body"})
	}

	deviceID, _ := raw["device_id"].(string)
	if deviceID == "" {
		deviceID = "http.device"
	}
	// device_id 防注入：仅允许安全字符
	if !isValidAgentID(strings.ReplaceAll(deviceID, "/", "")) {
		return c.JSON(http.StatusBadRequest, map[string]string{"error": "invalid device_id characters"})
	}

	// 构建 SensorEnvelope
	envelope := models.SensorEnvelope{
		DeviceID:  deviceID,
		Protocol:  "http_ingest",
		Timestamp: time.Now().UnixMilli(),
		Metrics:   make(map[string]float64),
		Metadata: models.EnvelopeMetadata{
			Source:  c.RealIP(),
			Quality: "good",
			Extra:   make(map[string]any),
		},
	}
	if ts, ok := raw["timestamp"].(float64); ok && ts > 0 {
		envelope.Timestamp = int64(ts)
	}
	if metrics, ok := raw["metrics"].(map[string]any); ok {
		for k, v := range metrics {
			if f, ok := v.(float64); ok {
				envelope.Metrics[k] = f
			}
		}
	} else {
		// 顶层所有数字字段视为 metrics
		for k, v := range raw {
			if f, ok := v.(float64); ok && k != "device_id" && k != "timestamp" {
				envelope.Metrics[k] = f
			}
		}
	}
	if len(envelope.Metrics) == 0 {
		return c.JSON(http.StatusBadRequest, map[string]string{"error": "no numeric metrics found in payload"})
	}

	// 发布到 NATS 统一遥测主题（触发工作流自动执行）
	subject := fmt.Sprintf("edgelite.sensors.%s", deviceID)
	data, _ := json.Marshal(envelope)
	if err := s.bridge.PublishNATS(subject, data); err != nil {
		return c.JSON(http.StatusInternalServerError, map[string]string{"error": "failed to publish: " + err.Error()})
	}

	return c.JSON(http.StatusOK, map[string]any{
		"status":    "ingested",
		"device_id": deviceID,
		"metrics":   len(envelope.Metrics),
	})
}

// handleExportLogs 导出运行日志（SEC-01：认证 + admin 审计日志权限）
func (s *Server) handleExportLogs(c echo.Context) error {
	logFile := s.cfg.Observability.LogFile
	if logFile == "" {
		logFile = "logs/edgeagent.log"
	}
	if _, err := os.Stat(logFile); err != nil {
		return c.JSON(http.StatusNotFound, map[string]string{"error": "log file not found"})
	}
	_ = s.store.SaveAudit(&models.AuditEntry{
		Timestamp: time.Now(),
		Actor:     getUsername(c),
		Action:    "system:export_logs",
		Resource:  logFile,
		IP:        c.RealIP(),
	})
	return c.File(logFile)
}

// handleSystemBackup 数据库备份（SEC-01：认证 + admin 权限，限制备份频率与历史份数）
func (s *Server) handleSystemBackup(c echo.Context) error {
	// 限制历史备份份数为 10，避免高频调用写爆磁盘
	if err := os.MkdirAll("data", 0o750); err != nil {
		return c.JSON(http.StatusInternalServerError, map[string]string{"error": err.Error()})
	}
	// 清理超过 10 份的旧备份
	if entries, err := os.ReadDir("data"); err == nil {
		var backups []string
		for _, e := range entries {
			if strings.HasPrefix(e.Name(), "backup-") && strings.HasSuffix(e.Name(), ".zip") {
				backups = append(backups, e.Name())
			}
		}
		sort.Strings(backups)
		for i := 0; i < len(backups)-9; i++ {
			os.Remove(filepath.Join("data", backups[i]))
		}
	}

	backupPath := fmt.Sprintf("data/backup-%s.zip", time.Now().Format("20060102-150405"))
	if err := s.store.Backup(backupPath); err != nil {
		return c.JSON(http.StatusInternalServerError, map[string]string{"error": err.Error()})
	}

	_ = s.store.SaveAudit(&models.AuditEntry{
		Timestamp: time.Now(),
		Actor:     getUsername(c),
		Action:    "system:backup",
		Resource:  backupPath,
		IP:        c.RealIP(),
	})

	return c.JSON(http.StatusOK, map[string]string{"status": "ok", "path": backupPath})
}

// handleSystemRestore 恢复指引（SEC-01：认证 + admin 权限；OPS-05: 修正二进制名）
func (s *Server) handleSystemRestore(c echo.Context) error {
	return c.JSON(http.StatusOK, map[string]string{"status": "use CLI: edgehub restore <backup.zip>"})
}

// ── 辅助函数 ──

// getUsername 从上下文安全获取用户名
func getUsername(c echo.Context) string {
	if v, ok := c.Get("username").(string); ok {
		return v
	}
	return "unknown"
}

// ensureAdminUser 确保默认管理员用户存在
// 返回值: created=true 表示本次首次创建了管理员（用于输出一次性初始密码）
func (s *Server) EnsureAdminUser(password string) (bool, error) {
	if _, err := s.store.GetUser(s.cfg.Security.Admin.Username); err == nil {
		return false, nil // 用户已存在
	}

	hash, err := security.HashPassword(password)
	if err != nil {
		return false, err
	}

	user := &models.User{
		Username:     s.cfg.Security.Admin.Username,
		PasswordHash: hash,
		Role:         models.RoleAdmin,
		CreatedAt:    time.Now(),
	}
	return true, s.store.SaveUser(user)
}
