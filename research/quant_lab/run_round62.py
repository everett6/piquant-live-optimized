"""Run PREREG62 once: bull-detector leverage on Q51 vs REF and matched constant leverage."""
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
import strategies62 as S62
from run_round7 import cut
from run_round19 import END, START, load_funding
from run_round33 import DTB3, W0, W1
from run_round36 import extended_metrics
from run_round51 import _load_daily_csv, simulate_multi_asset_volparity_spot as simulate

HERE = os.path.dirname(os.path.abspath(__file__))
N_TRIALS = 844
COINS = ("BTC", "ETH", "SOL")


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
    fund = {c: load_funding(f"{c}USDT") for c in ("BTC", "ETH")}

    def carry(costs):
        return S19.portfolio([S19.coin_returns(d[c], fund[c], "C1", costs) for c in fund]).reindex(idx).fillna(0.0)

    cb, cs = carry(S19.BASE), carry(S19.STRESS)

    def met(r):
        m = extended_metrics(r, reg)
        m["deflated_sharpe"] = lab.deflated_sharpe(r, N_TRIALS)
        return m

    def run(lev, costs, car, taker=None):
        pos = {c: dual[c] * lev.reindex(d[c].index) for c in COINS}
        return simulate(d, pos, car, rate, taker_bps=costs.taker_bps if taker is None else taker,
                        slip_bps=costs.slip_bps, funding_bps_h=costs.funding_bps_h)

    one = pd.Series(1.0, index=idx)
    r, mult, w = run(one, lab.US_SPOT, cb)
    chk = met(r)
    assert abs(chk["geo_monthly_pct"] - 2.6408) < 0.01 and abs(chk["max_dd_pct"] + 19.2668) < 0.01, chk
    gross = sum(w[c] * dual[c].reindex(idx).fillna(0.0) for c in COINS)
    spot = {}
    for one_way in (3, 30, 50, 90):
        rr, mm, ww = run(one, lab.US_SPOT, cb, taker=one_way - lab.US_SPOT.slip_bps)
        held = pd.DataFrame({c: ww[c] * dual[c].reindex(idx).fillna(0.0) * mm for c in COINS})
        spot[one_way] = met(rr)
        spot[one_way]["turnover_x_equity_per_year"] = float(
            0.6 * held.diff().abs().sum(axis=1).mean() * 365)

    flag = S62.bull_flag(full["BTC"]["c"]).reindex(idx).fillna(False).astype(bool)
    levs = {"REF": one}
    for nm, l in (("15", 1.5), ("20", 2.0)):
        levs[f"BULL{nm}"] = S62.leverage(flag, l)
        levs[f"CONST{nm}"] = one * S62.matched_constant(levs[f"BULL{nm}"], gross)
    arms = {}
    for nm, lev in levs.items():
        rb, mb, _ = run(lev, lab.US_FUTURES, cb)
        arms[nm] = met(rb)
        arms[nm]["stress_geo_monthly_pct"] = met(run(lev, lab.US_FUTURES_STRESS, cs)[0])["geo_monthly_pct"]
        arms[nm]["mean_gross"] = float((lev * gross * mb).mean())
        arms[nm]["constant_k"] = float(lev.mean()) if nm.startswith("CONST") else None

    ref, checks = arms["REF"], {}
    for nm in ("15", "20"):
        a, k = arms[f"BULL{nm}"], arms[f"CONST{nm}"]
        c = {"1_geo_lift_0.30": a["geo_monthly_pct"] >= ref["geo_monthly_pct"] + 0.30,
             "2_dd": a["max_dd_pct"] >= -25.0,
             "3_beats_constant": a["sharpe"] > k["sharpe"] and a["geo_monthly_pct"] > k["geo_monthly_pct"],
             "4_sharpe": a["sharpe"] >= ref["sharpe"] - 0.02,
             "5_A": a["A_geo_monthly_pct"] > 0 and a["A_geo_monthly_pct"] >= ref["A_geo_monthly_pct"],
             "6_stress_dsr": a["stress_geo_monthly_pct"] > 0 and a["deflated_sharpe"] >= 0.80}
        checks[f"BULL{nm}"] = {**c, "PASS": all(c.values())}

    close = d["BTC"]["c"]
    bull_months = {m.strftime("%Y-%m") for m in reg.index[reg == "bull"]}
    in_bull = pd.Series([t.strftime("%Y-%m") in bull_months for t in idx], index=idx)
    f20 = close.shift(-20) / close - 1

    def lo(a, b, fn):
        return getattr(close[(close.index >= pd.Timestamp(a, tz="UTC")) & (close.index <= pd.Timestamp(b, tz="UTC"))], fn)()

    low22 = lo("2022-06-01", "2022-12-31", "idxmin")
    hi21, hi25 = lo("2021-10-01", "2021-12-31", "idxmax"), lo("2025-07-01", "2025-12-31", "idxmax")
    eps = S62.episodes(close, flag)
    det = {"share_days_bull": float(flag.mean()), "n_episodes": len(eps), "episodes": eps,
           "bull_month_days_flagged": float(flag[in_bull].mean()),
           "flagged_days_in_bull_months": float(in_bull[flag].mean()),
           "base_rate_bull_month_days": float(in_bull.mean()),
           "fwd20_flagged_pct": float(f20[flag].mean() * 100), "fwd20_not_pct": float(f20[~flag].mean() * 100),
           "low22": str(low22.date()), "lag_on_days": S62.days_to(flag, low22, True),
           "high21": str(hi21.date()), "lag_off21_days": S62.days_to(flag, hi21, False),
           "high25": str(hi25.date()), "lag_off25_days": S62.days_to(flag, hi25, False)}
    out = {"prereg": "PREREG62", "n_trials": N_TRIALS, "window": [W0, W1], "checks": checks, "arms": arms,
           "detector": det, "spot_q51_by_one_way_cost_bps": spot}
    with open(os.path.join(HERE, "results", "round62.json"), "w", encoding="utf-8") as fh:
        json.dump(out, fh, indent=2, default=lambda x: x.item() if isinstance(x, np.generic) else str(x))
    cols = ("geo_monthly_pct", "max_dd_pct", "sharpe", "A_geo_monthly_pct", "deflated_sharpe")
    for nm, a in arms.items():
        print(nm, [round(a[x], 3) for x in cols], round(a["stress_geo_monthly_pct"], 3), round(a["mean_gross"], 3), a["constant_k"])
    for b, a in spot.items():
        print(b, [round(a[x], 3) for x in cols], round(a["turnover_x_equity_per_year"], 1))
    print(json.dumps(checks, indent=1, default=str), {k: v for k, v in det.items() if k != "episodes"})
    for e in eps:
        print(e)


if __name__ == "__main__":
    main()
