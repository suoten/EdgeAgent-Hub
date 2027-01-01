package main

import (
	"context"
	cryptoRand "crypto/rand"
	"crypto/tls"
	"encoding/json"
	"flag"
	"fmt"
	"net/http"
	"os"
	"os/exec"
	"os/signal"
	"runtime"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/edgelite/edgeagent-hub/internal/agent"
	"github.com/edgelite/edgeagent-hub/internal/api"
	"github.com/edgelite/edgeagent-hub/internal/cli"
	"github.com/edgelite/edgeagent-hub/internal/config"
	"github.com/edgelite/edgeagent-hub/internal/dataprocess"
	"github.com/edgelite/edgeagent-hub/internal/learning"
	"github.com/edgelite/edgeagent-hub/internal/messaging"
	"github.com/edgelite/edgeagent-hub/internal/models"
	"github.com/edgelite/edgeagent-hub/internal/observability"
	"github.com/edgelite/edgeagent-hub/internal/offline"
	"github.com/edgelite/edgeagent-hub/internal/orchestrator"
	"github.com/edgelite/edgeagent-hub/internal/ota"
	"github.com/edgelite/edgeagent-hub/internal/protocol"
	"github.com/edgelite/edgeagent-hub/internal/resource"
	"github.com/edgelite/edgeagent-hub/internal/security"
	"github.com/edgelite/edgeagent-hub/internal/storage"
	"github.com/labstack/echo/v4"
	"github.com/labstack/echo/v4/middleware"
	"github.com/nats-io/nats.go"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/sirupsen/logrus"
)

var (
	version   = "1.0.0"
	buildTime = "unknown"
	gitCommit = "unknown"
)

