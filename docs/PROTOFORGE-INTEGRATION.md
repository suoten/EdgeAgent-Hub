# EdgeAgent-Hub × ProtoForge OPC UA 联调指南

> 无硬件验证 EdgeAgent-Hub 的 OPC UA 采集链路：用 ProtoForge（零硬件工业协议模拟器，
> github.com/suoten/ProtoForge）模拟一台 OPC UA 电力仪表，EdgeAgent-Hub 作为客户端真实采集。
>
> 本联调已于 2027-01 实测通过：采集 → 质量评分 → NATS `edgelite.sensors.<device_id>` 全链路 OK。

## 1. 启动 ProtoForge

```bash
cd ProtoForge
python -m protoforge run --host 127.0.0.1 --port 8000
# Web UI: http://127.0.0.1:8000（管理员密码见 ProtoForge/data/.admin_password）
```

## 2. 创建并启动 OPC UA 电力仪表

方式 A（Web UI）：设备管理 → 新建设备 → 协议选 `opcua`，模板选 `opcua_power_meter`（电力仪表）→ 保存 → 启动。

方式 B（API）：

```bash
TOKEN=$(curl -s -X POST http://127.0.0.1:8000/api/v1/auth/login \
  -H "Content-Type: application/json" \
  -d '{"username":"admin","password":"<你的密码>"}' | python -c "import json,sys;print(json.load(sys.stdin)['access_token'])")

curl -X POST -H "Authorization: Bearer $TOKEN" -H "Content-Type: application/json" \
  http://127.0.0.1:8000/api/v1/devices -d '{
  "id": "pfpower1", "name": "ProtoForge电力仪表(联调)", "protocol": "opcua",
  "template_id": "opcua_power_meter",
  "points": [
    {"name":"voltage_a","address":"ns=2;s=VoltageA","data_type":"float32","unit":"V","access_mode":"r","generator_type":"sine","generator_config":{"period":8.0},"min_value":200,"max_value":250},
    {"name":"voltage_b","address":"ns=2;s=VoltageB","data_type":"float32","unit":"V","access_mode":"r","generator_type":"sine","generator_config":{"period":8.0},"min_value":200,"max_value":250},
    {"name":"voltage_c","address":"ns=2;s=VoltageC","data_type":"float32","unit":"V","access_mode":"r","generator_type":"sine","generator_config":{"period":8.0},"min_value":200,"max_value":250},
    {"name":"current","address":"ns=2;s=Current","data_type":"float32","unit":"A","access_mode":"r","generator_type":"sine","generator_config":{"period":8.0},"min_value":0,"max_value":50},
    {"name":"power","address":"ns=2;s=Power","data_type":"float32","unit":"kW","access_mode":"r","generator_type":"sine","generator_config":{"period":8.0},"min_value":0,"max_value":30},
    {"name":"energy","address":"ns=2;s=Energy","data_type":"float64","unit":"kWh","access_mode":"r","generator_type":"sine","generator_config":{"period":8.0},"min_value":0,"max_value":1000}
  ],
  "protocol_config": {"server_name":"ProtoForge OPC-UA Server","namespace":"urn:protoforge:simulation","security_mode":"None"}
}'

curl -X POST -H "Authorization: Bearer $TOKEN" http://127.0.0.1:8000/api/v1/devices/pfpower1/start
```

启动成功后 ProtoForge 的 OPC UA Server 监听 `opc.tcp://0.0.0.0:4840/protoforge`。
点位的实际 NodeID 可在设备详情查看（`ns=2;s=VoltageA` 这类字符串 NodeID）。

## 3. 配置 EdgeAgent-Hub

编辑 `configs/config.yaml`，把 `protocols.opcua.enabled` 改为 `true`（仓库里已内置
一份与本指南对应的 `pfpower1` 联调配置模板，直接启用即可），然后启动 Hub：

```bash
go build -o edgehub ./cmd/edgehub
HUB_ADMIN_PASSWORD=<你的密码> ./edgehub
```

启动日志应看到：

```
OPC UA connecting to opc.tcp://127.0.0.1:4840/protoforge (device: pfpower1, security: /none, auth: anonymous)
OPC UA connected: opc.tcp://127.0.0.1:4840/protoforge
Added OPC UA device: pfpower1 (opc.tcp://127.0.0.1:4840/protoforge)
```

## 4. 验证数据流

登录 Hub 控制台（http://localhost:8080，账号 admin），或直接订阅 NATS：

```go
// go run：订阅 edgelite.sensors.> 即可看到 2 秒一帧的采集数据
nc, _ := nats.Connect("nats://127.0.0.1:4222")
sub, _ := nc.SubscribeSync("edgelite.sensors.pfpower1")
msg, _ := sub.NextMsg(5 * time.Second)
fmt.Println(string(msg.Data))
```

实测输出示例：

```json
{"device_id":"pfpower1","protocol":"opcua","timestamp":1798772671837,
 "metrics":{"current":25.17,"energy":504.71,"power":15.12,"voltage_a":225.06,"voltage_b":225.11,"voltage_c":225.14},
 "metadata":{"unit":{"current":"A","energy":"kWh","power":"kW","voltage_a":"V","voltage_b":"V","voltage_c":"V"},"quality":"good","source":"opc.tcp://127.0.0.1:4840/protoforge"}}
```

## 5. 关键对接参数对照

| ProtoForge 侧 | EdgeAgent-Hub 侧 |
|------|------|
| endpoint `opc.tcp://<host>:4840/protoforge` | `endpoint`（客户端连 127.0.0.1:4840/protoforge） |
| namespace `urn:protoforge:simulation`（注册后 ns=2） | NodeID 直接写 `ns=2;s=<点位名>` |
| 点位 address `ns=N;s=xxx` / `ns=N;i=xxx` | `nodes[].node_id` 同格式，gopcua `ua.ParseNodeID` 解析 |
| 安全模式默认 None（NoSecurity） | `security_mode: none` + `auth_mode: anonymous` |
| 支持 Basic256Sha256 Sign/SignAndEncrypt | `policy: basic256sha256` + `security_mode: sign`（客户端证书自动生成，需在 ProtoForge 侧信任客户端证书） |

## 6. 实用提示

- **减少重复数据**：值稳定时每次轮询都会发布；给节点配 `deadband`（如 0.5）可过滤无变化数据。
- **真实 PLC 迁移**：对接真实设备只需改 `endpoint` 与 NodeID，Kepware/西门子/汇川等 OPC UA Server 通用。
- **联动工作流**：数据主题为 `edgelite.sensors.pfpower1`，编排 DSL 的 trigger 可写
  `nats/edgelite.sensors.pfpower1` 实现告警自动化。
