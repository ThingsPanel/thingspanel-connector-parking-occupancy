# ThingsPanel 停车占用与持久化预约

接入上游提供的停车场全量快照，发现停车场并上报容量、占用、余位和快照状态。每个停车场对应一个 ThingsPanel 设备。

## 支持范围

| 项目 | 当前支持 |
|---|---|
| 上游数据 | 本连接器定义的标准化 JSON 快照接口 |
| 发现 | 读取快照中的停车场 ID 和名称 |
| 遥测 | 容量、占用、余位、来源状态、快照时间、快照年龄和异常标记 |
| 数据校验 | 余位核对、超容量、负数、重复 ID、快照过期和未来时间检查 |
| 操作范围 | 默认只读，可显式启用持久化服务的车位预留与取消 |
| 厂商兼容 | 尚未实现厂商 API 适配 |

APDS 4.1 是停车数据模型和 API 规范。公开 API 有停车地点与观察记录接口，但没有通用实时占用和余位快照读取端点。因此本插件不会把标准化 JSON 接口描述为 APDS 或某个厂商 API。许可和核验链接见 [THIRD_PARTY.md](THIRD_PARTY.md)。

## 安装与配置

安装包样例位于 `device-connector.yaml`。平台安装时使用实际分配的镜像和插件目录信息。安装后在服务接入点填写：

- `base_url`：提供标准化快照的 HTTP 或 HTTPS 服务根地址。
- `api_key`：可选 Bearer 密钥，由上游服务要求时填写。
- `stale_after_seconds`：快照过期阈值，默认 300 秒。

连接器每 15 秒读取一次 `GET {base_url}/v1/parking/snapshots`。发现接口读取同一快照源。

## 上游格式

```json
{
  "facilities": [
    {
      "id": "garage-north",
      "name": "北区停车场",
      "capacity": 240,
      "occupied": 183,
      "available": 57,
      "observed_at": "2026-12-29T08:00:00Z",
      "status": "open"
    }
  ]
}
```

`id` 和带时区的 RFC 3339 `observed_at` 必填。三个计数字段为非负整数，可按来源能力省略。响应由 `facilities` 数组组成。若启用密钥，连接器发送 `Authorization: Bearer <api_key>`。

## 遥测字段

| 字段 | 含义 |
|---|---|
| `capacity` | 停车位总量，源数据提供时输出 |
| `occupied` | 已占用数量，源数据提供时输出 |
| `available` | 有容量和占用量时按 `capacity - occupied - reserved`（未提供 reserved 时按 0） 计算；若缺少其中任一值，则采用来源余位 |
| `observed_at` | 来源快照时间，UTC RFC 3339 |
| `snapshot_age_seconds` | 快照年龄秒数 |
| `snapshot_stale` | 年龄超过配置阈值时为 true |
| `source_status` | 来源状态，源数据提供时输出 |
| `anomaly`、`anomaly_codes` | 异常标记及代码数组 |

已定义的异常代码包括 `occupied_exceeds_capacity`、`available_mismatch` 和 `observed_at_in_future`。占用超过容量时保留来源计数并标异常，不生成负余位。重复 ID、负数、缺少必需字段或无法解析的响应会导致该批快照被拒绝。全量快照每轮重新计算，不累计进出事件。

## 安全与数据边界

默认只读取标准化快照并发布绑定设备的 MQTT 遥测。启用管理契约后，可对已绑定停车场执行预留与取消。没有车辆标识或车牌字段。API 密钥放在租户接入配置中，不应写入安装清单、镜像或样例文件。建议使用 HTTPS 保护跨网络传输。平台托管身份和设备 MQTT 凭据由 ThingsPanel SDK 处理。

## 开发检查

```sh
go test ./...
```

## 排障

- 发现为空时，先确认上游 `GET /v1/parking/snapshots` 返回 HTTP 200 和非空 `facilities`。
- 401 或 403 时，核对上游要求的 Bearer 密钥是否配置正确。
- 没有余位时，确认来源是否提供 `capacity` 与 `occupied`，或 `available`。
- `snapshot_stale=true` 时，检查来源快照是否持续更新，或调整过期阈值。
- `available_mismatch` 表示来源余位与容量减占用不相等，遥测余位使用计算值。
- `occupied_exceeds_capacity` 表示来源占用大于总位数，需回到源平台核对快照。

## 许可

本目录新增代码采用 MIT，见 [LICENSE](LICENSE)。第三方来源和许可核对见 [THIRD_PARTY.md](THIRD_PARTY.md)。

## 可选停车管理

接入点设置 `enable_control=true` 并选择 `management_contract=parking-management-v1` 后，连接器用已绑定设备凭据订阅 `plugin/parking-occupancy/devices/command/<平台device_number>/+`。载荷采用下例。目标停车场和地址来自绑定配置，命令参数不接受任意地址或其他停车场。

```json
{"method":"reserve","params":{"reservation_id":"demo-1","spaces":3}}
```

```json
{"method":"cancel_reservation","params":{"reservation_id":"demo-1"}}
```

`reservation_id` 允许 1 至 100 个字母、数字及 `_.:-`，spaces 为 1 至 1000 的整数。响应发布至 `devices/command/response/<message_id>`。result 为 0 表示写入后已独立查询预约状态并读取停车快照，失败或未确认返回 1。相同消息 ID 在当前进程中被拒绝，相同预约编号与相同数量的重复预留由预约服务幂等处理，参数冲突返回 409。取消后保留预约记录，重复取消幂等成功。

自定义参考契约在配置地址下提供以下路径，版本为 v1。

- `PUT /v1/parking/management/facilities/{facility_id}/reservations/{reservation_id}`，JSON 请求体为 `{"spaces":3}`。
- `DELETE` 同一路径取消预约。
- `GET` 同一路径独立返回 `{"spaces":3,"status":"active"}` 或 cancelled 状态。
- `GET /v1/parking/snapshots` 继续提供全量快照，增加整数 `reserved`。余位等于容量减占用减有效预留数。

管理路径成功返回 HTTP 200。配套 SQLite 服务用事务约束余位，保留预留及取消记录。服务独立部署，单实例单停车场，必须挂载持久卷。容量与占用由配置提供，车辆进出数据需另接业务系统。此契约由本项目定义，与真实厂商 API 的对接需要单独实现。

## 配套预约服务 1.1.2

[部署、鉴权与备份](reservation-service/DEPLOY.md) · [Python 服务](reservation-service/service.py)

在仓库根目录运行 `python3 -B reservation-service/persistence_test.py` 检查并发余位、重复请求和进程重启。跨网络部署请使用 HTTPS 和独立凭据。

### 读回重试

1.1.2 在预约写入或取消后，仅针对临时查询故障有限次重查。写入不会自动重发。若仍未确认，请先按原预约编号核对账本及余位，再决定是否需要操作。
预约与取消后的独立 GET 回读遇网络错误或 HTTP 500/502/503/504 时最多尝试 3 次，间隔 100、200 毫秒。预约和快照回读分别限制在 2 秒以内，单次请求最长 600 毫秒，整体控制仍受 10 秒时限约束。PUT/DELETE 不自动重发，权限错误、404 和业务状态不符不重试。失败 ACK 含固定错误类别及 HTTP 状态，不包含密钥、地址或响应正文。上游已执行但回读失败时仍返回未确认，需要按预约编号查询实际结果。
