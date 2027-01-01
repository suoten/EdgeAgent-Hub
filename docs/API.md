# EdgeAgent-Hub REST API 文档

> 基础地址：`http://<host>:8080`（默认端口 8080）
> 认证方式：JWT Bearer Token（`Authorization: Bearer <access_token>`）
> RBAC 角色：`admin`（全部权限）/ `operator`（业务操作）/ `viewer`（只读）

## 快速开始

```bash
# 1. 登录获取 token
curl -s -X POST http://127.0.0.1:8080/api/v1/auth/login \
  -H "Content-Type: application/json" \
  -d '{"username":"admin","password":"<初始密码>"}'

# 响应
# {"access_token":"eyJ...","refresh_token":"eyJ...","expires_in":3600,...}

# 2. 携带 token 调用业务 API
curl -s http://127.0.0.1:8080/api/v1/models \
  -H "Authorization: Bearer <access_token>"
```

**Token 生命周期**：access_token 短期有效（默认 1h），refresh_token 长期（默认 24h）。过期后调 `/auth/refresh` 续期。改密/重置密码/删除用户会吊销该用户全部 token。

---

## 端点总览

| 方法 | 路径 | 权限 | 说明 |
|------|------|------|------|
| POST | `/api/v1/auth/login` | 公开（限流 10/min） | 登录 |
| POST | `/api/v1/auth/refresh` | 公开（限流 10/min） | 刷新 token |
| POST | `/api/v1/auth/logout` | 登录 | 登出并吊销当前 token |
| POST | `/api/v1/auth/change-password` | 登录 | 修改自己的密码 |
| POST | `/api/v1/data/ingest` | 登录 | 传感器数据上报 |
| GET | `/api/v1/models` | 登录 | 模型列表 |
| POST | `/api/v1/models/load` | operator | 加载模型 |
| POST | `/api/v1/models/upload` | operator | 上传模型（.onnx/.gguf ≤ 2GB） |
| POST | `/api/v1/models/unload` | operator | 卸载模型 |
| POST | `/api/v1/models/switch` | operator | A/B 分区切换 |
| POST | `/api/v1/models/rollback` | operator | 回滚 |
| GET | `/api/v1/models/llm-config` | 登录 | 查询 LLM 配置 |
| PUT | `/api/v1/models/llm-config` | operator | 更新 LLM 配置（热生效） |
| POST | `/api/v1/models/llm-config/test` | operator | 测试 LLM 连接 |
| GET | `/api/v1/workflows` | 登录 | 工作流列表 |
| POST | `/api/v1/workflows` | operator | 创建工作流 |
| PUT | `/api/v1/workflows/:id` | operator | 更新工作流 |
| POST | `/api/v1/workflows/:id/trigger` | operator | 手动触发 |
| GET | `/api/v1/workflows/executions` | 登录 | 执行历史 |
| GET | `/api/v1/workflows/executions/:id` | 登录 | 执行详情 |
| GET | `/api/v1/devices` | 登录 | 设备列表（含协议连接状态） |
| GET | `/api/v1/alerts` | 登录 | 告警列表（分页） |
| PUT | `/api/v1/alerts/:id/ack` | operator | 确认告警 |
| PUT | `/api/v1/alerts/:id/resolve` | operator | 标记已解决 |
| POST | `/api/v1/knowledge/upload` | operator | 上传知识库文档（.txt/.md ≤ 10MB） |
| GET | `/api/v1/knowledge/search` | viewer | 知识检索 |
| GET | `/api/v1/knowledge/documents` | 登录 | 知识库文档列表 |
| POST | `/api/v1/ota/check` | operator | OTA 检查 |
| POST | `/api/v1/ota/apply` | operator | OTA 应用 |
| GET | `/api/v1/ota/tasks` | viewer | OTA 任务列表 |
| GET | `/api/v1/system/health` | viewer | 系统健康 |
| GET | `/api/v1/system/metrics` | viewer | 系统指标 |
| POST | `/api/v1/system/offline-mode` | operator | 设置离线模式 |
| GET | `/api/v1/system/logs/export` | admin | 导出系统日志 |
| POST | `/api/v1/system/backup` | admin | 数据库备份（保留 10 份） |
| POST | `/api/v1/system/restore` | admin | 恢复备份 |
| POST | `/api/v1/chat` | viewer | AI 对话（内置引擎 / Sidecar） |
| GET | `/api/v1/audit/logs` | admin | 审计日志（分页） |
| GET | `/api/v1/security/users` | admin | 用户列表 |
| POST | `/api/v1/security/users` | admin | 创建用户 |
| DELETE | `/api/v1/security/users/:username` | admin | 删除用户 |
| POST | `/api/v1/security/users/:username/reset` | admin | 重置用户密码 |
| GET | `/api/v1/agents` | 登录 | 智能体列表 |
| POST | `/api/v1/agents/register` | admin | 注册外部智能体 |
| GET | `/health` | 公开 | 存活探针 |
| GET | `/metrics` | 公开 | Prometheus 指标 |

---

## 核心接口示例

### 登录 `POST /api/v1/auth/login`

```json
// 请求
{"username": "admin", "password": "your-password"}

// 200
{"access_token": "eyJ...", "refresh_token": "eyJ...", "token_type": "Bearer"}

// 429 限流
{"error": "too many login attempts, please retry later"}
```

### 数据上报 `POST /api/v1/data/ingest`

```json
// 请求
{
  "device_id": "sensor-001",
  "protocol": "mqtt",
  "timestamp": 1735689600000,
  "metrics": {"temperature": 23.5, "humidity": 60.2},
  "metadata": {"unit": {"temperature": "°C"}, "source": "192.168.1.10"}
}

// 200
{"status": "accepted"}
```

数据经 NATS 主题 `edgelite.sensors.<device_id>` 进入编排引擎，可触发工作流自动告警。

### 分页查询 `GET /api/v1/alerts?page=1&page_size=20`

```json
// 200
{
  "alerts": [{"id": "a1", "severity": "critical", "message": "...", "status": "active"}],
  "total": 42,
  "page": 1,
  "page_size": 20
}
```

### LLM 配置 `PUT /api/v1/models/llm-config`（admin/operator，热更新无需重启）

```json
// 请求
{
  "provider": "glm",
  "api_key": "sk-...",
  "base_url": "https://open.bigmodel.cn/api/paas/v4",
  "model": "glm-4-flash"
}

// 200
{"status": "ok", "message": "saved and applied"}
```

### 用户管理 `POST /api/v1/security/users`（admin）

```json
// 请求
{"username": "ops01", "password": "StrongPass!123", "role": "operator"}

// 200
{"status": "ok"}
```

---

## 错误码约定

| HTTP | 含义 |
|------|------|
| 400 | 参数错误（JSON 含 `error` 字段说明） |
| 401 | 未认证 / token 过期 / token 已吊销 |
| 403 | 权限不足（RBAC 拒绝）或 IP 不在白名单 |
| 404 | 资源不存在（API 路径返回 JSON） |
| 429 | 限流（登录 10/min，全局按配置） |
| 500 | 服务端错误 |

## 速率限制

- 登录/刷新：每 IP 每分钟 10 次
- 全局 API：默认按 `security.rate_limit_per_minute` 配置
- 连续登录失败 5 次：锁定 15 分钟
