package protocol

import (
	"context"
	"crypto/rand"
	"crypto/rsa"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"fmt"
	"math/big"
	"os"
	"path/filepath"
	"sync"
	"time"

	"github.com/edgelite/edgeagent-hub/internal/models"
	"github.com/gopcua/opcua"
	"github.com/gopcua/opcua/ua"
	"github.com/sirupsen/logrus"
)

// OPCUANodeConfig 定义一个 OPC UA 节点配置
type OPCUANodeConfig struct {
	NodeID    string  `yaml:"node_id" json:"node_id"`
	Name      string  `yaml:"name" json:"name"`
	Unit      string  `yaml:"unit" json:"unit"`
	Scale     float64 `yaml:"scale" json:"scale"`
	Offset    float64 `yaml:"offset" json:"offset"`
	Deadband  float64 `yaml:"deadband" json:"deadband"`
}

// OPCUADeviceConfig 定义一个 OPC UA 设备配置
type OPCUADeviceConfig struct {
	DeviceID      string            `yaml:"device_id" json:"device_id"`
	Endpoint      string            `yaml:"endpoint" json:"endpoint"`
	SecurityMode  string            `yaml:"security_mode" json:"security_mode"` // none, sign, signandencrypt
	Policy        string            `yaml:"policy" json:"policy"`
	CertFile      string            `yaml:"cert_file" json:"cert_file"`
	KeyFile       string            `yaml:"key_file" json:"key_file"`
	AuthMode      string            `yaml:"auth_mode" json:"auth_mode"` // anonymous, username
	Username      string            `yaml:"username" json:"username"`
	Password      string            `yaml:"password" json:"password"`
	Timeout       time.Duration     `yaml:"timeout" json:"timeout"`
	PollInterval  time.Duration     `yaml:"poll_interval" json:"poll_interval"`
	Nodes         []OPCUANodeConfig `yaml:"nodes" json:"nodes"`
}

// OPCUAClient 是一个基于 gopcua 的 OPC UA 客户端适配器（真实采集实现）
type OPCUAClient struct {
	config OPCUADeviceConfig
	logger *logrus.Entry
	mu     sync.Mutex
	stopCh chan struct{}
	handler func(deviceID string, envelope models.SensorEnvelope)

	uaClient *opcua.Client

	// lastValues 用于死区过滤
	lastValues map[string]float64
}

// NewOPCUAClient 创建 OPC UA 客户端
func NewOPCUAClient(config OPCUADeviceConfig, logger *logrus.Entry) *OPCUAClient {
	if config.Timeout == 0 {
		config.Timeout = 5 * time.Second
	}
	if config.PollInterval == 0 {
		config.PollInterval = 2 * time.Second
	}
	if config.SecurityMode == "" {
		config.SecurityMode = "none"
	}
	if config.AuthMode == "" {
		config.AuthMode = "anonymous"
	}
	return &OPCUAClient{
		config:     config,
		logger:     logger,
		stopCh:     make(chan struct{}),
		lastValues: make(map[string]float64),
	}
}

// SetDataHandler 设置数据回调
func (c *OPCUAClient) SetDataHandler(handler func(deviceID string, envelope models.SensorEnvelope)) {
	c.handler = handler
}

// securityPolicyURI 将简写策略映射为 OPC UA 标准安全策略 URI
func securityPolicyURI(policy string) string {
	switch policy {
	case "basic256":
		return "http://opcfoundation.org/UA/SecurityPolicy#Basic256"
	case "basic256sha256":
		return "http://opcfoundation.org/UA/SecurityPolicy#Basic256Sha256"
	case "aes128sha256rsassa256":
		return "http://opcfoundation.org/UA/SecurityPolicy#Aes128_Sha256_RsaOaep"
	default:
		return "http://opcfoundation.org/UA/SecurityPolicy#None"
	}
}

// securityModeString 将简写安全模式映射为标准字符串
func securityModeString(mode string) string {
	switch mode {
	case "sign":
		return "Sign"
	case "signandencrypt":
		return "SignAndEncrypt"
	default:
		return "None"
	}
}