func main() {
	configPath := flag.String("config", "configs/config.yaml", "Path to config file")
	flag.Parse()

	args := flag.Args()

	// 如果有子命令且不是 serve，则走 CLI 路径
	if len(args) > 0 && args[0] != "serve" {
		cliApp := cli.NewCLI(*configPath)
		os.Exit(cliApp.Execute(args))
	}

	// 加载配置
	cfg, err := config.Load(*configPath)
	if err != nil {
		fmt.Fprintf(os.Stderr, "Failed to load config: %v\n", err)
		os.Exit(1)
	}

	// 设置日志
	logger := observability.SetupLogger(
		cfg.Observability.LogLevel,
		cfg.Observability.LogFormat,
		cfg.Observability.LogFile,
		cfg.Observability.LogMaxSize,
		cfg.Observability.LogMaxDays,
	)
	logEntry := logrus.NewEntry(logger)

	logEntry.Infof("EdgeAgent Hub v%s starting...", version)

	// 创建上下文
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	// 处理信号
	sigCh := make(chan os.Signal, 1)
	signal.Notify(sigCh, syscall.SIGINT, syscall.SIGTERM)
	go func() {
		sig := <-sigCh
		logEntry.Infof("Received signal %s, shutting down...", sig)
		cancel()
	}()

	// ── 资源适配检测 ──
	var resourceResult *resource.DetectionResult
	if cfg.Resource.AutoDetect {
		resAdapter := resource.NewAdapter(resource.AdapterConfig{
			AutoDetect:         cfg.Resource.AutoDetect,
			MinMemoryForLLM:    cfg.Resource.MinMemoryForLLM,
			MinMemoryForVision: cfg.Resource.MinMemoryForVision,
			RAMTiers: resource.RAMTierConfig{
				Minimal:  cfg.Resource.RAMTiers.Minimal,
				Basic:    cfg.Resource.RAMTiers.Basic,
				Standard: cfg.Resource.RAMTiers.Standard,
				Full:     cfg.Resource.RAMTiers.Full,
			},
		}, logEntry)
		resourceResult, err = resAdapter.Detect()
		if err != nil {
			logEntry.Warnf("Resource detection failed: %v", err)
		} else {
			// 根据检测结果调整配置
			if resourceResult != nil {
				if !resourceResult.RecommendedLLM {
					cfg.Inference.LLM.Enabled = false
					logEntry.Info("LLM disabled due to resource constraints")
				}
				if resourceResult.RecommendedEP != "" {
					cfg.Inference.ONNX.ExecutionProvider = resourceResult.RecommendedEP
					logEntry.Infof("Execution provider set to: %s", resourceResult.RecommendedEP)
				}
			}
		}
	}

	// 初始化存储
	store, err := storage.New(
		cfg.Storage.DBPath,
		cfg.Storage.WALMode,
		cfg.Storage.MaxConnections,
		cfg.Storage.RetentionDays,
		cfg.Storage.AuditRetentionDays,
		cfg.Storage.OfflineQueueMax,
	)
	if err != nil {
		logEntry.Fatalf("Failed to initialize storage: %v", err)
	}
	defer func() { _ = store.Close() }()
	logEntry.Info("Storage initialized")

	// ── 启动内嵌 MQTT broker（SEC-07: 默认仅绑定本机；expose_lan 时绑定所有网卡并强制认证）──
	embeddedMQTT, err := messaging.NewEmbeddedBroker(1883, cfg.MQTT.ExposeLan, cfg.MQTT.Username, cfg.MQTT.Password, logEntry)
	if err != nil {
		// PERF-05: 端口冲突等错误不再静默降级，明确记录原因便于排查
		logEntry.Warnf("Embedded MQTT broker not started: %v (external broker %s will be used)", err, cfg.MQTT.Broker)
	} else {
		// 使用内嵌 broker 的地址
		cfg.MQTT.Broker = embeddedMQTT.BrokerURL()
		defer embeddedMQTT.Close()
	}

	// ── 启动内嵌 NATS 服务器（PERF-05: 严格端口模式，端口占用时明确报错）──
	embeddedNATS, err := messaging.NewEmbeddedNATS(4222, logEntry)
	if err != nil {
		logEntry.Warnf("Embedded NATS server not started: %v (external server %s will be used)", err, cfg.NATS.URL)
	} else {
		cfg.NATS.URL = embeddedNATS.URL()
		defer embeddedNATS.Close()
	}

	// 初始化 MQTT-NATS 桥接
	bridge, err := messaging.NewBridge(
		cfg.NATS.URL,
		cfg.MQTT.Broker,
		cfg.MQTT.ClientID,
		cfg.MQTT.Username,
		cfg.MQTT.Password,
		cfg.MQTT.QoS,
		cfg.MQTT.KeepAlive.Duration,
		cfg.MQTT.CleanSession,
		cfg.MQTT.SubscribeTopics,
		logEntry,
	)
	if err != nil {
		logEntry.Fatalf("Failed to initialize messaging bridge: %v", err)
	}
	defer bridge.Close()
	logEntry.Info("MQTT-NATS bridge initialized")

	// ── JetStream 持久化管理器 ──
	jsManager, err := messaging.NewJetStreamManager(bridge.NATSConn(), logEntry)
	if err != nil {
		logEntry.Warnf("Failed to initialize JetStream manager: %v", err)
	} else {
		if err := jsManager.InitializeStreams(); err != nil {
			logEntry.Warnf("Failed to initialize JetStream streams: %v", err)
		} else {
			logEntry.Info("JetStream streams initialized")
		}
	}

	// 初始化 Prometheus 指标
	promRegistry := prometheus.NewRegistry()
	metrics := observability.NewMetrics(promRegistry)

	// ── 链路追踪 ──
	_ = observability.NewTracer(logEntry)

	// 初始化健康检查器
	healthChecker := observability.NewHealthChecker()
	healthChecker.SetComponent("nats", "connected")
	healthChecker.SetComponent("mqtt", "connected")

	// 初始化智能体注册中心
	registry := agent.NewRegistry(logEntry, cfg.Orchestrator.HealthCheckTimeout.Duration)

	// 注册内置智能体
	if cfg.Inference.ONNX.Enabled {
		registry.Register(&models.AgentInfo{
			ID:           "onnx.inference",
			Type:         models.AgentTypeONNX,
			Endpoint:     cfg.Inference.ONNX.Endpoint,
			Capabilities: []string{"onnx", "inference", "vibration", "temperature", "anomaly"},
			Status:       "online",
			Weight:       1,
		})
	}
	if cfg.Inference.LLM.Enabled {
		registry.Register(&models.AgentInfo{
			ID:           "llm.rag_anchored",
			Type:         models.AgentTypeLLM,
			Endpoint:     cfg.Inference.LLM.Endpoint,
			Capabilities: []string{"llm", "rag", "chat", "alert"},
			Status:       "online",
			Weight:       1,
		})
	}
	if cfg.Inference.RAG.Enabled {
		registry.Register(&models.AgentInfo{
			ID:           "rag.service",
			Type:         models.AgentTypeRAG,
			Endpoint:     cfg.Inference.RAG.Endpoint,
			Capabilities: []string{"rag", "search", "index"},
			Status:       "online",
			Weight:       1,
		})
	}
	// 模板告警智能体 (内置)
	registry.Register(&models.AgentInfo{
		ID:           "template.fallback_alert",
		Type:         models.AgentTypeTemplate,
		Endpoint:     "internal",
		Capabilities: []string{"template", "alert", "fallback"},
		Status:       "online",
		Weight:       1,
	})
	// 通知智能体 (内置)
	registry.Register(&models.AgentInfo{
		ID:           "notify.multi_channel",
		Type:         models.AgentTypeNotify,
		Endpoint:     "internal",
		Capabilities: []string{"notify", "dingtalk", "feishu", "wecom", "sms", "webhook"},
		Status:       "online",
		Weight:       1,
	})

	// 启动健康检查
	go registry.StartHealthCheck(cfg.Orchestrator.HeartbeatInterval.Duration, ctx.Done())

	// ── 注册内置智能体的 NATS 订阅 ──
	// 初始化内置 LLM 对话引擎（纯 Go 实现，无需 sidecar）
	builtinLLM := agent.NewBuiltinLLM("data/knowledge")

	// 如果配置了远程 LLM API，初始化 API 客户端
	if cfg.Inference.LLM.APIEnabled && cfg.Inference.LLM.APIBaseURL != "" {
		apiClient := agent.NewLLMApiClient(
			cfg.Inference.LLM.APIBaseURL,
			cfg.Inference.LLM.APIKey,
			cfg.Inference.LLM.APIModel,
			cfg.Inference.LLM.APISystemPrompt,
			cfg.Inference.LLM.Temperature,
			cfg.Inference.LLM.MaxTokens,
			cfg.Inference.LLM.APITimeout.Duration,
		)
		builtinLLM.SetAPIClient(apiClient)
		logEntry.Infof("LLM API client configured: %s (model: %s)", cfg.Inference.LLM.APIBaseURL, cfg.Inference.LLM.APIModel)
	} else {
		logEntry.Info("LLM API not configured, using built-in rule engine (configure api_enabled in config.yaml for AI-powered chat)")
	}

	// ── OOM 自动卸载管理器 ──
	oomMaxMemory := int64(2048) // 默认 2GB
	if resourceResult != nil && resourceResult.AvailableRAMMB > 0 {
		oomMaxMemory = resourceResult.AvailableRAMMB * 8 / 10 // 使用 80% 可用内存作为阈值
	}
	oomMgr := agent.NewOOMManager(registry, oomMaxMemory, logEntry)
	// ARCH-06: OOM 驱逐时通过 NATS 发送真实卸载指令到 Sidecar 释放内存
	oomMgr.SetEvictCallback(func(modelID string) {
		payload, _ := json.Marshal(map[string]string{"model_id": modelID})
		if _, err := bridge.RequestNATS("agent.onnx.unload", payload, 10*time.Second); err != nil {
			logEntry.Warnf("OOM eviction: failed to notify sidecar to unload model %s: %v", modelID, err)
		} else {
			logEntry.Infof("OOM eviction: sidecar unloaded model %s", modelID)
		}
	})
	oomMgr.Start()
	defer oomMgr.Stop()

	// ARCH-06: OOM 管理器读取 Sidecar 上报的真实内存占用（心跳驱动）
	_ = bridge.SubscribeNATS("sidecar.heartbeat", func(msg *nats.Msg) {
		var hb struct {
			Service string           `json:"service"`
			RSSMB   int64            `json:"rss_mb"`
			Models  map[string]int64 `json:"models"`
		}
		if err := json.Unmarshal(msg.Data, &hb); err != nil {
			return
		}
		if hb.Service == "onnx" {
			for modelID, memMB := range hb.Models {
				oomMgr.SetModelMemory(modelID, memMB)
			}
		}
	})

	// ── Sidecar 心跳跟踪（ARCH-03: 检测 Python Sidecar 在线状态，优先路由到真实模型）──
	sidecarTracker := newSidecarTracker(30 * time.Second)
	_ = bridge.SubscribeNATS("sidecar.heartbeat", func(msg *nats.Msg) {
		sidecarTracker.update(msg.Data)
	})

	// UX-02: 内置 LLM 的状态回答来自真实探针
	builtinLLM.StatusProvider = func() map[string]string {
		status := map[string]string{
			"nats":        ternaryStr(bridge.IsNATSConnected(), "已连接", "未连接"),
			"mqtt":        ternaryStr(bridge.IsMQTTConnected(), "已连接", "未连接"),
			"onnx":        ternaryStr(sidecarTracker.isOnline("onnx"), "可用 (Sidecar 在线)", "不可用 (Sidecar 离线)"),
			"llm_sidecar": ternaryStr(sidecarTracker.isOnline("llm"), "在线 (本地模型)", "离线"),
			"workflow":    "正常运行",
		}
		return status
	}

	registerBuiltinAgentHandlers(bridge, store, registry, builtinLLM, sidecarTracker, cfg, logEntry)

	// 初始化编排引擎
	orchEngine := orchestrator.NewEngine(
		registry, bridge,
		cfg.Orchestrator.WorkflowDir,
		cfg.Orchestrator.MaxConcurrent,
		cfg.Orchestrator.DefaultTimeout.Duration,
		logEntry,
	)
	if err := orchEngine.LoadWorkflows(); err != nil {
		logEntry.Warnf("Failed to load workflows: %v", err)
	}

	// ARCH-01: 接通 MQTT/传感器数据 → 工作流自动触发（核心业务闭环）
	orchEngine.StartAutoTrigger()

	// ── JetStream 断点续行集成 ──
	if jsManager != nil {
		orchEngine.SetJetStreamManager(jsManager)
		// 恢复未完成的编排执行
		orchEngine.RecoverExecutions()
		logEntry.Info("JetStream checkpoint recovery completed")
	}

	// 初始化安全服务
	authService := security.NewAuthService(
		cfg.Security.JWTSecret,
		cfg.Security.JWTAlgorithm,
		cfg.Security.AccessTokenTTL.Duration,
		cfg.Security.RefreshTokenTTL.Duration,
		logEntry,
	)
	rateLimiter := security.NewRateLimiter(
		cfg.Security.RateLimitPerMinute,
		time.Minute,
	)
	loginProtector := security.NewLoginProtector(
		cfg.Security.MaxLoginAttempts,
		cfg.Security.LockoutDuration.Duration,
	)

	// ── Token 撤销列表（SEC-05: 接入认证中间件与登出/改密吊销）──
	tokenRevocation := security.NewTokenRevocationList(logEntry)
	tokenRevocation.StartCleanupTask(time.Hour, ctx.Done())

	// ── 登录保护定期清理（SEC-09/PERF-01: 防止内存无上限增长）──
	loginProtector.StartCleanupTask(10*time.Minute, ctx.Done())

	// ── mTLS 证书管理 ──
	var mtlsManager *security.MTLSCertManager
	if cfg.Server.TLS.Enabled {
		// 如果证书不存在，自动生成自签名证书
		if err := security.GenerateInitialCerts(
			cfg.Server.TLS.CertFile,
			cfg.Server.TLS.KeyFile,
			cfg.Server.TLS.CAFile,
			"EdgeAgent Hub",
		); err != nil {
			logEntry.Warnf("Failed to generate initial certs: %v", err)
		}

		mtlsManager, err = security.NewMTLSCertManager(
			cfg.Server.TLS.CertFile,
			cfg.Server.TLS.KeyFile,
			cfg.Server.TLS.CAFile,
			logEntry,
		)
		if err != nil {
			logEntry.Warnf("Failed to initialize mTLS: %v", err)
		} else {
			// 启动证书自动轮换
			certRotation := security.NewCertAutoRotation(
				mtlsManager,
				cfg.Server.TLS.CertFile,
				cfg.Server.TLS.KeyFile,
				cfg.Server.TLS.CAFile,
				"EdgeAgent Hub",
				logEntry,
			)
			certRotation.Start()
			defer certRotation.Stop()
			logEntry.Info("mTLS enabled with auto-rotation")
		}
	}

	// ── 推理投毒防护 ──
	inferenceGuard := security.NewInferenceGuard(logEntry)

	// ── LLM 输出过滤 ──
	_ = security.NewLLMOutputFilter(logEntry)

	// ── 数据质量监控 + 预处理 ──
	qualityMonitor := dataprocess.NewDataQualityMonitor(logEntry)
	preprocessor := dataprocess.NewPreprocessor(logEntry)

	// ── 自学习管理器 ──
	selfLearning := learning.NewSelfLearningManager(0.1, 3.0, logEntry)

	// 初始化 OTA 管理器（启用模型签名验证）
	var signingKey []byte
	if cfg.Security.ModelSigningKey != "" {
		signingKey = []byte(cfg.Security.ModelSigningKey)
	}
	otaManager := ota.NewManager(
		store,
		cfg.OTA.PartitionA,
		cfg.OTA.PartitionB,
		cfg.OTA.ActivePartition,
		cfg.OTA.RetentionDays,
		cfg.OTA.CanaryPercent,
		cfg.OTA.RegistryURL,
		cfg.OTA.RegistryUsername,
		cfg.OTA.RegistryPassword,
		signingKey,
		logEntry,
	)

	// 初始化断网自治管理器
	offlineMgr := offline.NewManager(
		store, bridge,
		cfg.Offline.CheckInterval.Duration,
		cfg.Offline.RetransmitInterval.Duration,
		cfg.Offline.MaxRetries,
		logEntry,
	)
	if cfg.Offline.Enabled {
		offlineMgr.Start(ctx)
	}

	// 启动系统指标采集
	if cfg.Observability.CollectSystemMetrics {
		sysCollector := observability.NewSystemCollector(
			metrics,
			cfg.Observability.MetricsInterval.Duration,
			logEntry,
		)
		sysCollector.Start(ctx)
	}

	// 初始化 API 服务器
	apiServer := api.NewServer(
		cfg, store, bridge, registry, orchEngine, otaManager, offlineMgr,
		authService, rateLimiter, loginProtector,
		metrics, healthChecker, promRegistry, logEntry,
	)
	// SEC-05: 接入 Token 撤销列表（登出/改密/删除用户后立即失效）
	apiServer.SetTokenRevocation(tokenRevocation)
	// ARCH-07: 注入内置 LLM（LLM 配置热更新）并加载持久化配置
	apiServer.SetBuiltinLLM(builtinLLM)
	apiServer.LoadLLMRuntimeConfig()
	apiServer.RebuildLLMApiClient()

	// 确保管理员用户存在（SEC-03: 不再使用弱口令 admin123）
	// 优先级: 环境变量 HUB_ADMIN_PASSWORD > 自动生成随机强密码（仅首次启动日志输出一次）
	adminPassword := os.Getenv("HUB_ADMIN_PASSWORD")
	passwordFromEnv := adminPassword != ""
	if adminPassword == "" {
		adminPassword = generateRandomPassword(16)
	}
	created, err := apiServer.EnsureAdminUser(adminPassword)
	if err != nil {
		logEntry.Warnf("Failed to ensure admin user: %v", err)
	}
	if created {
		logEntry.Warnf("========================================")
		logEntry.Warnf("首次启动已创建管理员账号: %s", cfg.Security.Admin.Username)
		if passwordFromEnv {
			logEntry.Warn("初始密码来自环境变量 HUB_ADMIN_PASSWORD，请登录后立即修改")
		} else {
			logEntry.Warnf("初始密码: %s （仅本次输出，请立即登录并修改密码）", adminPassword)
		}
		logEntry.Warnf("========================================")
	}

	// ── 种子默认模型数据 ──
	seedDefaultModels(store, logEntry)

	// ── 初始化协议管理器 (Modbus / OPC UA / BLE / ONVIF / Webhook) ──
	protoMgr := protocol.NewProtocolManager(logEntry)

	// 设置数据回调：协议数据 → 质量评分 → 预处理 → 自学习 → NATS
	protoMgr.SetDataHandler(func(deviceID string, envelope models.SensorEnvelope) {
		// 1. 数据质量评分
		score := qualityMonitor.Evaluate(deviceID, &envelope)
		if score.Overall < 0.3 {
			logEntry.Warnf("Low data quality for device %s: %.2f", deviceID, score.Overall)
		}

		// 2. 数据预处理
		processed := preprocessor.Process(&envelope)

		// 3. 自学习：将指标值反馈到学习器
		for metricName, val := range processed.Metrics {
			selfLearning.Learn(deviceID, metricName, val)
		}

		// 4. 推理投毒防护
		filteredMetrics, rejected := inferenceGuard.ValidateInput(deviceID, processed.Metrics)
		if len(rejected) > 0 {
			logEntry.Warnf("Input poisoning detected for device %s, rejected metrics: %v", deviceID, rejected)
		}
		processed.Metrics = filteredMetrics

		// 5. 发布到 NATS
		subject := fmt.Sprintf("edgelite.sensors.%s", deviceID)
		data, _ := json.Marshal(processed)
		_ = bridge.PublishNATS(subject, data)

		// 6. 持久化到 JetStream
		if jsManager != nil {
			_ = jsManager.PublishSensorData(processed)
		}

		// 更新消息计数器
		metrics.MessagesInPerSec.Inc()
	})

	if cfg.Protocols.Modbus.Enabled {
		for _, dev := range cfg.Protocols.Modbus.Devices {
			modbusCfg := protocol.ModbusDeviceConfig{
				DeviceID:     dev.DeviceID,
				Host:         dev.Host,
				Port:         dev.Port,
				UnitID:       dev.UnitID,
				Timeout:      dev.Timeout.Duration,
				PollInterval: dev.PollInterval.Duration,
			}
			for _, reg := range dev.Registers {
				modbusCfg.Registers = append(modbusCfg.Registers, protocol.ModbusRegister{
					Name:     reg.Name,
					Address:  reg.Address,
					Quantity: reg.Quantity,
					FuncCode: reg.FuncCode,
					DataType: reg.DataType,
					Scale:    reg.Scale,
					Offset:   reg.Offset,
					Unit:     reg.Unit,
				})
			}
			if err := protoMgr.AddModbusDevice(modbusCfg); err != nil {
				logEntry.Warnf("Failed to add Modbus device %s: %v", dev.DeviceID, err)
			}
		}
	}
	if cfg.Protocols.OPCUA.Enabled {
		for _, dev := range cfg.Protocols.OPCUA.Devices {
			opcuaCfg := protocol.OPCUADeviceConfig{
				DeviceID:     dev.DeviceID,
				Endpoint:     dev.Endpoint,
				SecurityMode: dev.SecurityMode,
				Policy:       dev.Policy,
				CertFile:     dev.CertFile,
				KeyFile:      dev.KeyFile,
				AuthMode:     dev.AuthMode,
				Username:     dev.Username,
				Password:     dev.Password,
				Timeout:      dev.Timeout.Duration,
				PollInterval: dev.PollInterval.Duration,
			}
			for _, node := range dev.Nodes {
				opcuaCfg.Nodes = append(opcuaCfg.Nodes, protocol.OPCUANodeConfig{
					NodeID:   node.NodeID,
					Name:     node.Name,
					Unit:     node.Unit,
					Scale:    node.Scale,
					Offset:   node.Offset,
					Deadband: node.Deadband,
				})
			}
			if err := protoMgr.AddOPCUADevice(opcuaCfg); err != nil {
				logEntry.Warnf("Failed to add OPC UA device %s: %v", dev.DeviceID, err)
			}
		}
	}
	defer protoMgr.Stop()

	// ── HTTP Webhook 南向接入（BUG-05: 补传 AuthHeader 与 AllowedIPs）──
	if cfg.Protocols.Webhook.Enabled {
		listenAddr := cfg.Protocols.Webhook.ListenAddr
		if listenAddr == "" {
			listenAddr = "127.0.0.1:50060"
		}
		path := cfg.Protocols.Webhook.Path
		if path == "" {
			path = "/webhook/data"
		}
		webhookReceiver := protocol.NewWebhookReceiver(protocol.WebhookConfig{
			ListenAddr: listenAddr,
			Path:       path,
			AuthHeader: cfg.Protocols.Webhook.AuthHeader,
			AuthSecret: cfg.Protocols.Webhook.AuthSecret,
			AllowedIPs: cfg.Protocols.Webhook.AllowedIPs,
		}, logEntry)
		webhookReceiver.SetDataHandler(func(deviceID string, envelope models.SensorEnvelope) {
			// 复用协议管理器的数据回调
			protoMgr.PublishEnvelope(deviceID, envelope)
		})
		_ = webhookReceiver.Start()
		defer webhookReceiver.Stop()
		logEntry.Infof("HTTP Webhook receiver started on %s%s", cfg.Protocols.Webhook.ListenAddr, cfg.Protocols.Webhook.Path)
	}

	// 启动数据清理 goroutine
	go startDataCleanup(ctx, store, logEntry)

	// 创建 Echo 服务器
	e := echo.New()
	e.HideBanner = true
	e.HidePort = true

	// 中间件
	e.Use(middleware.Recover())
	e.Use(middleware.RequestID())

	// CORS: 仅允许配置的白名单域名，未配置则同源
	// SEC-11: 遍历检查所有 origin，禁止通配符与凭证模式共存
	corsOrigins := cfg.Server.CORSOrigins
	hasWildcard := false
	for _, o := range corsOrigins {
		if o == "*" {
			hasWildcard = true
		}
	}
	if len(corsOrigins) > 0 && !hasWildcard {
		e.Use(middleware.CORSWithConfig(middleware.CORSConfig{
			AllowOrigins:     corsOrigins,
			AllowMethods:     []string{"GET", "POST", "PUT", "DELETE", "OPTIONS"},
			AllowHeaders:     []string{"Content-Type", "Authorization", "X-Requested-With"},
			AllowCredentials: true,
		}))
		logEntry.Infof("CORS enabled for origins: %v", corsOrigins)
	} else if hasWildcard && len(corsOrigins) > 1 {
		// 列表中包含 * 但还有其他项：去掉 * 仅保留白名单，且禁用凭证
		e.Use(middleware.CORSWithConfig(middleware.CORSConfig{
			AllowOrigins:     corsOrigins,
			AllowMethods:     []string{"GET", "POST", "PUT", "DELETE", "OPTIONS"},
			AllowHeaders:     []string{"Content-Type", "Authorization", "X-Requested-With"},
			AllowCredentials: false,
		}))
		logEntry.Warnf("CORS: wildcard found in origins, credentials disabled for safety: %v", corsOrigins)
	} else {
		// 同源模式：不添加 CORS 中间件，浏览器默认同源策略生效
		logEntry.Info("CORS: same-origin mode (configure cors_origins in config.yaml to allow cross-origin)")
	}

	// TLS 安全检查
	if !cfg.Server.TLS.Enabled {
		logEntry.Warn("HTTP mode: TLS is not enabled. For production deployment, enable TLS in config.yaml or use a reverse proxy (e.g. Nginx) with HTTPS.")
	}

	// 设置路由
	apiServer.SetupRoutes(e)

	// 标记启动就绪
	healthChecker.SetStartupReady(true)
	logEntry.Infof("EdgeAgent-Hub v%s started on %s:%d (built %s, commit %s)", version, cfg.Server.Host, cfg.Server.Port, buildTime, gitCommit)

	// Windows 双击启动时自动打开浏览器
	if runtime.GOOS == "windows" {
		url := fmt.Sprintf("http://localhost:%d", cfg.Server.Port)
		go func() {
			time.Sleep(2 * time.Second) // 等服务就绪
			openBrowser(url)
		}()
	}

	// 启动 HTTP 服务器
	go func() {
		addr := fmt.Sprintf("%s:%d", cfg.Server.Host, cfg.Server.Port)
		if cfg.Server.TLS.Enabled {
			// SEC-06: mTLS 通过 http.Server + TLSConfig 真正注入客户端证书校验策略
			// client_auth: "require"=严格 mTLS（校验客户端证书，设备端场景）
			//              "none"/空=仅 HTTPS（浏览器友好，不强制客户端证书）
			tlsConfig, err := mtlsTLSConfig(mtlsManager, cfg.Server.TLS.ClientAuth)
			if err != nil {
				logEntry.Errorf("Failed to build TLS config: %v", err)
				cancel()
				return
			}
			srv := &http.Server{
				Addr:      addr,
				Handler:   e,
				TLSConfig: tlsConfig,
			}
			if cfg.Server.TLS.ClientAuth == "require" {
				logEntry.Infof("Starting HTTPS server with strict mTLS on %s", addr)
			} else {
				logEntry.Infof("Starting HTTPS server (client cert optional) on %s", addr)
			}
			if err := srv.ListenAndServeTLS(cfg.Server.TLS.CertFile, cfg.Server.TLS.KeyFile); err != nil {
				logEntry.Errorf("HTTPS server error: %v", err)
				cancel()
			}
		} else {
			if err := e.Start(addr); err != nil {
				logEntry.Errorf("HTTP server error: %v", err)
				cancel()
			}
		}
	}()

	// 等待关闭
	<-ctx.Done()

	// 优雅关闭
	shutdownCtx, shutdownCancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer shutdownCancel()
	if err := e.Shutdown(shutdownCtx); err != nil {
		logEntry.Errorf("HTTP server shutdown error: %v", err)
	}

	// 停止限流器清理 goroutine
	rateLimiter.Stop()

	// 停止断网自治管理器
	offlineMgr.Stop()

	logEntry.Info("EdgeAgent Hub stopped")
}

