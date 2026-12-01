import numpy as np
import pandas as pd

import strategies63 as S63


def minutes(days, seed=1):
    i = pd.date_range("2024-01-01", periods=1440 * days, freq="1min", tz="UTC")
    c = 100 * np.exp(np.cumsum(np.random.default_rng(seed).normal(0, 5e-4, len(i))))
    return pd.DataFrame({"o": c, "h": c, "l": c, "c": c, "v": 1.0}, index=i)


def test_daily_rv_level_and_missing_day():
    m = minutes(4)
    rv = S63.daily_rv(m)
    assert abs(rv.iloc[1:].mean() / (5e-4 * np.sqrt(1440)) - 1) < 0.1
    cut = m[~((m.index >= "2024-01-02") & (m.index < "2024-01-02 02:00"))]
    assert np.isnan(S63.daily_rv(cut).iloc[1]) and S63.daily_rv(cut).iloc[2] > 0


def test_hourly_gap_flag():
    m = minutes(2)
    h, bad = S63.hourly(m[~((m.index >= "2024-01-01 05:00") & (m.index < "2024-01-01 10:00"))])
    assert bad.sum() == 2 and h.notna().all().all() and len(h) == 48
    assert not S63.hourly(m[~((m.index >= "2024-01-01 05:00") & (m.index < "2024-01-01 08:00"))])[1].any()


def series(n=400, seed=2):
    i = pd.date_range("2024-01-01", periods=n, tz="UTC")
    g = np.random.default_rng(seed)
    s = np.zeros(n)
    for k in range(1, n):
        s[k] = 0.9 * s[k - 1] + g.normal(0, 0.2)
    return pd.Series(0.02 * np.exp(s), index=i), pd.Series(100 * np.exp(np.cumsum(g.normal(0, 0.02, n))), index=i)


def test_features_and_forecast_are_causal():
    rv, c = series()
    x = S63.features(rv, c)
    rv2, c2 = rv.copy(), c.copy()
    rv2.iloc[300:] *= 9
    c2.iloc[300:] *= 9
    x2 = S63.features(rv2, c2)
    pd.testing.assert_frame_equal(x.iloc[:301], x2.iloc[:301])
    f, f2 = (S63.expanding_forecast(a, b, ["d", "w", "m"]) for a, b in ((rv, x), (rv2, x2)))
    assert np.allclose(f[f.index <= rv.index[300]], f2[f2.index <= rv.index[300]], equal_nan=True)


def test_good_forecast_wins():
    rv, c = series()
    x = S63.features(rv, c)
    x["cheat"] = np.log(rv)
    good, weak = (S63.qlike(rv, S63.expanding_forecast(rv, x, k)) for k in (["cheat", "d"], ["rv20"]))
    assert good.mean() < weak.mean() and S63.dm_t(good - weak) < -2


def test_qlike_and_dm_by_hand():
    assert abs(S63.qlike(pd.Series([2.0]), pd.Series([4.0])).iloc[0]) < 1e-12
    d = pd.Series(np.random.default_rng(3).normal(0.5, 1, 4000))
    assert abs(S63.dm_t(d) / (0.5 * np.sqrt(4000)) - 1) < 0.15
