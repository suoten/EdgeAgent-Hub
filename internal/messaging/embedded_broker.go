package messaging

import (

	"fmt"
	"net"
	"strconv"

	mochi "github.com/mochi-mqtt/server/v2"
	"github.com/mochi-mqtt/server/v2/hooks/auth"
	"github.com/mochi-mqtt/server/v2/listeners"
	"github.com/mochi-mqtt/server/v2/packets"
	"github.com/sirupsen/logrus"
)

// EmbeddedBroker 是一个内嵌的 MQTT broker，用于在没有外部 MQTT broker 时提供消息服务
type EmbeddedBroker struct {
	server   *mochi.Server
	tcpPort  int
	logger   *logrus.Entry
}

// NewEmbeddedBroker 创建并启动一个内嵌 MQTT broker
// PERF-05: 严格端口模式 — 端口被占用时明确报错（不再静默漂移到 1884 等随机端口，
// 避免外部设备连到旧端口导致"看似启动成功实则失联"的隐蔽故障）
// SEC-07: 默认仅绑定 127.0.0.1（本机内部通信）；exposeLan=true 时绑定 0.0.0.0
// 并在配置了 mqtt.username/password 时启用账号认证
func NewEmbeddedBroker(preferredPort int, exposeLan bool, authUser, authPass string, logger *logrus.Entry) (*EmbeddedBroker, error) {
	port := preferredPort
	if !isPortAvailable(port) {
		return nil, fmt.Errorf("MQTT port %d is already in use (embedded broker runs in strict mode; stop the occupying process or configure an external broker)", port)
	}

	bindHost := "127.0.0.1"
	if exposeLan {
		bindHost = "0.0.0.0"
	}

	server := mochi.New(nil)

	// SEC-07: 认证策略
	if authUser != "" {
		// 基于配置的账号认证
		_ = server.AddHook(newConfigAuthHook(authUser, authPass), nil)
		logger.Infof("Embedded MQTT broker authentication enabled (user: %s)", authUser)
	} else if exposeLan {
		// 局域网开放但未配置认证：拒绝启动，防止任意主机伪造传感器数据
		return nil, fmt.Errorf("mqtt.expose_lan is enabled but no mqtt.username/password configured; set credentials or disable expose_lan (anonymous access on LAN is not allowed)")
	} else {
		// 仅本机绑定，允许本机进程匿名接入（内部通信）
		_ = server.AddHook(&auth.AllowHook{}, nil)
	}

	// 创建 TCP listener
	tcpListener := listeners.NewTCP(listeners.Config{
		Type:    "tcp",
		ID:      "embedded-tcp",
		Address: fmt.Sprintf("%s:%d", bindHost, port),
	})
	if err := server.AddListener(tcpListener); err != nil {
		return nil, fmt.Errorf("failed to add TCP listener on %s:%d: %w", bindHost, port, err)
	}

	// 启动 broker（非阻塞）
	go func() {
		if err := server.Serve(); err != nil {
			logger.Errorf("Embedded MQTT broker error: %v", err)
		}
	}()

	logger.Infof("Embedded MQTT broker started on %s:%d (strict port mode)", bindHost, port)

	return &EmbeddedBroker{
		server:  server,
		tcpPort: port,
		logger:  logger,
	}, nil
}

// configAuthHook 基于配置的用户名/密码认证钩子
type configAuthHook struct {
	mochi.HookBase
	user string
	pass string
}

func newConfigAuthHook(user, pass string) *configAuthHook {
	return &configAuthHook{user: user, pass: pass}
}

func (h *configAuthHook) ID() string {
	return "config-auth"
}

func (h *configAuthHook) Provides(b byte) bool {
	return b == mochi.OnConnectAuthenticate
}

func (h *configAuthHook) OnConnectAuthenticate(cl *mochi.Client, pk packets.Packet) bool {
	// 校验用户名与密码
	if string(pk.Connect.Username) == h.user && string(pk.Connect.Password) == h.pass {
		return true
	}
	h.Log.Error(fmt.Sprintf("MQTT authentication failed for client %s (username: %s)", cl.ID, string(pk.Connect.Username)))
	return false
}

// Port 返回实际监听的端口
func (b *EmbeddedBroker) Port() int {
	return b.tcpPort
}

// BrokerURL 返回 MQTT broker URL
func (b *EmbeddedBroker) BrokerURL() string {
	return fmt.Sprintf("tcp://127.0.0.1:%d", b.tcpPort)
}

// Close 关闭 broker
func (b *EmbeddedBroker) Close() {
	if b.server != nil {
		_ = b.server.Close()
	}
}

// isPortAvailable 检查端口是否可用
func isPortAvailable(port int) bool {
	addr := ":" + strconv.Itoa(port)
	ln, err := net.Listen("tcp", addr)
	if err != nil {
		return false
	}
	ln.Close()
	return true
}