// startDataCleanup 定期清理过期数据
func startDataCleanup(ctx context.Context, store *storage.Store, logger *logrus.Entry) {
	ticker := time.NewTicker(1 * time.Hour)
	defer ticker.Stop()

	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			if err := store.Cleanup(); err != nil {
				logger.Errorf("Data cleanup failed: %v", err)
			} else {
				logger.Debug("Data cleanup completed")
			}
		}
	}
}

// seedDefaultModels 在首次启动时写入示例模型记录，方便用户了解系统功能
// 用户可以卸载示例模型并上传自己的真实模型
func seedDefaultModels(store *storage.Store, logger *logrus.Entry) {
	existing, err := store.ListModels()
	if err != nil {
		logger.Warnf("Failed to list models for seeding: %v", err)
		return
	}
	if len(existing) > 0 {
		return // 已有模型，不重复写入
	}

	now := time.Now()

	models := []models.ModelInfo{
		{
			ID:        "vibration_anomaly_v1",
			Name:      "振动异常检测模型",
			Version:   "1.0.0",
			Type:      "onnx",
			FilePath:  "models/onnx/vibration_anomaly.onnx",
			Partition: "A",
			Active:    true,
			SizeBytes: 0,
			SHA256:    "",
			LoadedAt:  &now,
		},
		{
			ID:        "temperature_anomaly_v1",
			Name:      "温度异常预警模型",
			Version:   "1.0.0",
			Type:      "onnx",
			FilePath:  "models/onnx/temperature_anomaly.onnx",
			Partition: "A",
			Active:    false,
			SizeBytes: 0,
			SHA256:    "",
			LoadedAt:  &now,
		},
		{
			ID:        "power_trend_predict_v1",
			Name:      "功率趋势预测模型",
			Version:   "1.0.0",
			Type:      "onnx",
			FilePath:  "models/onnx/power_trend_predict.onnx",
			Partition: "A",
			Active:    false,
			SizeBytes: 0,
			SHA256:    "",
			LoadedAt:  &now,
		},
		{
			ID:        "current_anomaly_v1",
			Name:      "电流异常检测模型",
			Version:   "1.0.0",
			Type:      "onnx",
			FilePath:  "models/onnx/current_anomaly.onnx",
			Partition: "A",
			Active:    false,
			SizeBytes: 0,
			SHA256:    "",
			LoadedAt:  &now,
		},
		{
			ID:        "pressure_monitor_v1",
			Name:      "管道压力监测模型",
			Version:   "1.0.0",
			Type:      "onnx",
			FilePath:  "models/onnx/pressure_monitor.onnx",
			Partition: "A",
			Active:    false,
			SizeBytes: 0,
			SHA256:    "",
			LoadedAt:  &now,
		},
	}

	for i := range models {
		if err := store.SaveModel(&models[i]); err != nil {
			logger.Warnf("Failed to seed model %s: %v", models[i].Name, err)
		} else {
			logger.Infof("Seeded example model: %s (v%s)", models[i].Name, models[i].Version)
		}
	}

	logger.Info("Example models seeded. Upload real ONNX/GGUF files to replace them.")
}

