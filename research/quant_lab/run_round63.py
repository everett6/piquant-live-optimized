"""Run PREREG63 once. Needs KRONOS_SRC (folder holding the official `model` package) and a local HF cache."""
from __future__ import annotations

import glob
import json
import os
import sys
import time

import numpy as np
import pandas as pd

import lab
import strategies63 as S63

HERE = os.path.dirname(os.path.abspath(__file__))
HUB = os.path.expanduser("~/.cache/huggingface/hub/models--NeoQuasar--{}/snapshots/{}*")
CAL0, TEST0 = pd.Timestamp("2024-07-01", tz="UTC"), pd.Timestamp("2025-07-01", tz="UTC")
PATHS, SEED = 30, 63
MODELS = {"RV20": ["rv20"], "HAR": ["d", "w", "m"], "K": ["k"], "HARK": ["d", "w", "m", "k"]}


def predictor():
    sys.path.insert(0, os.environ["KRONOS_SRC"])
    import torch
    from model import Kronos, KronosPredictor, KronosTokenizer
    torch.manual_seed(SEED)
    tok = KronosTokenizer.from_pretrained(glob.glob(HUB.format("Kronos-Tokenizer-base", "0e011738"))[0]).eval()
    mod = Kronos.from_pretrained(glob.glob(HUB.format("Kronos-small", "901c26c1"))[0]).eval()
    return KronosPredictor(mod, tok, device="cuda:0", max_context=512)


def kronos_rv(pred, h: pd.DataFrame) -> float:
    """Raw next-24h volatility; each path is one batch row (sample_count=1) so paths are never averaged."""
    df = h.rename(columns={"o": "open", "h": "high", "l": "low", "c": "close", "v": "volume"}).reset_index(drop=True)
    xs = pd.Series(h.index)
    ys = pd.Series(pd.date_range(h.index[-1] + pd.Timedelta(hours=1), periods=24, freq="1h"))
    out = pred.predict_batch([df] * PATHS, [xs] * PATHS, [ys] * PATHS, 24, T=1.0, top_k=0, top_p=0.9,
                             sample_count=1, verbose=False)
    c = np.stack([o["close"].to_numpy(float) for o in out])
    c = np.column_stack([np.full(PATHS, h["c"].iloc[-1]), np.maximum(c, 1e-9)])
    return float(np.sqrt((np.diff(np.log(c), axis=1) ** 2).sum(axis=1).mean()))


def kronos_series(pred, m1: pd.DataFrame, days: pd.DatetimeIndex) -> pd.Series:
    h, bad = S63.hourly(m1)
    out = {}
    for d in days:
        w = h[h.index < d].iloc[-S63.LOOKBACK_H:]
        if len(w) == S63.LOOKBACK_H and w.index[-1] == d - pd.Timedelta(hours=1) and not bad.loc[w.index].any():
            out[d] = kronos_rv(pred, w)
    return pd.Series(out, dtype=float)


def summarize(loss: dict[str, pd.DataFrame]) -> tuple[dict, dict]:
    """loss[coin] has one QLIKE column per model on common test days."""
    pool = pd.concat(loss.values(), keys=list(loss)).groupby(level=1).mean()
    res = {"pooled": pool.mean().to_dict(), "by_coin": {c: f.mean().to_dict() for c, f in loss.items()},
           "days": len(pool), "last_6m": pool[pool.index > pool.index[-1] - pd.Timedelta(days=183)].mean().to_dict()}
    checks = {}
    for m in ("K", "HARK"):
        c = {}
        for b in ("RV20", "HAR"):
            t = S63.dm_t(pool[m] - pool[b])
            res[f"dm_t_{m}_vs_{b}"] = t
            c[f"2pct_vs_{b}"] = bool(pool[m].mean() <= 0.98 * pool[b].mean())
            c[f"dm_vs_{b}"] = t <= -2
            c[f"each_coin_vs_{b}"] = all(f[m].mean() < f[b].mean() for f in loss.values())
        checks[m] = {**c, "PASS": all(c.values())}
    return res, checks


def evaluate(m1s: dict[str, pd.DataFrame], ks: dict[str, pd.Series]) -> dict:
    loss, info = {}, {}
    for coin, m1 in m1s.items():
        rv = S63.daily_rv(m1)
        x = S63.features(rv, m1["c"].resample("1D").last())
        x["k"] = np.log(ks[coin])
        y = rv[rv.index >= CAL0]
        x = x.reindex(y.index)
        keep = y.notna() & x.notna().all(axis=1)  # every model is fitted and judged on the same days
        y, x = y[keep], x[keep]
        var = {m: S63.expanding_forecast(y, x, c) for m, c in MODELS.items()}
        f = pd.DataFrame({m: S63.qlike(y, v) for m, v in var.items()}).dropna()
        loss[coin] = f[f.index >= TEST0]
        i = loss[coin].index
        info[coin] = {"days": len(i), "first": str(i[0].date()), "last": str(i[-1].date()),
                      "raw_bias_F_over_RV": float(np.exp(x["k"][i]).mean() / y[i].mean()),
                      "spearman": {m: float(v[i].corr(y[i], method="spearman")) for m, v in var.items()},
                      "spearman_raw_kronos": float(x["k"][i].corr(y[i], method="spearman"))}
    res, checks = summarize(loss)
    return {"prereg": "PREREG63", "n_trials": 846, "checks": checks, **res, "info": info}


def main() -> None:
    t0 = time.time()
    m1s = {c: lab.load_candles(product=f"{c}-USD", since=pd.Timestamp("2024-04-01", tz="UTC")) for c in ("BTC", "ETH")}
    pred, ks = predictor(), {}
    for c, m1 in m1s.items():
        rv = S63.daily_rv(m1)
        ks[c] = kronos_series(pred, m1, rv[(rv.index >= CAL0) & rv.notna()].index)
        print(c, len(ks[c]), round(time.time() - t0), "s", flush=True)
    pd.DataFrame(ks).to_csv(os.path.join(HERE, "results", "round63_kronos.csv"))
    out = evaluate(m1s, ks)
    out["seconds"] = round(time.time() - t0)
    with open(os.path.join(HERE, "results", "round63.json"), "w", encoding="utf-8") as fh:
        json.dump(out, fh, indent=2)
    print(json.dumps(out, indent=1))


if __name__ == "__main__":
    main()
