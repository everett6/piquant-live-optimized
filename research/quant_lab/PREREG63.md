# PREREG63: does Kronos-small forecast next-day volatility better than simple rules? (pre-registered)

Written and pushed 2026-11-29 before any test code exists or runs. Asked for by the owner ("would adding kronos
or similar models..."; first "skip it", then "test it"). Volatility only: no direction forecast is read or judged.

## Model (fixed)
NeoQuasar/Kronos-small (24.7M parameters) and Kronos-Tokenizer-base, weights already in the local Hugging Face
cache (snapshots 901c26c1, 0e011738; weights uploaded 2025-06-30). Official inference code
shiyu-coder/Kronos@fde8f60a, MIT, unmodified, kept outside the repo. Zero-shot, no fine-tuning, eval mode.
Input: the last 488 one-hour candles (OHLC, volume, amount as the official predictor builds it). Output: 24
hourly candles. T = 1.0, top_k = 0, top_p = 0.9 (official defaults), 30 separately kept sample paths per
forecast, seed 63. Raw forecast F_K = sqrt(mean over paths of the sum of 24 squared hourly log close returns,
the first from the last actual close).

## Data
Coinbase BTC-USD and ETH-USD 1-minute candles. Forecast at each 00:00 UTC, using only completed bars. Target
RV = sqrt(sum of squared 5-minute log returns) over the next UTC day. A day is used only if it has >= 95% of
its 5-minute bars, and the 488 input hours have no gap above 3 hours (hours without trades are forward-filled).
- Calibration: 2024-07-01 .. 2025-06-30 (may overlap Kronos's training data; used for fitting only).
- Test: 2025-07-01 .. last complete day in the file. After the weights were uploaded. The price history has been
  seen by other tests here, but never by this model or for this question.

## Forecasters, all refitted each day on an expanding window (from 2024-07-01, only past targets)
OLS of log RV on a constant plus the listed regressors; variance forecast = exp(2 fit + 2 s^2), s^2 the residual
variance:
- RV20: log of the 20-day standard deviation of daily log returns (what Q51 uses for sizing).
- HAR: log RV of the last day, mean of last 7 daily RVs, mean of last 30 daily RVs.
- K: log F_K.
- HARK: HAR plus log F_K.

Loss: QLIKE = y - log y - 1 with y = RV^2 / forecast variance. Differences are averaged over the two coins per
day; Diebold-Mariano t with Newey-West, 5 lags.

## Pass rules
- **K (Kronos alone):** pooled QLIKE at least 2% below both RV20 and HAR, with DM t <= -2 against each, and
  lower than both on each coin separately.
- **HARK (does it add information):** pooled QLIKE at least 2% below HAR and RV20, DM t <= -2 against each, and lower
  than both on each coin.
Trials charged: 2. Counter 844 -> 846. A forecasting test: no returns, no `register()`.

## Reported, not judged
Raw bias (mean F_K / RV), Spearman correlation of each forecast with RV, the same losses for the last 6 months, and
run time.

## Predictions
K beats RV20 (HAR will too) but not HAR: FAIL. HARK about equal to HAR, gain under 2%: FAIL. About 1 in 5 for HARK.

## Decision
A pass only earns a separate pre-registered test of Q51 sizing with the new forecast, and reports the size of
the gain. Fail: no other Kronos size, horizon, context, temperature, sample count or fine-tune, and no other
foundation model for volatility. Result from `run_round63.py` to `results/round63.json`, appended here.

## Result (2026-11-29, `results/round63.json`; raw forecasts in `results/round63_kronos.csv`): **both FAIL**

473 test days, 2025-07-01 .. 2026-11-28, 3,571 s. The first start was cut off by a session restart with an empty log
and no files; the same committed code was then started again, so this is the only result seen. 838 days per coin
were forecast; days with incomplete 5-minute data or input gaps were skipped as registered.

| Mean QLIKE (lower is better) | Pooled | BTC | ETH | Last 6 months |
|---|---|---|---|---|
| RV20 (Q51's measure) | 0.3222 | 0.3311 | 0.3133 | 0.3597 |
| HAR | **0.2440** | 0.2470 | 0.2410 | 0.2685 |
| K (Kronos) | 0.3338 | 0.3596 | 0.3080 | 0.3639 |
| HARK (HAR + Kronos) | 0.2454 | 0.2471 | 0.2437 | 0.2714 |

- **K:** 3.6% worse than RV20 (DM t +0.9, not significant) and 37% worse than HAR (t +5.6). It beat RV20 on ETH only.
  All six checks fail.
- **HARK:** 24% better than RV20 (t -4.0), but 0.6% worse than HAR alone (t +1.2): Kronos adds nothing to HAR.
  All three HAR checks fail.
- Spearman with RV, BTC / ETH: RV20 0.48 / 0.43, HAR 0.64 / 0.62, K 0.37 / 0.46, HARK 0.64 / 0.62. Kronos's raw level is
  12% (BTC) and 4% (ETH) low.

Predictions: both FAIL (right); K beats RV20 (wrong). Closed as registered: no other Kronos size or setting, no
fine-tune, no other foundation model for volatility. Unjudged observation: HAR's QLIKE is 24% below RV20's. Whether
that helps Q51's coin weights is a separate question that needs its own pre-registration.
