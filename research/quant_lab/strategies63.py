"""Round-63 (PREREG63): next-day volatility forecasts and their comparison. Pure functions; zero disk I/O."""
from __future__ import annotations

import numpy as np
import pandas as pd

LOOKBACK_H, GAP_H, MIN_FIT = 488, 3, 60


def daily_rv(m1: pd.DataFrame) -> pd.Series:
    """sqrt(sum of squared 5-minute log returns) per UTC day; NaN below 95% of the day's 288 bars."""
    c = m1["c"].resample("5min").last()
    n = c.notna().groupby(c.index.floor("D")).sum()
    r = np.log(c.dropna()).diff()
    rv = np.sqrt((r ** 2).groupby(r.index.floor("D")).sum())
    return rv.where(n >= 0.95 * 288)


def hourly(m1: pd.DataFrame) -> tuple[pd.DataFrame, pd.Series]:
    """Hourly candles with empty hours forward-filled, and a flag of hours that end a gap above GAP_H hours."""
    h = m1.resample("1h").agg({"o": "first", "h": "max", "l": "min", "c": "last", "v": "sum"})
    empty = h["c"].isna()
    run = empty.groupby((~empty).cumsum()).cumsum()
    h["c"] = h["c"].ffill()
    for k in ("o", "h", "l"):
        h[k] = h[k].fillna(h["c"])
    return h, run > GAP_H


def features(rv: pd.Series, daily_close: pd.Series) -> pd.DataFrame:
    """Regressors for target day d, built only from days before d."""
    f = rv.ffill()
    lr = np.log(daily_close).diff()
    x = pd.DataFrame({"rv20": np.log(lr.rolling(20).std()), "d": np.log(f), "w": np.log(f.rolling(7).mean()),
                      "m": np.log(f.rolling(30).mean())})
    return x.shift(1)


def expanding_forecast(y: pd.Series, x: pd.DataFrame, cols: list[str]) -> pd.Series:
    """Variance forecast for each day from an OLS of log RV on cols, fitted on earlier days only."""
    z = pd.concat([np.log(y).rename("y"), x[cols]], axis=1).dropna()
    a = np.column_stack([np.ones(len(z)), z[cols].to_numpy(float)])
    t = z["y"].to_numpy(float)
    out = np.full(len(z), np.nan)
    for i in range(MIN_FIT, len(z)):
        b = np.linalg.lstsq(a[:i], t[:i], rcond=None)[0]
        e = t[:i] - a[:i] @ b
        out[i] = np.exp(2 * (a[i] @ b) + 2 * (e @ e) / (i - a.shape[1]))
    return pd.Series(out, index=z.index)


def qlike(rv: pd.Series, var: pd.Series) -> pd.Series:
    y = rv ** 2 / var
    return y - np.log(y) - 1


def dm_t(diff: pd.Series, lags: int = 5) -> float:
    d = diff.dropna().to_numpy(float)
    e, n = d - d.mean(), len(d)
    v = e @ e / n + 2 * sum((1 - k / (lags + 1)) * (e[k:] @ e[:-k]) / n for k in range(1, lags + 1))
    return float(d.mean() / np.sqrt(v / n))