// ensureCertificate 为 Sign/SignAndEncrypt 模式生成自签名证书（若未提供）
// 证书存储在 data/opcua_certs/<deviceID>.pem / .key
func (c *OPCUAClient) ensureCertificate() (certFile, keyFile string, err error) {
	certFile = c.config.CertFile
	keyFile = c.config.KeyFile
	if certFile != "" && keyFile != "" {
		return certFile, keyFile, nil
	}

	certDir := filepath.Join("data", "opcua_certs")
	if err := os.MkdirAll(certDir, 0o700); err != nil {
		return "", "", fmt.Errorf("create cert dir: %w", err)
	}
	certFile = filepath.Join(certDir, c.config.DeviceID+".pem")
	keyFile = filepath.Join(certDir, c.config.DeviceID+".key")

	if _, statErr := os.Stat(certFile); statErr == nil {
		// 已存在，直接复用
		return certFile, keyFile, nil
	}

	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		return "", "", fmt.Errorf("generate key: %w", err)
	}
	serial, err := rand.Int(rand.Reader, new(big.Int).Lsh(big.NewInt(1), 128))
	if err != nil {
		return "", "", fmt.Errorf("generate serial: %w", err)
	}
	tmpl := &x509.Certificate{
		SerialNumber:          serial,
		Subject:               pkix.Name{CommonName: "EdgeAgent-Hub " + c.config.DeviceID},
		NotBefore:             time.Now().Add(-time.Hour),
		NotAfter:              time.Now().AddDate(5, 0, 0),
		KeyUsage:              x509.KeyUsageDigitalSignature | x509.KeyUsageKeyEncipherment,
		ExtKeyUsage:           []x509.ExtKeyUsage{x509.ExtKeyUsageClientAuth, x509.ExtKeyUsageServerAuth},
		BasicConstraintsValid: true,
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	if err != nil {
		return "", "", fmt.Errorf("create certificate: %w", err)
	}
	certPEM := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})
	keyPEM := pem.EncodeToMemory(&pem.Block{Type: "RSA PRIVATE KEY", Bytes: x509.MarshalPKCS1PrivateKey(key)})
	if err := os.WriteFile(certFile, certPEM, 0o600); err != nil {
		return "", "", fmt.Errorf("write cert: %w", err)
	}
	if err := os.WriteFile(keyFile, keyPEM, 0o600); err != nil {
		return "", "", fmt.Errorf("write key: %w", err)
	}
	c.logger.Infof("OPC UA: generated self-signed certificate for %s", c.config.DeviceID)
	return certFile, keyFile, nil
}

// Connect 连接 OPC UA 服务器
func (c *OPCUAClient) Connect() error {
	c.mu.Lock()
	defer c.mu.Unlock()

	if c.uaClient != nil {
		return nil
	}

	securityMode := securityModeString(c.config.SecurityMode)
	opts := []opcua.Option{
		opcua.SecurityPolicy(securityPolicyURI(c.config.Policy)),
		opcua.SecurityModeString(securityMode),
		opcua.AutoReconnect(true),
	}

	// Sign/SignAndEncrypt 模式需要客户端证书
	if securityMode == "Sign" || securityMode == "SignAndEncrypt" {
		certFile, keyFile, err := c.ensureCertificate()
		if err != nil {
			return fmt.Errorf("certificate required for %s mode: %w", securityMode, err)
		}
		opts = append(opts, opcua.CertificateFile(certFile), opcua.PrivateKeyFile(keyFile))
	}

	// 身份认证
	switch c.config.AuthMode {
	case "username":
		opts = append(opts, opcua.AuthUsername(c.config.Username, c.config.Password))
	default:
		opts = append(opts, opcua.AuthAnonymous())
	}

	c.logger.Infof("OPC UA connecting to %s (device: %s, security: %s/%s, auth: %s)",
		c.config.Endpoint, c.config.DeviceID, c.config.Policy, c.config.SecurityMode, c.config.AuthMode)

	client, err := opcua.NewClient(c.config.Endpoint, opts...)
	if err != nil {
		return fmt.Errorf("opcua client %s: %w", c.config.Endpoint, err)
	}
	connCtx, connCancel := context.WithTimeout(context.Background(), c.config.Timeout)
	defer connCancel()
	if err := client.Connect(connCtx); err != nil {
		return fmt.Errorf("opcua connect %s: %w", c.config.Endpoint, err)
	}
	c.uaClient = client
	c.logger.Infof("OPC UA connected: %s", c.config.Endpoint)
	return nil
}

// Disconnect 断开 OPC UA 连接
func (c *OPCUAClient) Disconnect() error {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.uaClient != nil {
		_ = c.uaClient.Close(context.Background())
		c.uaClient = nil
	}
	return nil
}

