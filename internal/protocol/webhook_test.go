package protocol

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/edgelite/edgeagent-hub/internal/models"
	"github.com/sirupsen/logrus"
)

func newTestReceiver(cfg WebhookConfig, handler func(string, models.SensorEnvelope)) *WebhookReceiver {
	logger := logrus.New()
	logger.SetLevel(logrus.PanicLevel)
	w := NewWebhookReceiver(cfg, logger.WithField("t", "test"))
	if handler != nil {
		w.SetDataHandler(handler)
	}
	return w
}

func postJSON(body string, header, key string) (*httptest.ResponseRecorder, *http.Request) {
	req := httptest.NewRequest(http.MethodPost, "/webhook/data", strings.NewReader(body))
	if header != "" {
		req.Header.Set(header, key)
	}
	req.RemoteAddr = "192.168.1.50:12345"
	rw := httptest.NewRecorder()
	return rw, req
}

func TestWebhookAuth(t *testing.T) {
	cases := []struct {
		name          string
		secret        string
		cfgHeaderName string
		reqHeaderName string
		key           string
		want          int
	}{
		{"无密钥配置直接放行", "", "", "X-Webhook-Key", "", http.StatusOK},
		{"默认 header 密钥正确", "s3cret", "", "X-Webhook-Key", "s3cret", http.StatusOK},
		{"默认 header 密钥错误", "s3cret", "", "X-Webhook-Key", "wrong", http.StatusUnauthorized},
		{"默认 header 密钥缺失", "s3cret", "", "X-Webhook-Key", "", http.StatusUnauthorized},
		{"自定义 header 名匹配", "s3cret", "X-Api-Key", "X-Api-Key", "s3cret", http.StatusOK},
		{"自定义 header 名不一致", "s3cret", "X-Api-Key", "X-Webhook-Key", "s3cret", http.StatusUnauthorized},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			w := newTestReceiver(WebhookConfig{AuthSecret: tc.secret, AuthHeader: tc.cfgHeaderName}, nil)
			rw, req := postJSON(`{"device_id":"d1","metrics":{"t":1}}`, tc.reqHeaderName, tc.key)
			w.handleWebhook(rw, req)
			if rw.Code != tc.want {
				t.Fatalf("got %d, want %d", rw.Code, tc.want)
			}
		})
	}
}

func TestWebhookAllowedIPs(t *testing.T) {
	cases := []struct {
		name   string
		rules  []string
		addr   string
		method string
		want   int
	}{
		{"精确 IP 命中", []string{"192.168.1.50"}, "192.168.1.50:9999", http.MethodPost, http.StatusOK},
		{"CIDR 命中", []string{"192.168.0.0/16"}, "192.168.7.9:1234", http.MethodPost, http.StatusOK},
		{"白名单外拒绝", []string{"10.0.0.0/8"}, "192.168.1.50:1", http.MethodPost, http.StatusForbidden},
		{"非 POST 拒绝", nil, "192.168.1.50:1", http.MethodGet, http.StatusMethodNotAllowed},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			w := newTestReceiver(WebhookConfig{AllowedIPs: tc.rules}, nil)
			req := httptest.NewRequest(tc.method, "/webhook/data", strings.NewReader(`{"device_id":"d1"}`))
			req.RemoteAddr = tc.addr
			rw := httptest.NewRecorder()
			w.handleWebhook(rw, req)
			if rw.Code != tc.want {
				t.Fatalf("got %d, want %d", rw.Code, tc.want)
			}
		})
	}
}

func TestWebhookPayloadDefaults(t *testing.T) {
	var captured models.SensorEnvelope
	w := newTestReceiver(WebhookConfig{}, func(id string, env models.SensorEnvelope) {
		captured = env
	})
	rw, req := postJSON(`{"device_id":"dev-42","metrics":{"temp":23.5}}`, "", "")
	w.handleWebhook(rw, req)
	if rw.Code != http.StatusOK {
		t.Fatalf("got %d", rw.Code)
	}
	if captured.DeviceID != "dev-42" {
		t.Fatalf("device_id = %q", captured.DeviceID)
	}
	if captured.Protocol != "http_webhook" {
		t.Fatalf("protocol = %q", captured.Protocol)
	}
	if captured.Timestamp == 0 {
		t.Fatal("timestamp should be filled")
	}
	if v, ok := captured.Metrics["temp"]; !ok || v != 23.5 {
		t.Fatalf("metrics.temp = %v", captured.Metrics["temp"])
	}
}

func TestWebhookInvalidJSON(t *testing.T) {
	w := newTestReceiver(WebhookConfig{}, nil)
	rw, req := postJSON(`{not-json`, "", "")
	w.handleWebhook(rw, req)
	if rw.Code != http.StatusBadRequest {
		t.Fatalf("got %d, want 400", rw.Code)
	}
	var resp map[string]string
	if err := json.Unmarshal(rw.Body.Bytes(), &resp); err == nil && resp["status"] == "received" {
		t.Fatal("invalid JSON must not be accepted")
	}
}
