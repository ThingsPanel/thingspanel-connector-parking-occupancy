# 第三方来源与许可记录

|来源|核对版本|许可与处理|
|---|---|---|
|APDS `parkingdata/spec`|`e10dcfc4cf5e45aaa2f46641a235333fb5585b1b`，OpenAPI 4.1|仓库 `LICENSE` 为 MIT。仅核对公开 API 能力和数据语义，没有复制其代码、规范文件或样例。README 记载该规范在 2022-06-15 从 GPLv3 追溯改为 MIT。链接见下方。|
|ThingsPanel Go Connector SDK|`github.com/thingspanel/device-connector-sdk-go v1.1.0`|按 Kit service-go 模板使用；连接器目录保留 SDK 原有依赖，不修改 SDK。上游仓库链接见下方。|
|Eclipse Paho MQTT Go|`github.com/eclipse/paho.mqtt.golang v1.5.0`|只作为 Go 模块依赖，不复制源码。上游仓库链接见下方。|

- APDS 仓库和许可说明 <https://github.com/parkingdata/spec/tree/e10dcfc4cf5e45aaa2f46641a235333fb5585b1b>
- APDS OpenAPI 文件 <https://github.com/parkingdata/spec/blob/e10dcfc4cf5e45aaa2f46641a235333fb5585b1b/apds-api-4.1.yaml>
- Connector SDK <https://github.com/ThingsPanel/device-connector-sdk-go/tree/v1.1.0>
- Eclipse Paho MQTT Go <https://github.com/eclipse-paho/paho.mqtt.golang/tree/v1.5.0>

本目录新增适配代码按独立 MIT 许可发布。它没有把 APDS 的 MIT 授权当作厂商停车 API 授权，也没有为任何厂商接口添加未核实字段。

控制契约参考公开资料重新核对 <https://github.com/parkingdata/spec> 的 APDS 4.1 README，其中说明业务计算逻辑由实现方定义。本模块独立定义 parking-management-v1，未复制 APDS 文档、样例或代码，未声明 APDS 预约接口兼容。控制桥按照 Kit DALI 与本地 homematic 的设备专属主题和 ACK 行为独立编写，保留本模块 MIT 许可。
