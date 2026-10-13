# NSP Platform Release Notes

> 自 v0.1.1 起，按版本时间顺序整理。重点体现新增特性、Bug 修复与架构调整。

---

## v0.1.1 (2026-03-08) — 初始发布

NSP Platform 首个正式版本，奠定了平台微服务基础设施的核心模块：

- **config**：基于 viper 的统一配置管理 SDK，支持热加载与环境变量覆盖
- **lock**：基于 redsync 的分布式锁，原生支持 Redis Cluster
- **logger**：多分类日志（access/platform/business），通过 WriterAdapter 兼容第三方框架
- **saga**：分布式事务协调器（coordinator / poller / executor）
- **taskqueue**：任务队列 SDK，支持 RocketMQ broker
- **trace**：跨服务 TraceID 透传
- **auth**：基于 AKSK 的服务间鉴权

---

## v0.2.0 (2026-03-14)

- 重构为标准可导入 Go module（模块路径 `yourorg` → `paic`）
- 更新文档与 Quick Start 示例，对齐最新 API

---

## v0.2.1 (2026-03-16)

**新增特性**
- 实现 Trace ID 跨消息队列透传
- taskqueue demo 提供完整 TraceID 透传示例
- Engine 新增 `WorkflowHooks` 与 `GetWorkflowsByResourceID`

**Bug 修复**
- taskqueue hook 错误改为非阻塞，避免工作流卡死

**其他**
- 合并多个 taskqueue demo，新增 broker-only 模式

---

## v0.2.5 (2026-03-18)

**新增特性**
- saga 多实例场景的集成测试套件（13 个用例）

**Bug 修复**
- Coordinator 引入分布式锁，保障多实例并发安全
- 释放未提交事务持有的锁，并生成 fallback InstanceID
- 修复多实例场景下的 nil pointer

---

## v0.2.6 (2026-03-23)

**新增特性**
- taskqueue 新增 **Inspector 抽象层**
- taskqueue-broker-demo 支持 Redis Cluster
- 新增优先级队列示例

**Bug 修复**
- 将 callback consumer 移至 producer 端，修正调用位置
- 清理示例中的硬编码凭据

**重构**
- 拆分 producer / consumer 角色
- 移除 `TaskProducer` 中冗余的 `asynq.Client`

---

## v0.3.0 (2026-03-29) — 🔧 架构调整

**重大架构调整：简化 taskqueue broker 层**
- 移除 workflow 概念，引入 **ReplySpec** 抽象
- 重写 broker 层文档与示例，废弃旧 taskqueue demo

**新增特性**
- 新增 taskqueue-reply-demo：演示生产者-消费者双向通信模式

**Bug 修复**
- 修复非 JSON payload 在 envelope 中丢失的问题
- 修复 producer `WaitGroup` 竞态

**其他**
- 引入 OpenSpec 工作流，规范化变更提案流程

---

## v0.3.1 (2026-04-01)

**新增特性**
- lock 新增 **Redis ACL** 支持

---

## v0.3.2 (2026-04-03)

**Bug 修复**
- 修复 asynq 原始 envelope 检测问题
- lock：`map unlock ErrTaken → ErrLockExpired`，语义对齐
- lock：lease 处理与集群启动探测修复
- saga：coordinator 和 poller 正确性问题修复

---

## v0.3.3 (2026-04-06)

**新增特性**
- logger 新增 **sugar 格式化** 支持

**Bug 修复**
- logger：保持 category 字段在多条日志间稳定

---

## v0.3.4 (2026-04-08) — 🔐 安全特性

**新增特性**
- **saga 子事务 AK/SK 鉴权**：实现细粒度的子事务签名认证
- DB 仅存储 AK，运行时通过 `auth.CredentialStore` 解析 SK

**Bug 修复**
- saga 补偿流程中保留签名错误信息，便于审计

---

## v0.3.5 (2026-04-09)

**新增特性**
- saga 支持**业务注入自定义 HTTP Client**
- saga 实现 **CLI observer**（命令行事务观察器）

**Bug 修复**
- 修复 saga observer 与 HTTP Client 的 review 反馈问题

---

## v0.3.6 (2026-04-11)

**新增特性**
- **统一 saga 与 taskqueue 运行时日志**，接入 logger 模块

**Bug 修复**
- 移除无效的 poll task 部分索引

---

## v0.3.7 (2026-04-16)

**Bug 修复**
- 修复 taskqueue consumer 关闭流程问题

**其他**
- 大幅提升 taskqueue 测试覆盖率

---

## v0.3.8 (2026-04-16)

**新增特性**
- taskqueue consumer 新增 **TaskCheckInterval** 配置项

---

## v0.3.9 (2026-04-17)

**Bug 修复**
- 修复 saga 事务超时后的补偿触发问题

---

## v0.3.10 (2026-05-19)

**新增特性**
- saga 新增 **submit-and-wait** 模式，支持同步等待事务结果

**Bug 修复**
- 修复 submit-and-wait review 中发现的问题

---

## v0.3.12 (2026-05-19)

> 注：跳过 v0.3.11 版本号

**新增特性**
- asynq broker 支持 **task timeout 和 max retry** 配置

**Bug 修复**
- saga HTTP 响应 envelope 校验加固

---

## v0.3.13 (2026-06-10) — 最新版本

**新增特性**
- **Trace ID 支持灵活长度**，不再强制固定长度
- logger 新增 **`ResolveConfig`**：按 mode（dev/prod）一键选择日志预设
- 新增 logger 文件输出示例

---

## 关键演进总结

| 时间 | 里程碑 |
|---|---|
| v0.1.1 | 平台首版，七大基础模块齐备 |
| v0.2.x | 完善 saga 多实例与 taskqueue 工程化（producer/consumer 拆分、Inspector） |
| v0.3.0 | **架构演进**：taskqueue broker 简化，引入 ReplySpec |
| v0.3.4 | 引入 **AK/SK 安全** 体系 |
| v0.3.5 | saga 可观测性与可扩展性（CLI observer、可注入 HTTP Client） |
| v0.3.6 | 全平台日志统一化 |
| v0.3.13 | Trace ID 灵活化 + logger 模式化预设 |
