# 停车管理适配服务 1.1.1

服务实现本项目 `parking-management-v1` 契约，Python 3.12 标准库即可运行。每个实例管理一个停车场的预约账本。容量和占用由部署配置确定，本服务没有连接车辆进出系统，接入实际项目时需由该系统提供可信库存更新。未验证任何厂商接口。

## 本机部署

```sh
mkdir -p ./parking-data
PARKING_DB=./parking-data/state.sqlite3 CAPACITY=286 OCCUPIED=173 \
FACILITY_ID=campus-1229-parking-occupancy PORT=8080 \
python3 -B reservation-service/service.py
```

通过环境变量 `PARKING_API_KEY` 注入自选密钥，连接器的 `api_key` 配置同一密钥。未配置时不启用鉴权，仅适合隔离测试。跨网络部署应使用 HTTPS 反向代理，限制上游服务访问范围。密钥不要写入源码或镜像。

## 容器部署样例

```sh
docker build -t parking-management:1.1.1 reservation-service
docker volume create parking-management-data
docker run --name parking-management --restart unless-stopped \
  --network YOUR_NETWORK --network-alias parking-management \
  -v parking-management-data:/data \
  -e PARKING_API_KEY -e CAPACITY=286 -e OCCUPIED=173 \
  parking-management:1.1.1
```

以上为供部署方执行的样例，本次没有运行 Docker。镜像使用 UID 10001，持久目录需允许该 UID 写入。挂载整个 `/data`，SQLite 的主数据库和 WAL 文件需要位于同一个本地持久卷。不要把 WAL 数据库放在网络文件系统。多个停车场分别使用独立实例、独立卷和不同 FACILITY_ID。

## 持久化与并发

预约写入使用 SQLite `BEGIN IMMEDIATE`，在同一写事务中读取当前余位、判断容量并插入预约，提交后才返回成功。启用 WAL 和 `synchronous=FULL`。数据库锁等待最多 10 秒，存储失败返回 503，不返回成功。备份应使用 SQLite 在线备份接口，或者停服后复制完整数据目录。

预约 ID 是持久化业务幂等键。同 ID 同数量的有效预留重复返回原结果，同 ID 不同数量返回 409。取消状态保留在数据库中，重复取消返回成功，已取消 ID 再预留返回 409。重启不会清空预约或取消记录。磁盘、卷和操作系统的持久写入保证仍影响断电耐久性，本次只验证进程强制结束恢复。

CAPACITY、OCCUPIED 与 FACILITY_ID 只用于初始化，重启必须与数据库一致。配置不一致时拒绝启动，避免覆盖已持久化库存。当前不提供在线库存修改或自动同步真实进出场接口。

## 复现检查

从模块目录执行：

```sh
python3 -B reservation-service/persistence_test.py
python3 -B reservation-service/e2e.py
```

第一项用真实 HTTP 进程验证 20 路并发竞争 7 个余位、鉴权、幂等冲突、强制杀进程后的预约和取消恢复。第二项使用真实连接器和独立 Mosquitto 验证命令、ACK 及独立读回。测试使用临时数据库并在退出时清理。

SQLite 的事务与耐久设置依据公开资料：

- [SQLite Transaction](https://www.sqlite.org/lang_transaction.html) 说明单写事务与 BEGIN IMMEDIATE。
- [SQLite synchronous](https://www.sqlite.org/pragma.html#pragma_synchronous) 说明 WAL 模式 FULL 设置的耐久语义。
