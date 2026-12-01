"""Run PREREG64 once: Q51 coin weights from HAR next-day volatility vs the published 20-day measure."""
from __future__ import annotations

import json
import os

import numpy as np
import pandas as pd

import lab
import strategies5 as S5
import strategies19 as S19
import strategies35 as S35
import strategies40 as S40
import strategies63 as S63
import strategies64 as S64
from run_round7 import cut
from run_round19 import END, START, load_funding
from run_round33 import DTB3, W0, W1
from run_round36 import extended_metrics
from run_round51 import _load_daily_csv, simulate_multi_asset_volparity_spot as simulate

HERE = os.path.dirname(os.path.abspath(__file__))
N_TRIALS = 847
COINS = ("BTC", "ETH", "SOL")
SOL5 = os.path.expanduser("~/piquant-collect/train/SOL-USD_5m.parquet")


def ref_inverse(d: dict, dual: dict, idx: pd.DatetimeIndex) -> dict[str, pd.Series]:
    """The published rule's raw 1/vol (same expression as the PREREG51 simulator)."""
    out = {}
    for c in COINS:
        px = d[c]["c"].reindex(idx)
        vol = px.pct_change().rolling(20, min_periods=10).std()
        ok = px.notna() & vol.notna() & (vol > 1e-6) & dual[c].reindex(idx).notna()
        out[c] = pd.Series(np.where(ok, 1.0 / np.maximum(vol.fillna(1.0), 1e-4), 0.0), index=idx)
    return out


def main() -> None:
    full = {c: _load_daily_csv(f"~/piquant-collect/daily_csv/{c}-USD_1D.csv") for c in ("BTC", "ETH")}
    full["SOL"] = _load_daily_csv("~/piquant-data/alts/SOL.csv")
    d = {c: full[c][(full[c].index >= START) & (full[c].index < END)] for c in COINS}
    idx = d["BTC"].index
    dual = {}
    for c in COINS:
        p = S35.coherence_positions(full[c], lev=1.0), S40.r3_fastexit_qd_positions(full[c], lev=1.0)
        dual[c] = (0.5 * (pd.Series(p[0], index=full[c].index) + pd.Series(p[1], index=full[c].index))
                   ).reindex(d[c].index)
    raw = pd.read_csv(DTB3, parse_dates=["date"])
    rate = pd.Series(raw["rate"].to_numpy(float), index=raw["date"].dt.tz_localize("UTC")).dropna()
    reg = S5.regime_months(S5.complete_months(cut(d["BTC"]["c"].pct_change().fillna(0), W0, W1)))
    carry = S19.portfolio([S19.coin_returns(d[c], load_funding(f"{c}USDT"), "C1", S19.BASE) for c in ("BTC", "ETH")]
                          ).reindex(idx).fillna(0.0)

    bars = {c: lab.load_candles(product=f"{c}-USD", since=None) for c in ("BTC", "ETH")}
    bars["SOL"] = pd.read_parquet(SOL5)
    har = {c: S64.har_vol(S63.daily_rv(bars[c])) for c in COINS}
    ref_inv = ref_inverse(d, dual, idx)
    har_inv, missing = S64.inverse_weights(ref_inv, har)

    def run(inv, one_way):
        r, m, w = simulate(d, dual, carry, rate, taker_bps=one_way - 1.0, slip_bps=1.0, inv_vol_override=inv)
        held = pd.DataFrame({c: w[c] * dual[c].reindex(idx).fillna(0.0) * m for c in COINS})
        x = extended_metrics(r, reg)
        x["deflated_sharpe"] = lab.deflated_sharpe(r, N_TRIALS)
        x["turnover_x_equity_per_year"] = float(0.6 * held.diff().abs().sum(axis=1).mean() * 365)
        return x, r, w

    res, rets, ws = {"REF": {}, "HAR": {}}, {}, {}
    for nm, inv in (("REF", None), ("HAR", har_inv)):
        for bps in (3, 30, 50, 90):
            res[nm][bps], r, w = run(inv, bps)
            if bps == 3:
                rets[nm], ws[nm] = r, w
    ref, h = res["REF"][3], res["HAR"][3]
    assert abs(ref["geo_monthly_pct"] - 2.6408) < 0.01 and abs(ref["max_dd_pct"] + 19.2668) < 0.01, ref
    # ref_inverse must be the simulator's own rule, or eligibility would differ between the arms
    same = run({c: v.to_numpy() for c, v in ref_inv.items()}, 3)[1]
    assert np.allclose(same, rets["REF"], atol=1e-12)

    share = S64.bootstrap_share(rets["HAR"], rets["REF"])
    checks = {"1_sharpe_0.05": h["sharpe"] >= ref["sharpe"] + 0.05,
              "2_geo": h["geo_monthly_pct"] >= ref["geo_monthly_pct"] - 0.02,
              "3_dd": h["max_dd_pct"] >= ref["max_dd_pct"] - 0.5,
              "4_A": h["A_geo_monthly_pct"] >= ref["A_geo_monthly_pct"],
              "5_sharpe_50bps": res["HAR"][50]["sharpe"] > res["REF"][50]["sharpe"],
              "6_dsr": h["deflated_sharpe"] >= 0.80, "7_bootstrap": share >= 0.90}
    checks = {k: bool(v) for k, v in checks.items()}
    checks["PASS"] = all(checks.values())
    split = pd.Timestamp("2021-07-01", tz="UTC")

    def sharpe(r):
        return float(r.mean() / r.std() * np.sqrt(365))

    out = {"prereg": "PREREG64", "n_trials": N_TRIALS, "window": [W0, W1], "checks": checks,
           "bootstrap_share": share, "results_by_one_way_bps": res,
           "fallback_share_of_days": float(missing.mean()),
           "fallback_last_day": str(missing[missing].index[-1].date()) if missing.any() else None,
           "mean_abs_weight_diff": float((ws["HAR"] - ws["REF"]).abs().mean().mean()),
           "return_correlation": float(rets["HAR"].corr(rets["REF"])),
           "calendar_years_pct": {n: {str(y): float(((1 + g).prod() - 1) * 100)
                                      for y, g in r.groupby(r.index.year)} for n, r in rets.items()},
           "sharpe_to_2021_06": {n: sharpe(r[r.index < split]) for n, r in rets.items()},
           "sharpe_from_2021_07": {n: sharpe(r[r.index >= split]) for n, r in rets.items()}}
    with open(os.path.join(HERE, "results", "round64.json"), "w", encoding="utf-8") as fh:
        json.dump(out, fh, indent=2)
    for n in res:
        for b, x in res[n].items():
            print(n, b, [round(x[k], 3) for k in ("geo_monthly_pct", "max_dd_pct", "sharpe", "A_geo_monthly_pct",
                                                   "deflated_sharpe", "turnover_x_equity_per_year")])
    print(json.dumps({k: v for k, v in out.items() if k != "results_by_one_way_bps"}, indent=1))


if __name__ == "__main__":
    main()
