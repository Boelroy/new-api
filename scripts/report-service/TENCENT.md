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

## 长河理想用量（每日，tencent_viewer）

`GET /api/tencent/usage?month=YYYY-MM`（默认当月，`tencent_usage.go`）：所选月份每个北京时间自然日（当月到今天，历史月份到月末）的原始费用（折扣前，RMB；按系统汇率 `supplier_fx_rate` 另给 USD），按 来源平台（账号 1 / 账号 2 / CCMax）× 模型厂商 × 模型 统计，附按平台、按厂商的每日与月合计、每日总计、今日和整月总计。取数与月对账同口径（同一门户账单和 CC Max 日账单），所以同月加总等于月对账 G 列合计。数据源没有请求数 / token，只有费用。

- 缓存：`rs_tencent_usage_cache`。leader 每分钟检查：当月超过 1 小时未算就重算；上月在次月 6 日结算前每小时重算，之后算过一次就不再动；从没算过的月份在第一次打开时后台计算。超管可 `POST /api/tencent/usage/refresh?month=` 手动重算。
- 权限：超管，以及新角色 `tencent_viewer`（role 12，V2 显示名「长河理想用量查看」，level 11）。该角色在 `authMiddleware` 里被限制为只能调用 `GET /api/tencent/usage`、`GET /api/auth/me`、`GET /api/v2/me`，其余 `/api` 一律 403。该角色看到的页面（v3 `/tencent-usage`）叫「长河理想用量」，页面、导航、浏览器标题和 CSV 文件名都不出现「腾讯」。

## 成本、折扣与利润数据（`tencent_profit.go`）

- 号成本：`rs_tencent_account_cost`（platform + account_id，`unit_price_cny` = 每 1 USD 原价用量对应的人民币成本，口径同 `remote_channel_meta.unit_price_cny`）。成本 USD = 原价 USD × unit_price_cny ÷ 系统汇率（`supplier_fx_rate`）。号 = 账号 1 / 账号 2 的门户账号 id、CCMax 的 remote_account_id。
- 渠道折扣：`rs_tencent_channel_discount`（vendor + effective_date），USD→USD 乘数，收入 USD = 原价 USD × 当天生效的折扣；某天没有设置时沿用最近一个 ≤ 当天的值，第一条之前的日子算缺折扣。渠道 = 用量日报 / 月对账的厂商（C 列）。
- 缺成本的号、缺折扣的日子按 0 计入，并在接口与页面上单独列出。
- 磨损：下游回款要承担账期、换汇、开票的磨损。毛收入 = 原价 USD × 折扣，磨损 = 毛收入 × 磨损率，实际收入（`revenue_usd`）= 毛收入 − 磨损；利润、利润率都按实际收入算。磨损率存 `report_config.tencent_profit_loss_rate`（小数，默认 0.105），超管在「成本与折扣」页修改，下一次请求即生效（`GET/PUT /api/tencent/profit/settings`）。各层金额都带 `gross_revenue_usd`、`loss_usd`，报告顶层有 `loss_rate`。只影响内部利润口径，月对账单金额不变。
- 用量缓存 `rs_tencent_usage_cache` 现按号存每日原价（`version` = 2）；旧版缓存会被当作未计算并自动重算。月对账结果不受影响。
- 接口（超管 / X-API-Key）：`GET /api/tencent/profit?from=YYYY-MM-DD&to=YYYY-MM-DD`（默认本月 1 日到今天，最多 93 天）返回每日、按来源 / 渠道 / 号的 used / cost / revenue / profit USD 与利润率，以及 `missing_cost`、`missing_discount`、`warnings`（某月还在计算时 `computing` = true）；`GET /api/tencent/costs?month=`、`PUT /api/tencent/costs`（批量，`unit_price_cny: null` 清除）、`PUT /api/tencent/discounts`、`DELETE /api/tencent/discounts?vendor=&effective_date=`。
- 页面：v3 `/tencent-costs`「腾讯一站 · 成本与折扣」。

## 利润报表接入（prod，`tencent_remote_profit.go`）

- prod 的利润报表（`/api/profit/daily`，v1 前端 Profit 页）通过 HTTP 调 dev 的 `GET /api/tencent/profit?from=&to=`，带 `X-API-Key`；超过 90 天的区间分段请求，整体 20 秒超时。
- 配置：超管在 Settings → General 的「利润报表 · 腾讯一站」卡片填 dev 地址和 dev 的 REPORT_API_KEY（`report_config`：`tencent_remote_base_url`、`tencent_remote_api_key_enc`，key 加密保存，接口只返回是否已设置）。接口 `GET/PUT /api/profit/tencent-remote`（仅利润报表启用时挂载）。
- 汇总：「腾讯一站 毛利」分区按渠道 / 号列出 used / cost / revenue / profit / 毛利率（毛利率 = 毛利 ÷ 用量，与报表其他部分一致），每日数字并入每日明细与顶部合计，by_tag 多一个 `腾讯一站`（source `tencent`）。成本直接用 dev 返回的成本 USD，prod 不再换汇。日期按 dev 的北京日，直接按日期字符串并入。
- 磨损：收入取 dev 返回的实际收入，并透传毛收入、磨损和 dev 的磨损率；dev 是没有这些字段的旧版本时按毛收入 = 收入、磨损 = 0 处理。
- 降级：未配置时不出分区；dev 报错、key 错或超时时分区只显示错误，不计入合计，其余报表照常。
