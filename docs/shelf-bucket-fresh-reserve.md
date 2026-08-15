# 货架分桶 + 新鲜预定制

> 与 migrations `022`/`023`、客户门户实现对齐。

## 状态机

```text
create(+full hold)
  → waiting_inventory   (outstanding = qty)
  → partial             (0 < delivered < qty；可下载已交付)
  → completed           (delivered = qty)
  → cancelled           (取消剩余；已交付保留)
```

## 手动双模式

- **选档**：请求带 `expiry_bucket_start`；档内可售必须 ≥ qty；同事务锁货并立即 `completed` 可下载；不自动 Hub push。
- **新鲜预定**：不带档；`waiting_inventory`/`partial`；FIFO；有多少发多少。

## 履约优先级（同商品）

1. `source=auto_replenish`（`priority_class=1`）
2. 手动选档 / 手动预定（`priority_class=2`）

取货排序：`expires_at DESC, id`；选档额外桶过滤；补池额外新鲜窗口 A。

## 货架

- `GET /api/customer/inventory/shelves?product=`：各档 `bucket_start` / `available`（未售） / `sold`（已售） / remaining 范围
- 可售档：`expires_at >= now+10m` 且 sellable；售罄档若近 1 小时内有 `reserved`/`delivered` 仍返回（`available=0`）
- 提货页 5s 拉一次数量（进行中不叠请求）；倒计时本地 1s 走；芯片文案一对一映射 `未售←available`、`已售←sold`

## 鉴权

- `POST /api/customer/auth/send-verify-code`
- `POST /api/customer/register`：`email` + `username` + `verify_code` + 密码
- `POST /api/customer/login`：`login`/`account`/`email` + 密码（无验证码）

## SMTP

复用独角兽 Resend 通道，见 `docs/environment-and-configuration.md` 的 `CODEXFLOW_SMTP_*`。

## 竞态矩阵

计划 §8 的 R-SLOT / R-RES / R-PRI / R-SH / R-WAL / R-AUTH / R-PIN：

- 静态断言：`customer_shelf_matrix_test.go`、`customer_shelf_commerce_test.go`、`customer_smtp_otp_test.go`
- 选档同事务：`CreatePickupOrderEx` → `takePickupOrderTx`（不再 probe+commit+take）
- 多波下载：合并全部 `customer_pickup_takes` artifact；`cancelled` 且已交付仍可下载
- 多波推送状态：按 `commerce_order_id` 统计全部 batch
- OTP：HMAC pepper（SMTP 启用时 fail-closed）、发码事务失效旧码、IP 限流 3/min；`CODEXFLOW_TRUST_PROXY` 才信 `X-Real-IP`
- 货架：SQL 桶返回真正 timestamptz，再 `expiryBucketStart` 归一化（防 +8h 漂移）
- 过期取消：`takePickupOrderTx` 不内嵌 Commit，由调用方提交

全量并发 PG 集成（R-SLOT-01/02 等）需 `CODEXFLOW_TEST_DATABASE_URL` staging。

## 上线

1. 备份 PG  
2. `CODEXFLOW_APPLY_MIGRATIONS=1`（022 quarantine + 023 arrival mail）  
3. dry-run `scripts/shelf_bucket_cutover_wipe.sql`  
4. 配置 SMTP  
5. 冒烟：注册 / 选档 / 预定 / 补池
