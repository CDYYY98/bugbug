# 06 — 计价

## 公式

```
catalog = customer_products.price_fen
rate    = customer_organizations.rate   // 下单组织
unit    = halfUp(catalog * rate)        // 成交单价快照
hold    = unit * quantity               // 与现网一致：按下单时全价 hold
capture = Σ proratedChargeFen(unit, remaining_seconds, billing_base_seconds)
```

时长折算逻辑保持 `customer_billing.go`；**仅把 basePrice 从目录价换成成交单价**。

## 改造点

| 路径 | 行为 |
|------|------|
| 报价 / shelves API | 展示 `unit` 与估计 capture |
| `CreatePickupOrderEx` | hold 用 `unit`；订单写入 `catalog_unit_price_fen`、`rate_snapshot`、`unit_price_fen` |
| `takePickupOrderTx` | 用订单快照 `unit_price_fen`，**不**重读当前 org.rate |
| Dashboard / products | 客户看到的是自己费率后的价 |

## 改费率与在途单

下单后改 `org.rate` **不影响**已创建订单（R-PRICE-03/04）。

## 与货架档

代理价只替换单价输入；选档 bucket 与新鲜预定矩阵不变。未钉档履约在份额池开启后按组织剩余需求切开，不再保证跨组织 FIFO（R-PRICE-06）。

## 舍入

`catalog * rate` 用与计费一致的 half-up 到 fen；单测钉死 `rate=1.4, catalog=100` → 140。
