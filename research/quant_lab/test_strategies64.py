import numpy as np
import pandas as pd

import strategies64 as S64


def rvs(n=300, seed=1):
    g, s = np.random.default_rng(seed), np.zeros(n)
    for k in range(1, n):
        s[k] = 0.9 * s[k - 1] + g.normal(0, 0.2)
    return pd.Series(0.02 * np.exp(s), index=pd.date_range("2024-01-01", periods=n, tz="UTC"))


def test_har_vol_matches_plain_ols_and_is_causal():
    rv = rvs()
    h = S64.har_vol(rv)
    x = pd.DataFrame({"d": np.log(rv), "w": np.log(rv.rolling(7).mean()), "m": np.log(rv.rolling(30).mean())})
    t = 200
    z = pd.concat([np.log(rv).shift(-1).rename("y"), x], axis=1).iloc[:t].dropna()
    a = np.column_stack([np.ones(len(z)), z[S64.COLS]])
    b = np.linalg.lstsq(a, z["y"], rcond=None)[0]
    e = z["y"] - a @ b
    want = np.exp(np.r_[1.0, x.iloc[t][S64.COLS]] @ b + e @ e / (len(z) - 4))
    assert abs(h.iloc[t] / want - 1) < 1e-8
    rv2 = rv.copy()
    rv2.iloc[t + 1:] *= 7
    assert np.allclose(S64.har_vol(rv2).iloc[:t + 1], h.iloc[:t + 1], equal_nan=True)
    assert h.iloc[:88].isna().all() and h.iloc[100:].notna().all()


def test_invalid_day_is_skipped_not_fatal():
    rv = rvs()
    rv.iloc[150] = np.nan
    h = S64.har_vol(rv)
    assert h.iloc[140:].notna().all()


def test_weights_fallback_and_eligibility():
    i = pd.date_range("2024-01-01", periods=3, tz="UTC")
    ref = {"A": pd.Series([1.0, 2, 3], i), "B": pd.Series([0.0, 4, 5], i)}
    har = {"A": pd.Series([0.5, 0.5, 0.25], i), "B": pd.Series([np.nan, np.nan, 0.5], i)}
    w, miss = S64.inverse_weights(ref, har)
    assert list(miss) == [False, True, False]
    assert list(w["A"]) == [2, 2, 4] and list(w["B"]) == [0, 4, 2]


def test_bootstrap():
    g = np.random.default_rng(5)
    r = pd.Series(g.normal(0.001, 0.02, 800))
    assert S64.bootstrap_share(r + 0.002, r, draws=300) > 0.99
    assert S64.bootstrap_share(r - 0.002, r, draws=300) < 0.01