// IsConnected 返回连接状态
func (c *OPCUAClient) IsConnected() bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.uaClient != nil
}

// StartPolling 启动轮询
func (c *OPCUAClient) StartPolling() {
	go c.pollLoop()
}

// Stop 停止
func (c *OPCUAClient) Stop() {
	close(c.stopCh)
	_ = c.Disconnect()
}

// pollLoop 轮询循环（gopcua AutoReconnect 处理重连）
func (c *OPCUAClient) pollLoop() {
	ticker := time.NewTicker(c.config.PollInterval)
	defer ticker.Stop()

	for {
		select {
		case <-c.stopCh:
			return
		case <-ticker.C:
			if !c.IsConnected() {
				if err := c.Connect(); err != nil {
					c.logger.Warnf("OPC UA reconnect failed for %s: %v", c.config.DeviceID, err)
					continue
				}
			}
			envelope, err := c.ReadAll()
			if err != nil {
				c.logger.Warnf("OPC UA read failed for %s: %v", c.config.DeviceID, err)
				continue
			}
			if c.handler != nil && envelope != nil {
				c.handler(c.config.DeviceID, *envelope)
			}
		}
	}
}

// ReadAll 读取所有配置的节点（批量 Read，一次往返）
func (c *OPCUAClient) ReadAll() (*models.SensorEnvelope, error) {
	c.mu.Lock()
	defer c.mu.Unlock()

	if c.uaClient == nil {
		return nil, fmt.Errorf("OPC UA server not connected at %s", c.config.Endpoint)
	}

	nodesToRead := make([]*ua.ReadValueID, 0, len(c.config.Nodes))
	for _, node := range c.config.Nodes {
		id, err := ua.ParseNodeID(node.NodeID)
		if err != nil {
			c.logger.Debugf("OPC UA invalid node id %q: %v", node.NodeID, err)
			continue
		}
		nodesToRead = append(nodesToRead, &ua.ReadValueID{NodeID: id})
	}
	if len(nodesToRead) == 0 {
		return nil, nil
	}

	ctx, cancel := context.WithTimeout(context.Background(), c.config.Timeout)
	defer cancel()
	resp, err := c.uaClient.Read(ctx, &ua.ReadRequest{NodesToRead: nodesToRead})
	if err != nil {
		return nil, fmt.Errorf("opcua read: %w", err)
	}

	metrics := make(map[string]float64)
	units := make(map[string]string)
	changed := false

	for i, node := range c.config.Nodes {
		if i >= len(resp.Results) {
			break
		}
		dv := resp.Results[i]
		if dv.Status != ua.StatusOK {
			c.logger.Debugf("OPC UA node %s status: %v", node.Name, dv.Status)
			continue
		}
		val, ok := numericValue(dv.Value.Value())
		if !ok {
			continue
		}
		// 缩放与偏移
		if node.Scale != 0 {
			val = val*node.Scale + node.Offset
		} else if node.Offset != 0 {
			val = val + node.Offset
		}

		// 死区过滤
		if node.Deadband > 0 {
			if lastVal, ok := c.lastValues[node.Name]; ok {
				diff := val - lastVal
				if diff < 0 {
					diff = -diff
				}
				if diff < node.Deadband {
					continue
				}
			}
		}

		c.lastValues[node.Name] = val
		metrics[node.Name] = val
		if node.Unit != "" {
			units[node.Name] = node.Unit
		}
		changed = true
	}

	if !changed {
		return nil, nil
	}

	return &models.SensorEnvelope{
		DeviceID:  c.config.DeviceID,
		Protocol:  "opcua",
		Timestamp: time.Now().UnixMilli(),
		Metrics:   metrics,
		Metadata: models.EnvelopeMetadata{
			Unit:    units,
			Quality: "good",
			Source:  c.config.Endpoint,
		},
	}, nil
}

// numericValue 将 OPC UA Variant 值转换为 float64
func numericValue(v any) (float64, bool) {
	switch x := v.(type) {
	case float64:
		return x, true
	case float32:
		return float64(x), true
	case int8:
		return float64(x), true
	case int16:
		return float64(x), true
	case int32:
		return float64(x), true
	case int64:
		return float64(x), true
	case uint8:
		return float64(x), true
	case uint16:
		return float64(x), true
	case uint32:
		return float64(x), true
	case uint64:
		return float64(x), true
	case bool:
		if x {
			return 1, true
		}
		return 0, true
	default:
		return 0, false
	}
}
