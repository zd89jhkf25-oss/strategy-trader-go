# strategy-trader-go

**订阅策略 → 填 3 项配置 → 自动跟单 OKX / 币安 / Gate。**

[English](README.md) | 中文

开源的策略跟随交易客户端：订阅策略服务后，本程序自动拉取策略信号，在你的交易所账户上以严格纪律执行 —— **reduceOnly 减仓、幂等下单、30 分钟线策略强制 1 倍杠杆**；日频 A / B（ETF 型）的下单量由你配置的名义预算或固定数量决定，交易所侧杠杆设置按签名策略参数（5 倍）配置，实际杠杆 = 持仓名义 ÷ 账户权益，**杠杆永远不会自动放大你的仓位**。你的交易所密钥**只保存在你自己的电脑上**，除了你配置的策略服务与交易所，程序不连接任何服务器。

[![ci](https://github.com/zd89jhkf25-oss/strategy-trader-go/actions/workflows/ci.yml/badge.svg)](https://github.com/zd89jhkf25-oss/strategy-trader-go/actions/workflows/ci.yml)

![运行面板](docs/screenshots/run-panel.png)

---

## 三步上手

1. **源码构建并运行**：`go install github.com/zd89jhkf25-oss/strategy-trader-go@latest && strategy-trader`（或克隆仓库后 `go run .`）——浏览器会自动打开本地操作页面；
2. **填 3 项配置**：策略服务地址 `https://api.btcaxiom.dpdns.org/`、你的策略 token（服务开放后在官网账号页生成）、你的交易所 API 密钥（建议只开交易权限的专用子账户）；

   ![设置向导](docs/screenshots/setup.png)

3. **先试运行，再模拟盘，最后实盘**：默认开启 `dry_run` 试运行（只记录不下单）。点"验证连接"确认全绿后先观察几个信号周期；随后建议先在交易所的**模拟盘 / 测试网**上跑一段时间——如币安合约测试网，在 `config.yaml` 中设 `exchange.base_url: "https://demo-fapi.binance.com"`——确认下单、减仓、对账都正常、自己看着合适了，再切实盘。

> 策略服务地址：**https://api.btcaxiom.dpdns.org/** —— 服务端将于 **2027 年 2 月 1 日** 正式提供服务（此前暂不开放订阅）。

## 多策略同开

一个程序同时跟随多个策略：每个策略是一个独立的**策略实例**（profile），各自持有自己的 token 与交易所密钥，状态与持仓完全隔离。

- **界面操作**：点顶部"新增策略实例"，为每个订阅的策略填一份配置；顶部的实例切换器随时切换查看与控制；
- **安全提醒**：强烈建议每个策略使用**专用交易所子账户**——多个实例共用同一个 API Key 会互相干扰持仓对账（界面会检测并告警）；
- **配置文件**：`config.yaml` 中每个策略一个 `profiles` 块，详见 `config.example.yaml`；
- **命令行**：所有子命令支持 `-profile <名称>` 指定实例，如 `strategy-trader test -profile btc`。

## 策略回测表现

以下为策略历史回测——每个策略统一以 **1000 USDT** 初始资金起步（USDT 永续合约口径，**已计入 0.05%/边手续费、历史资金费率与 0.02%/边滑点**）：

| 策略 | 回测期间 | 总收益 | 年化收益 | 最大回撤 | Sharpe | 交易数 |
|---|---|---:|---:|---:|---:|---:|
| 多币组合（16 币轮动） | 2023-12 → 2026-12 | **+739.8%** | 103.3% | **-25.3%** | 1.50 | 4891 |
| SOL 单币 | 2020-09 → 2026-12 | **+22425.9%** | 137.8% | -62.6% | 1.33 | 597 |
| BTC 日频 B | 2024-11 → 2026-12 | +441.2% | 121.5% | -30.0% | 1.28 | 219 |
| ETH 单币 | 2019-11 → 2026-12 | +1162.2% | 43.2% | -62.6% | 0.77 | 1337 |
| BTC 日频 A | 2024-01 → 2026-12 | +61.9% | 17.9% | **-12.6%** | 0.96 | 57 |
| BTC 单币 | 2019-09 → 2026-12 | +117.8% | 11.3% | -63.2% | 0.39 | 535 |

> ⚠️ **风险声明**：以上为历史回测数据，不代表未来收益。加密货币波动剧烈，可能损失全部本金。请使用可承受损失的资金，并理解策略逻辑后再跟随。

> **杠杆口径**：表中数字按 **1 倍杠杆**复利回放，即"配置的名义预算 ≈ 账户权益"时的实盘表现。实际杠杆 = 持仓名义 ÷ 账户权益：把名义预算配得越大，波动与回撤等比放大——下单量永远等于配置值 × 目标权重，杠杆设置不会额外放大仓位。

![六个策略的收益曲线与回撤曲线 — 初始资金 1000 USDT](docs/charts/overview.png)

*收益曲线（对数坐标，起点=100）与回撤曲线（日度）——六策略合计，初始资金各 1000 USDT，期末资金见每格标注。*

<details>
<summary>单策略大图</summary>

**多币组合**
![多币组合收益曲线与回撤](docs/charts/axiom_t1.png)

**SOL 单币**
![SOL 单币收益曲线与回撤](docs/charts/axiom_sol.png)

**BTC 日频 B**
![BTC 日频 B 收益曲线与回撤](docs/charts/btc_etf_simple.png)

**ETH 单币**
![ETH 单币收益曲线与回撤](docs/charts/axiom_eth.png)

**BTC 日频 A**
![BTC 日频 A 收益曲线与回撤](docs/charts/btc_etf.png)

**BTC 单币**
![BTC 单币收益曲线与回撤](docs/charts/axiom_btc.png)

</details>

## 支持范围

| | OKX | 币安 Binance | Gate |
|---|:-:|:-:|:-:|
| BTC / ETH / SOL / 多币组合（30 分钟线） | ✅ | ✅ | ✅ |
| BTC 日频 A / B（日线） | ✅ | ✅ | ✅ |

> **交易所实测状态**：真实下单的端到端测试（开仓、调仓、reduceOnly 全平、重启对账）目前仅在**币安 U 本位合约测试网**（`https://demo-fapi.binance.com`）上完成过。Gate 与 OKX 适配器已有单元测试（对照官方 API 行为的 mock）覆盖，但**尚未**在真实测试网上实测——如需使用，请先在对应模拟盘/测试网上以小资金验证。

仓位模式：

- **权益×权重**（默认，推荐）：目标名义 = 账户权益 × 策略权重，策略总敞口不超过 1 倍；
- **固定名义**：配置的金额是该策略的满仓名义预算，每个币按 `金额 × 该币目标权重` 开仓（总敞口不会超过配置金额），适合小资金试水；
- **固定数量**（日频策略 `fixed_qty_base`）：按策略下发的仓位公式，每单位权重对应固定基础数量。

执行纪律（内置，无需配置）：

- 目标方向变化 → 先 `reduceOnly` 平掉旧仓，再开新仓；**减仓永远是 reduceOnly**；
- 同方向权重漂移超过 10% 才调仓，降低手续费损耗；
- 幂等下单：断网、超时、重启后自动对账，**绝不重复开仓**；
- 信号超过 2 个周期未更新 → 停止开新仓并告警（STALE 保护）；
- 订阅到期 → 立即停止开新仓，24 小时宽限期后默认 `reduceOnly` 全平（可改为保留）；
- 硬性风控：交易所杠杆设置按签名策略参数下发（30 分钟线策略 1 倍、日频 ETF 策略 5 倍，协议拒绝超过 20 倍），**下单量始终 = 你配置的名义预算/固定数量 × 目标权重**，杠杆设置不会自动放大仓位；可选总名义上限、交易所最小下单量校验、连续失败 5 次自动停机；
- 单实例锁：同一 profile 不会被两个进程同时驱动（崩溃残留的锁 10 分钟后自动失效）。

## 快速开始（两种方式）

### 方式一：go install

```bash
go install github.com/zd89jhkf25-oss/strategy-trader-go@latest
strategy-trader
```

### 方式二：源码运行

```bash
git clone https://github.com/zd89jhkf25-oss/strategy-trader-go
cd strategy-trader-go
go run .
```

### 命令行模式（可选）

喜欢终端或跑在服务器上的用户：

```bash
strategy-trader init                          # 生成 config.yaml 模板（多 profile 结构）
# 编辑 config.yaml 中的 ⚠️ 字段，或直接在 UI 里新增策略实例
strategy-trader test -profile btc             # 连通性自检（token + 交易所密钥）
strategy-trader run -profile btc              # 常驻跟随（写 strategy-trader.log）
strategy-trader run -profile btc &            # 或 systemd / launchd 托管
strategy-trader status -profile btc           # 当前信号 / 持仓 / 状态
strategy-trader flatten -profile btc --yes    # 紧急全平（reduceOnly）
strategy-trader -headless                     # 只起本地 UI 服务，不自动开浏览器
```

## 安全说明

- **密钥不出本机**：交易所 API 密钥与策略 token 保存在本机 `config.yaml`（0600 权限），仅发往你配置的交易所与策略服务；
- **本地界面**：操作页面只监听 `127.0.0.1`，带一次性本地令牌，外部无法访问；
- **建议的密钥权限**：交易所 API Key 只开启交易权限、**禁用提现**、绑定专用子账户/IP；
- **开源可审计**：全部执行逻辑可读、可验证，欢迎 review；
- 本程序不托管资金、不代管密钥、不收集任何遥测。

## 常见问题

**token 从哪里来？**
在官网订阅策略后，账号页点击"生成 token"，粘贴到本程序配置里。一个 token 绑定一个策略；订阅多个策略就生成多个 token，每个策略实例填各自的 token。

**上线前怎么验证最稳？**
先 `dry_run` 试运行看几个信号周期；再上交易所模拟盘/测试网（如币安合约测试网，`exchange.base_url` 指向 demo）验证真实下单、reduceOnly 平仓与对账；都正常、自己觉得合适了再切实盘。

**断网 / 重启 / 程序崩溃会怎样？**
下单使用确定性幂等 ID：恢复后先查询再执行，与交易所实际持仓对账，不会重复开仓；漏掉的信号会在下一个周期补齐。

**订阅到期后呢？**
立即停止开新仓并告警；24 小时宽限期内续费则无缝恢复；宽限期结束默认 `reduceOnly` 全平（可在配置中改为 `hold` 保留仓位自行处理）。

**手续费怎么算？**
策略回测已计入 0.05%/边手续费、历史资金费率与 0.02%/边滑点；实际成本以你的交易所费率为准（有 VIP 费率或返佣则更低）。

**能同时跑多个策略吗？**
可以——在界面里点"新增策略实例"，每个策略一个 profile（各自的 token 与密钥），状态与持仓完全隔离；命令行用 `-profile <名称>` 选择实例。建议每个策略绑定独立的交易所子账户。

**支持现货吗？**
当前版本面向 USDT 本位永续合约。

## 故障排查

| 现象 | 处理 |
|---|---|
| 验证连接 `api_token` 失败 | 检查服务地址拼写与 token 是否粘贴完整；token 过期需在官网重新生成 |
| `strategy not bound` / 403 | token 与配置里的策略 ID 不一致，核对订阅的策略 |
| 验证连接 `exchange` 失败 | 密钥错误 / 未开交易权限 / IP 白名单未包含本机 |
| 状态显示 STALE | 策略信号超过 2 个周期未更新，检查网络；程序会自动恢复 |
| 状态显示 EXPIRED_GRACE | 订阅已到期，24 小时内续费 |
| 打不开操作页面 | 程序退出或浏览器未唤起，重新运行；服务器场景用 `-headless` 自取 URL |
| 下单被拒 "below minimum" | 权益太小不满足交易所最小下单量，换 fixed_notional 模式或入金 |

## 开发

```bash
go build ./... && go test ./...
```

纯标准库 + `shopspring/decimal` + `yaml.v3`，无 CGO、无前端构建链（页面为内嵌单文件 HTML）。目录：`internal/engine`（执行引擎）、`internal/exchange`（三所适配器）、`internal/api`（策略服务客户端）、`internal/gui`+`internal/webui`（本地界面）、`internal/state`（本地状态）。

## 免责声明

本软件按**"现状"（AS IS）**提供，不附带任何明示或默示的担保。**客户端代码可能存在缺陷（bug），请自行排查、测试并完善后再使用**；因程序缺陷或跟随任何策略产生的资金损失，作者概不负责。

## License

MIT
