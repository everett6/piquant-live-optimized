"""Round-64 (PREREG64): HAR next-day volatility as Q51's inverse-vol weight. Pure functions; zero disk I/O."""
from __future__ import annotations

import numpy as np
import pandas as pd

from strategies63 import MIN_FIT

COLS = ["d", "w", "m"]


def har_vol(rv: pd.Series) -> pd.Series:
    """Volatility forecast at close t for day t+1 from closes up to t. Invalid (NaN) days are not fitted on and
    keep the previous RV in the features."""
    f = rv.ffill()
    x = pd.DataFrame({"d": np.log(f), "w": np.log(f.rolling(7).mean()), "m": np.log(f.rolling(30).mean())})
    a = np.column_stack([np.ones(len(x)), x[COLS].to_numpy(float)])
    y = np.log(rv).to_numpy(float)
    ok_x = np.isfinite(a).all(axis=1)
    xtx, xty, yy, n = np.zeros((4, 4)), np.zeros(4), 0.0, 0
    out = np.full(len(x), np.nan)
    for t in range(len(x)):
        if t > 0 and ok_x[t - 1] and np.isfinite(y[t]):  # the pair (features at t-1, RV of t) is now known
            xtx += np.outer(a[t - 1], a[t - 1])
            xty += a[t - 1] * y[t]
            yy += y[t] ** 2
            n += 1
        if n >= MIN_FIT and ok_x[t]:
            b = np.linalg.solve(xtx, xty)
            s2 = max(yy - b @ xty, 0.0) / (n - 4)
            out[t] = np.exp(a[t] @ b + s2)
    return pd.Series(out, index=x.index)


def inverse_weights(ref_inv: dict[str, pd.Series], har: dict[str, pd.Series]) -> tuple[dict[str, np.ndarray], pd.Series]:
    """1/HAR for REF-eligible coins; all coins keep REF on days an eligible coin has no forecast."""
    idx = next(iter(ref_inv.values())).index
    elig = pd.DataFrame({c: v > 0 for c, v in ref_inv.items()})
    inv = pd.DataFrame({c: 1.0 / har[c].reindex(idx) for c in ref_inv})
    missing = (elig & inv.isna()).any(axis=1)
    out = {c: np.where(missing, ref_inv[c], np.where(elig[c], inv[c], 0.0)) for c in ref_inv}
    return out, missing


def bootstrap_share(a: pd.Series, b: pd.Series, block: int = 20, draws: int = 4000, seed: int = 64) -> float:
    """Share of paired circular block bootstrap draws in which Sharpe(a) > Sharpe(b)."""
    x, y, n = a.to_numpy(float), b.to_numpy(float), len(a)
    g = np.random.default_rng(seed)
    k, hits = int(np.ceil(n / block)), 0
    for _ in range(draws):
        i = ((g.integers(0, n, k)[:, None] + np.arange(block)) % n).ravel()[:n]
        hits += x[i].mean() / x[i].std() > y[i].mean() / y[i].std()
    return hits / draws
