# Changelog

## v0.2.0
_发布日期：2027-01-01_

- feat: 实现 `storage.HealthCheckable`：`client.Ping(ctx, nil)` 做真实 ping，客户端为 nil 或 ping 失败即不健康。
- test: `health_test.go` 连真实 mongod 覆盖健康 / Close 后 / 零值三条路径。
- fix: `DeleteWithVersion` 在删除未命中时补一次只按 `_id` 的读探针：记录真的不存在返回 `ErrLockNotFound`（合约硬错误），存在但版本/owner 不匹配仍返回 `ErrVersionMiss`（可重试），不再把"不存在"一律报成版本冲突。
- test: `TestMongoStorage_Mutations` 增加两种未命中场景的断言。

## v0.0.2
_发布日期：2026-10-24_

- build: require published go-events v0.0.5

## v0.0.1
_发布日期：2026-10-12_

- build: 依赖改为已发布版本，移除本地 replace

## v0.1.3
_发布日期：2026-12-30_

- build: 依赖对齐到 go-storage v0.2.0 / go-storage-lock v0.3.8

- refactor: hello 命令改在业务库执行，不再依赖 admin 库权限
- fix: GetTime 优先使用 MongoDB 服务端时间，NTP 仅作兜底
