# strategy-trader-go

**Subscribe to a strategy → fill 3 settings → automated execution on OKX / Binance / Gate.**

English | [中文](README.zh.md)

An open-source strategy-following trading client: after you subscribe to a strategy on the strategy data service, this program pulls the strategy signals automatically and executes them on your exchange account with a strict discipline — **reduce-only exits, idempotent order IDs, and a hard 1x leverage cap for the 30-minute strategies**. For BTC Daily A / B (ETF-type) the order size comes from your configured notional budget or fixed quantity; the exchange-side leverage setting follows the signed strategy policy (5x), and your effective leverage is simply position notional ÷ account equity — **leverage never scales your positions automatically**. Your exchange API keys **stay on your own machine**; besides the strategy service and the exchange you configure, the program connects to no other server.

[![ci](https://github.com/zd89jhkf25-oss/strategy-trader-go/actions/workflows/ci.yml/badge.svg)](https://github.com/zd89jhkf25-oss/strategy-trader-go/actions/workflows/ci.yml)

![Run panel](docs/screenshots/run-panel.png)

---

## Three-step quick start

1. **Build and run**: `go install github.com/zd89jhkf25-oss/strategy-trader-go@latest && strategy-trader` — or clone the repo and `go run .`. The browser opens the local control page automatically.
2. **Fill in 3 things**: the strategy service address `https://api.btcaxiom.dpdns.org/`, your strategy token (generate it on your account page once the service opens), and your exchange API key (recommend a dedicated sub-account with trading permission only).

   ![Setup wizard](docs/screenshots/setup.png)

3. **Dry-run first, then the exchange demo, live last**: `dry_run` is enabled by default (log only, no real orders). Click "Verify connection" until all checks pass and watch a few signal cycles to confirm everything behaves as expected. We recommend running on the exchange's **demo / testnet** next — for Binance Futures Testnet set `exchange.base_url: "https://demo-fapi.binance.com"` in `config.yaml` — and only switch to real money once you are comfortable with how orders are placed and reconciled.

> The strategy service address is **https://api.btcaxiom.dpdns.org/** — the service officially launches on **February 1, 2027**; subscriptions are not available before that date.

## Running multiple strategies

One program can follow multiple strategies at once: every strategy is its own **profile** with its own token and exchange credentials; state and positions are fully isolated.

- **In the UI**: click "Add strategy instance" at the top and fill in one profile per subscribed strategy; switch between instances from the profile selector in the header.
- **Safety note**: give each strategy its own **dedicated exchange sub-account** — profiles sharing one API key will conflict on position reconciliation (the UI detects this and shows a warning).
- **Config file**: one `profiles` block per strategy in `config.yaml` — see `config.example.yaml`.
- **Command line**: every subcommand accepts `-profile <name>`, e.g. `strategy-trader test -profile btc`.

## Backtest performance

Historical backtests of the strategies — each starts with **1,000 USDT** (USDT-margined perpetuals, **including 0.05%/side fees, historical funding rates and 0.02%/side slippage**):

| Strategy | Period | Total return | Annualized | Max drawdown | Sharpe | Trades |
|---|---|---:|---:|---:|---:|---:|
| Multi-coin portfolio (16 coins) | 2023-12 → 2026-12 | **+739.8%** | 103.3% | **-25.3%** | 1.50 | 4891 |
| SOL single-coin | 2020-09 → 2026-12 | **+22425.9%** | 137.8% | -62.6% | 1.33 | 597 |
| BTC Daily B | 2024-11 → 2026-12 | +441.2% | 121.5% | -30.0% | 1.28 | 219 |
| ETH single-coin | 2019-11 → 2026-12 | +1162.2% | 43.2% | -62.6% | 0.77 | 1337 |
| BTC Daily A | 2024-01 → 2026-12 | +61.9% | 17.9% | **-12.6%** | 0.96 | 57 |
| BTC single-coin | 2019-09 → 2026-12 | +117.8% | 11.3% | -63.2% | 0.39 | 535 |

> ⚠️ **Risk disclosure**: the figures above are historical backtest results, not a promise of future returns. Crypto markets are extremely volatile and you may lose your entire capital. Only use funds you can afford to lose, and understand the strategy before following it.

> **Leverage basis**: the table is replayed at **1x leverage** with compounding — i.e. the live behavior when your configured notional budget roughly equals your account equity. Effective leverage = position notional ÷ account equity: a larger configured budget scales volatility and drawdown proportionally. Order size is always the configured budget × target weight; the leverage setting never enlarges positions on its own.

![Strategy equity and drawdown curves — all six strategies, initial capital 1,000 USDT](docs/charts/overview.png)

*Equity curves (log scale, start = 100) and drawdown strips for all six strategies — initial capital 1,000 USDT each, final capital on every panel.*

<details>
<summary>Full-size chart per strategy</summary>

**Multi-coin Portfolio**
![Multi-coin Portfolio equity and drawdown](docs/charts/axiom_t1.png)

**SOL single-coin**
![SOL single-coin equity and drawdown](docs/charts/axiom_sol.png)

**BTC Daily B**
![BTC Daily B equity and drawdown](docs/charts/btc_etf_simple.png)

**ETH single-coin**
![ETH single-coin equity and drawdown](docs/charts/axiom_eth.png)

**BTC Daily A**
![BTC Daily A equity and drawdown](docs/charts/btc_etf.png)

**BTC single-coin**
![BTC single-coin equity and drawdown](docs/charts/axiom_btc.png)

</details>

## Support matrix

| | OKX | Binance | Gate |
|---|:-:|:-:|:-:|
| BTC / ETH / SOL / Multi-coin (30-minute bars) | ✅ | ✅ | ✅ |
| BTC Daily A / B (daily bars) | ✅ | ✅ | ✅ |

> **Exchange testing status**: real-order end-to-end testing (opening, resizing, reduce-only flatten, restart reconciliation) has so far been performed on the **Binance USDⓈ-M Futures Testnet** (`https://demo-fapi.binance.com`) only. The Gate and OKX adapters are covered by unit tests (mocks validated against official API behavior) but have **not** been exercised on a live testnet yet — if you use them, start on the exchange's demo/testnet with a small size.

Position sizing modes:

- **Equity × weight** (default, recommended): target notional = account equity × strategy weight; total exposure capped at 1x;
- **Fixed notional**: the configured USDT amount is the full-allocation budget; each symbol is sized `amount × its target weight` (total exposure never exceeds the configured amount) — good for small accounts;
- **Fixed quantity** (daily strategies, `fixed_qty_base`): base quantity per unit weight, as specified by the strategy's sizing policy.

Execution discipline (built in, nothing to configure):

- Direction change → `reduceOnly` close of the old position first, then open the new one; **every reduction is reduce-only**;
- Same-side resize happens only when the weight drift exceeds 10%, to save on fees;
- Idempotent orders: after a timeout, restart or network blip the client reconciles and **never double-enters**;
- Signal not updated for more than 2 bars → no new entries, warning shown (STALE protection);
- Subscription expiry → no new entries immediately; after a 24-hour grace period positions are flattened with `reduceOnly` orders by default (can be set to `hold`);
- Hard risk limits: the exchange leverage setting follows the signed strategy policy (1x for 30m strategies, 5x for the daily ETF strategies; the protocol rejects anything above 20x), while **order size is always your configured notional budget / fixed quantity × target weight** — the leverage setting never scales positions automatically; optional total-notional cap, exchange minimum-quantity validation, auto-halt after 5 consecutive failures;
- Single-instance lock: the same profile cannot be driven by two processes at once (a stale lock from a crash clears after 10 minutes).

## Getting started (two ways)

### 1. go install

```bash
go install github.com/zd89jhkf25-oss/strategy-trader-go@latest
strategy-trader
```

### 2. From source

```bash
git clone https://github.com/zd89jhkf25-oss/strategy-trader-go
cd strategy-trader-go
go run .
```

### Command line (optional)

For terminal users and servers:

```bash
strategy-trader init                          # write a config.yaml template (multi-profile)
# edit the ⚠️ fields, or add profiles in the UI
strategy-trader test -profile btc             # connectivity self-check (token + exchange keys)
strategy-trader run -profile btc              # follow continuously (logs to strategy-trader.log)
strategy-trader run -profile btc &            # or run under systemd / launchd
strategy-trader status -profile btc           # current signal / positions / status
strategy-trader flatten -profile btc --yes    # emergency flatten (reduce-only)
strategy-trader -headless                     # serve the local UI only, do not open a browser
```

## Security

- **Keys never leave your machine**: exchange API keys and strategy tokens live in the local `config.yaml` (0600) and are sent only to your exchange and the strategy service;
- **Local UI only**: the control page listens on `127.0.0.1` with a per-run local token — unreachable from outside;
- **Recommended key permissions**: trading permission only, **withdrawals disabled**, dedicated sub-account / IP allowlist;
- **Auditable**: everything is open source — read it, verify it;
- The client never holds funds, never stores your keys elsewhere, and collects no telemetry.

## FAQ

**Where do I get the token?**
Subscribe to a strategy on the official site, then click "Generate token" on the account page and paste it into the client. One token is bound to one strategy — subscribe to several strategies and create one token per strategy, each in its own profile.

**How should I roll it out safely?**
Run `dry_run` first and watch a few signal cycles; then run on the exchange demo/testnet (e.g. Binance Futures Testnet via `exchange.base_url`) to verify real order placement, reduce-only closes and reconciliation; only switch to live money when you are comfortable.

**What happens on network outage / restart / crash?**
Orders use deterministic idempotent IDs: on recovery the client queries before sending and reconciles against actual exchange positions, so it never double-enters; a missed signal is caught on the next cycle.

**What happens when the subscription expires?**
New entries stop immediately with a warning; renew within the 24-hour grace period and everything resumes seamlessly; after the grace period positions are flattened with `reduceOnly` orders (set `on_expire: hold` to keep them instead).

**How are fees accounted for?**
Backtests include 0.05%/side fees, historical funding rates and 0.02%/side slippage. Your real cost is your exchange's fee schedule — VIP tiers or rebates make it cheaper.

**Can I run several strategies at once?**
Yes — click "Add strategy instance" in the UI: one profile per strategy (own token and keys), fully isolated state and positions; on the CLI select one with `-profile <name>`. Use a dedicated exchange sub-account per strategy.

**Do you support spot trading?**
The current version targets USDT-margined perpetual futures only.

## Troubleshooting

| Symptom | Fix |
|---|---|
| Verify `api_token` fails | Check the service URL spelling and that the token is complete; expired tokens must be regenerated on the site |
| `strategy not bound` / 403 | The token is bound to a different strategy than the configured one — check your subscription |
| Verify `exchange` fails | Wrong key, trading permission disabled, or your IP is not in the allowlist |
| Status shows STALE | Signal has not been updated for more than 2 bars — check the network; the client recovers automatically |
| Status shows EXPIRED_GRACE | Subscription expired — renew within 24 hours |
| The control page will not open | The app exited or the browser did not launch — run it again; on servers use `-headless` to print the URL |
| Order rejected with "below minimum" | Equity too small for the exchange minimum — use fixed_notional mode or fund the account |

## Development

```bash
go build ./... && go test ./...
```

Stdlib + `shopspring/decimal` + `yaml.v3`; no CGO, no frontend build chain (the page is a single embedded HTML file). Layout: `internal/engine` (execution engine), `internal/exchange` (Binance/Gate/OKX adapters), `internal/api` (strategy-service client), `internal/gui` + `internal/webui` (local UI), `internal/state` (local state).

## Disclaimer

This software is provided **"as is"**, without warranty of any kind. The client code may contain bugs — review, test and harden it yourself before using it with real money. The authors accept no liability for any financial loss arising from software defects or from following any strategy.

## License

MIT
