"""Round-62 (PREREG62): slow bull detector that scales leverage. Pure functions; zero disk I/O."""
from __future__ import annotations

import numpy as np
import pandas as pd


def bull_flag(close: pd.Series, n: int = 200, slope: int = 20) -> pd.Series:
    """True at close t if close > SMA(n) and SMA(n) is above its value `slope` bars earlier."""
    sma = close.rolling(n, min_periods=n).mean()
    return (close > sma) & (sma > sma.shift(slope))


def leverage(flag: pd.Series, lev: float) -> pd.Series:
    return pd.Series(np.where(flag, lev, 1.0), index=flag.index)


def matched_constant(lev: pd.Series, gross: pd.Series) -> float:
    """Constant multiple with the same mean gross exposure (before taper); uses no returns."""
    g = gross.fillna(0.0)
    return float((lev.reindex(g.index) * g).mean() / g.mean())


def episodes(close: pd.Series, flag: pd.Series) -> list[dict]:
    """Each run of True: the position is held from the close of its first day to the first False close."""
    out, start = [], None
    f = flag.to_numpy(bool)
    for i in range(len(f)):
        if f[i] and start is None:
            start = i
        if start is not None and (not f[i] or i == len(f) - 1):
            seg = close.iloc[start:i + 1]
            out.append({"start": str(seg.index[0].date()), "end": str(seg.index[-1].date()),
                        "btc_return_pct": float((seg.iloc[-1] / seg.iloc[0] - 1) * 100),
                        "btc_max_dd_pct": float((seg / seg.cummax() - 1).min() * 100)})
            start = None
    return out


def days_to(flag: pd.Series, from_date: pd.Timestamp, value: bool) -> int | None:
    """Days from from_date to the first day at or after it whose flag equals value."""
    f = flag[flag.index >= from_date]
    hit = f[f == value]
    return int((hit.index[0] - from_date).days) if len(hit) else None