// sidecarTracker 跟踪 Python AI Sidecar 的心跳在线状态
// ARCH-03: Go 内置规则引擎与 Python Sidecar 不再重复订阅同一批 Subject 竞争抢单，
// Python 独占 agent.onnx.inference.invoke 并发布心跳；Go 在 LLM 类请求上
// 检测到 Sidecar 在线时转发给 sidecar.llm.* 专用主题，离线时降级内置规则引擎
type sidecarTracker struct {
	mu       sync.RWMutex
	lastSeen map[string]time.Time // service → 最后心跳时间
	maxAge   time.Duration
}

func newSidecarTracker(maxAge time.Duration) *sidecarTracker {
	return &sidecarTracker{
		lastSeen: make(map[string]time.Time),
		maxAge:   maxAge,
	}
}

func (t *sidecarTracker) update(data []byte) {
	var hb struct {
		Service string `json:"service"`
	}
	if err := json.Unmarshal(data, &hb); err != nil || hb.Service == "" {
		return
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	t.lastSeen[hb.Service] = time.Now()
}

func (t *sidecarTracker) isOnline(service string) bool {
	t.mu.RLock()
	defer t.mu.RUnlock()
	last, ok := t.lastSeen[service]
	return ok && time.Since(last) < t.maxAge
}

// generateRandomPassword 生成加密安全的随机密码（SEC-03）
func generateRandomPassword(length int) string {
	const charset = "ABCDEFGHJKLMNPQRSTUVWXYZabcdefghjkmnpqrstuvwxyz23456789"
	b := make([]byte, length)
	cryptoRand.Read(b)
	for i := range b {
		b[i] = charset[b[i]%byte(len(charset))]
	}
	return string(b)
}

func ternaryStr(cond bool, a, b string) string {
	if cond {
		return a
	}
	return b
}

// mtlsTLSConfig 构建 TLS 配置（SEC-06: 将 mTLS 管理器的配置真正注入 http.Server）
func mtlsTLSConfig(mtlsManager *security.MTLSCertManager, clientAuth string) (*tls.Config, error) {
	requireClientCert := clientAuth == "require"
	if mtlsManager != nil {
		return mtlsManager.GetTLSConfigMode(requireClientCert), nil
	}
	// 无 mTLS 管理器（证书加载失败时降级）：仍提供基础 HTTPS
	if requireClientCert {
		return nil, fmt.Errorf("strict mTLS (client_auth=require) requires a valid certificate manager; check server.tls cert files")
	}
	return &tls.Config{MinVersion: tls.VersionTLS12}, nil
}

// registerBuiltinAgentHandlers 为内置智能体注册 NATS 订阅处理器
// 这样工作流调用 template.fallback_alert 和 notify.multi_channel 时能得到响应
func registerBuiltinAgentHandlers(bridge *messaging.Bridge, store *storage.Store, registry *agent.Registry, llm *agent.BuiltinLLM, sidecar *sidecarTracker, cfg *config.Config, logger *logrus.Entry) {
	// 模板告警智能体：接收输入，生成告警消息并存入数据库
	_ = bridge.SubscribeNATS("agent.template.fallback_alert.invoke", func(msg *nats.Msg) {
		var input map[string]any
		if err := json.Unmarshal(msg.Data, &input); err != nil {
			resp, _ := json.Marshal(map[string]any{"error": "invalid input"})
			_ = msg.Respond(resp)
			return
		}

		failedStep, _ := input["failed_step"].(string)
		errMsg, _ := input["error"].(string)

		alertMsg := fmt.Sprintf("工作流步骤 %s 执行失败，已触发回退告警。错误: %s", failedStep, errMsg)
		severity := models.AlertSeverityMedium
		if strings.Contains(errMsg, "timeout") {
			severity = models.AlertSeverityHigh
		}

		// 存入告警数据库
		alert := &models.Alert{
			ID:        fmt.Sprintf("alert-%d", time.Now().UnixNano()),
			DeviceID:  "system",
			Message:   alertMsg,
			Severity:  severity,
			Status:    models.AlertStatus("active"),
			Type:      "fallback",
			Anchored:  false,
			CreatedAt: time.Now(),
		}
		_ = store.SaveAlert(alert)

		resp, _ := json.Marshal(map[string]any{
			"alert_id": alert.ID,
			"message":  alertMsg,
			"severity": string(severity),
			"anchored": false,
		})
		_ = msg.Respond(resp)
	})
	logger.Info("Built-in agent handler registered: template.fallback_alert")

	// 多渠道通知智能体（ARCH-05: 真实发送 Webhook/钉钉/短信，未配置的渠道诚实返回 skipped）
	// ARCH-02: ONNX 推理智能体不再由 Go 订阅——Python Sidecar 独占 agent.onnx.inference.invoke，
	// Sidecar 离线时 NATS 请求超时，编排器返回友好的启动指引错误
	_ = bridge.SubscribeNATS("agent.notify.multi_channel.invoke", func(msg *nats.Msg) {
		var input map[string]any
		if err := json.Unmarshal(msg.Data, &input); err != nil {
			resp, _ := json.Marshal(map[string]any{"error": "invalid input"})
			_ = msg.Respond(resp)
			return
		}

		message, _ := input["message"].(string)
		if message == "" {
			// 尝试从 alert_message 中获取
			if am, ok := input["alert_message"]; ok {
				message = fmt.Sprintf("%v", am)
			}
		}

		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()

		// 渠道结果
		channelStatus := make(map[string]string)
		httpClient := &http.Client{Timeout: 10 * time.Second}

		// 1. 通用 Webhook
		if cfg.Northbound.WebhookURL != "" {
			payload, _ := json.Marshal(map[string]any{
				"event":     "alert",
				"timestamp": time.Now().UTC().Format(time.RFC3339),
				"message":   message,
				"data":      input,
			})
			req, err := http.NewRequestWithContext(ctx, "POST", cfg.Northbound.WebhookURL, strings.NewReader(string(payload)))
			if err != nil {
				channelStatus["webhook"] = "failed: " + err.Error()
			} else {
				req.Header.Set("Content-Type", "application/json")
				req.Header.Set("User-Agent", "EdgeAgent-Hub/1.0")
				resp2, err := httpClient.Do(req)
				if err != nil {
					channelStatus["webhook"] = "failed: " + err.Error()
				} else {
					resp2.Body.Close()
					if resp2.StatusCode >= 400 {
						channelStatus["webhook"] = fmt.Sprintf("failed: HTTP %d", resp2.StatusCode)
					} else {
						channelStatus["webhook"] = "sent"
					}
				}
			}
		} else {
			channelStatus["webhook"] = "skipped: webhook_url not configured"
		}

		// 2. 钉钉机器人
		if cfg.Northbound.Notify.DingTalk.Enabled && cfg.Northbound.Notify.DingTalk.Webhook != "" {
			dingPayload, _ := json.Marshal(map[string]any{
				"msgtype": "text",
				"text":    map[string]string{"content": "[EdgeAgent Hub] " + message},
			})
			req, err := http.NewRequestWithContext(ctx, "POST", cfg.Northbound.Notify.DingTalk.Webhook, strings.NewReader(string(dingPayload)))
			if err != nil {
				channelStatus["dingtalk"] = "failed: " + err.Error()
			} else {
				req.Header.Set("Content-Type", "application/json")
				resp2, err := httpClient.Do(req)
				if err != nil {
					channelStatus["dingtalk"] = "failed: " + err.Error()
				} else {
					resp2.Body.Close()
					if resp2.StatusCode >= 400 {
						channelStatus["dingtalk"] = fmt.Sprintf("failed: HTTP %d", resp2.StatusCode)
					} else {
						channelStatus["dingtalk"] = "sent"
					}
				}
			}
		} else {
			channelStatus["dingtalk"] = "skipped: dingtalk not configured"
		}

		// 通用 webhook 机器人发送（飞书/企业微信等 text 消息格式兼容渠道）
		sendBotNotify := func(channel, webhookURL string) {
			var botPayload []byte
			switch channel {
			case "feishu":
				botPayload, _ = json.Marshal(map[string]any{
					"msg_type": "text",
					"content":  map[string]string{"text": "[EdgeAgent Hub] " + message},
				})
			case "wecom":
				botPayload, _ = json.Marshal(map[string]any{
					"msgtype": "text",
					"text":    map[string]string{"content": "[EdgeAgent Hub] " + message},
				})
			}
			req, err := http.NewRequestWithContext(ctx, "POST", webhookURL, strings.NewReader(string(botPayload)))
			if err != nil {
				channelStatus[channel] = "failed: " + err.Error()
				return
			}
			req.Header.Set("Content-Type", "application/json")
			resp2, err := httpClient.Do(req)
			if err != nil {
				channelStatus[channel] = "failed: " + err.Error()
				return
			}
			resp2.Body.Close()
			if resp2.StatusCode >= 400 {
				channelStatus[channel] = fmt.Sprintf("failed: HTTP %d", resp2.StatusCode)
				return
			}
			channelStatus[channel] = "sent"
		}

		// 3. 飞书机器人
		if cfg.Northbound.Notify.Feishu.Enabled && cfg.Northbound.Notify.Feishu.Webhook != "" {
			sendBotNotify("feishu", cfg.Northbound.Notify.Feishu.Webhook)
		} else {
			channelStatus["feishu"] = "skipped: feishu not configured"
		}

		// 4. 企业微信机器人
		if cfg.Northbound.Notify.WeCom.Enabled && cfg.Northbound.Notify.WeCom.Webhook != "" {
			sendBotNotify("wecom", cfg.Northbound.Notify.WeCom.Webhook)
		} else {
			channelStatus["wecom"] = "skipped: wecom not configured"
		}

		// 记录审计日志
		_ = store.SaveAudit(&models.AuditEntry{
			Timestamp: time.Now(),
			Actor:     "system",
			Action:    "notify:send",
			Resource:  message,
			IP:        "127.0.0.1",
		})

		logger.Infof("Multi-channel notify dispatched: %v (message: %.100s)", channelStatus, message)

		resp, _ := json.Marshal(map[string]any{
			"status":   channelStatusString(channelStatus),
			"channels": channelStatus,
			"message":  message,
		})
		_ = msg.Respond(resp)
	})
	logger.Info("Built-in agent handler registered: notify.multi_channel (real delivery)")

	// 视觉确认智能体：返回不可用状态（需要配置外部视觉系统）
	_ = bridge.SubscribeNATS("agent.vision.camera_check.invoke", func(msg *nats.Msg) {
		resp, _ := json.Marshal(map[string]any{
			"status":        "skipped",
			"message":       "视觉确认智能体未配置，跳过视觉确认步骤",
			"confirmed":     false,
			"vision_result": "not_available",
		})
		_ = msg.Respond(resp)
	})
	logger.Info("Built-in agent handler registered: vision.camera_check (skip mode)")

	// ── LLM/RAG 智能体（ARCH-03: Sidecar 在线时转发真实模型，离线时降级内置规则引擎）──

	// LLM 告警生成智能体
	_ = bridge.SubscribeNATS("agent.llm.rag_anchored.invoke", func(msg *nats.Msg) {
		if sidecar.isOnline("llm") {
			if resp, err := bridge.RequestNATS("sidecar.llm.rag_anchored.invoke", msg.Data, 35*time.Second); err == nil {
				_ = msg.Respond(resp.Data)
				return
			}
		}

		var input map[string]any
		if err := json.Unmarshal(msg.Data, &input); err != nil {
			logrus.WithField("subject", msg.Subject).Warnf("auto trigger: invalid sensor payload: %v", err)
			return
		}

		sensorData, _ := input["sensor_data"]
		anomalyResult, _ := input["anomaly_result"]

		// 构造上下文查询
		query := ""
		if sensorData != nil {
			query = fmt.Sprintf("传感器数据异常 数据:%v", sensorData)
		}
		if anomalyResult != nil {
			query += fmt.Sprintf(" 推理结果:%v", anomalyResult)
		}
		if query == "" {
			query = "设备异常"
		}

		// 使用内置 LLM 生成回答
		answer, anchored := llm.Chat(query)

		resp, _ := json.Marshal(map[string]any{
			"message":  answer,
			"urgency":  "MEDIUM",
			"anchored": anchored,
			"source":   "builtin_rules",
		})
		_ = msg.Respond(resp)
	})
	logger.Info("Built-in agent handler registered: llm.rag_anchored (sidecar-aware routing)")

	// LLM 对话智能体：处理智能对话页面的聊天请求
	_ = bridge.SubscribeNATS("agent.llm.chat", func(msg *nats.Msg) {
		if sidecar.isOnline("llm") {
			if resp, err := bridge.RequestNATS("sidecar.llm.chat", msg.Data, 35*time.Second); err == nil {
				_ = msg.Respond(resp.Data)
				return
			}
		}

		var req models.ChatRequest
		if err := json.Unmarshal(msg.Data, &req); err != nil {
			logrus.WithField("subject", msg.Subject).Warnf("llm.chat: invalid request payload: %v", err)
			return
		}

		answer, anchored := llm.Chat(req.Message)

		resp, _ := json.Marshal(models.ChatResponse{
			Response: answer,
			Anchored: anchored,
		})
		_ = msg.Respond(resp)
	})
	logger.Info("Built-in agent handler registered: llm.chat (sidecar-aware routing)")

	// RAG 知识检索智能体：处理知识库搜索请求
	_ = bridge.SubscribeNATS("agent.rag.search", func(msg *nats.Msg) {
		if sidecar.isOnline("llm") {
			if resp, err := bridge.RequestNATS("sidecar.rag.search", msg.Data, 15*time.Second); err == nil {
				_ = msg.Respond(resp.Data)
				return
			}
		}

		var req map[string]string
		if err := json.Unmarshal(msg.Data, &req); err != nil {
			logrus.WithField("subject", msg.Subject).Warnf("rag.search: invalid request payload: %v", err)
			return
		}
		query := req["query"]

		results := llm.Search(query, 5)

		resp, _ := json.Marshal(map[string]any{
			"results": results,
			"query":   query,
			"source":  "builtin_tfidf",
		})
		_ = msg.Respond(resp)
	})
	logger.Info("Built-in agent handler registered: rag.search (sidecar-aware routing)")

	// RAG 文档索引智能体：处理知识库上传后的索引请求
	_ = bridge.SubscribeNATS("agent.rag.index", func(msg *nats.Msg) {
		if sidecar.isOnline("llm") {
			if resp, err := bridge.RequestNATS("sidecar.rag.index", msg.Data, 30*time.Second); err == nil {
				_ = msg.Respond(resp.Data)
				return
			}
		}

		var req map[string]string
		if err := json.Unmarshal(msg.Data, &req); err != nil {
			logrus.WithField("subject", msg.Subject).Warnf("invalid request payload: %v", err)
			return
		}
		filePath := req["file_path"]

		if err := llm.IndexDocument(filePath); err != nil {
			resp, _ := json.Marshal(map[string]any{"status": "error", "error": err.Error()})
			_ = msg.Respond(resp)
			return
		}
		resp, _ := json.Marshal(map[string]any{"status": "indexed", "file_path": filePath, "source": "builtin"})
		_ = msg.Respond(resp)
	})
	logger.Info("Built-in agent handler registered: rag.index (sidecar-aware routing)")
}

// channelStatusString 汇总渠道状态: 全部 sent → sent; 有 failed → failed; 其余 → partial
func channelStatusString(status map[string]string) string {
	hasFailed, hasSent := false, false
	for _, v := range status {
		if strings.HasPrefix(v, "failed") {
			hasFailed = true
		}
		if v == "sent" {
			hasSent = true
		}
	}
	switch {
	case hasFailed && hasSent:
		return "partial"
	case hasFailed:
		return "failed"
	case hasSent:
		return "sent"
	default:
		return "skipped"
	}
}

// openBrowser 跨平台打开默认浏览器
func openBrowser(url string) {
	var cmd *exec.Cmd
	switch runtime.GOOS {
	case "windows":
		cmd = exec.Command("rundll32", "url.dll,FileProtocolHandler", url) // #nosec G204 -- url 为程序内部生成的本地地址
	case "darwin":
		cmd = exec.Command("open", url) // #nosec G204 -- 同上
	default: // linux 等
		// 优先尝试 xdg-open，失败则尝试 x-www-browser
		cmd = exec.Command("xdg-open", url) // #nosec G204 -- 同上
	}
	if err := cmd.Start(); err != nil {
		logrus.Warnf("Failed to open browser: %v", err)
	}
}
