# 腾讯一站

report-service 里给腾讯结算用的一站式页面（frontend-v3 `/tencent-users`、`/tencent-statement`、`/tencent-push`），后端是 `tencent_*.go`，接口都在 `/api/tencent/*`，只有超级管理员（或 X-API-Key 服务调用）能访问。

## 数据源（2026-12 起）

月对账单汇总三个来源，行的 `platform` / `source` 如下：

| 来源 | platform | source | 取数 | 币种 | 一行是 |
| --- | --- | --- | --- | --- | --- |
| CC Max | `ccmax` | `ccmax` | `rs_ccmax_daily_bill`（+ `_model`），所有 CC Max 账号 | RMB | 一行 ConfluxCC，E 列「全部CCMax账户」，D 列列出模型 |
| 账号 1（账号上号） | `third_party` | `账号 1` | 门户 WEB `bill/query`，`supplierWeb` 登录（`SUPPLIER_ACCOUNT_*`）看到的非 claude 账号 | RMB | 账号 × 模型 |
| 账号 2 | `supplier2` | `账号 2` | 同一门户的 WEB `bill/query`，`supplier2Web` 登录（账号上号 → 账号 2 设置的用户名/密码）看到的非 claude 账号 | RMB | 账号 × 模型 |

- 账号 1 / 账号 2 的 C 列是门户账号的 provider（如 zhipu），按月参数里该厂商的计价方式和折扣出账，两者共用同一套厂商规则；汇总表按厂商合并（同一厂商的账号 1、账号 2 行合在一行）。
- claude provider 的门户账号属于 CC Max，不计入账号 1 / 账号 2。
- 门户只保留近 90 天账单；更早的日期会出 warning。
- 某个门户登录未配置时，该来源不出账，预览返回 warning（如「账号 2：门户 WEB 登录未配置…账号 2 未出账」），接口不报错。
- **New API Proxy 已停用**（2026-12）：不再读 `proxy_channel_ownership` 和上游 New API 日志，`/api/tencent/settings` 不再有 `proxy_profile_id`，推送配置里也不再有 proxy 报表。newapi-proxy 服务本身、它的数据表和 `/api/proxy-report/*` 没动。

## 月参数

`rs_tencent_month_config`（JSON，某月没有就沿用更早月份）：公司名、中行汇率与取价日期、CCMax 除数，以及厂商表（计价 usd / ccmax / rmb、折扣、税率文字、备注、参数区名称）。导出的参数区只列本月账单里出现的厂商的折扣。

## 源数据缓存

预览读 `rs_tencent_source_cache`（每日 04:00 北京时间预计算，可手动重算），再用当前月参数计价。`version` 列记录计算时的来源组合（当前为 2 = CC Max + 账号 1 + 账号 2）；版本不一致的旧缓存（含 proxy 行的）按「从未计算」处理，预览会自动触发重算，不会显示旧的 proxy 行。

## 快照与导出

「生成」把当月实时账单存成草稿（`rs_tencent_statement` / `_line`），草稿可重新生成，确认后冻结，不再跟随来源和参数变化。导出 xlsx 只读快照。停用 proxy 之前确认的月份（如 2026-10）保留原有 proxy 行，导出和推送照旧。

## 建号

`POST /api/tencent/users`：角色只接受 `supplier_01`（账号 1）、`supplier_ccmax`、`ccmax_manager`；`proxy` 及其它角色返回 400。账号 2 没有单独角色：在账号 2 页面把门户账号分配给已有用户（`rs_supplier2_owner`）。用户列表的 `supplier2_accounts` 是分配给该用户的账号 2 账号数，平台筛选为 `third_party` / `supplier2` / `ccmax`。

## 推送

月对账卡片按厂商列出 G / L 合计（CC Max 的 ConfluxCC 一行和 CCMax 除数照旧），附 xlsx 下载链接。`/api/tencent/push-settings` 汇总对账推送、账号上号额度告警、CC Max 报表和运营日花费的配置，写入各自页面使用的同一 `report_config` 键。
