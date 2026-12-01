import numpy as np
import pandas as pd

import strategies62 as S62

IDX = pd.date_range("2020-01-01", periods=600, tz="UTC")


def test_flag_up_down_and_warmup():
    up = pd.Series(np.linspace(100, 300, 600), index=IDX)
    f = S62.bull_flag(up)
    assert not f.iloc[:219].any() and f.iloc[219:].all()
    assert not S62.bull_flag(up[::-1].set_axis(IDX)).any()


def test_flag_is_causal():
    rng = np.random.default_rng(1)
    c = pd.Series(100 * np.exp(np.cumsum(rng.normal(0, 0.03, 600))), index=IDX)
    d = c.copy()
    d.iloc[400:] *= 5
    assert (S62.bull_flag(c).iloc[:400] == S62.bull_flag(d).iloc[:400]).all()


def test_matched_constant_by_hand():
    flag = pd.Series([True, False, True, False], index=IDX[:4])
    gross = pd.Series([1.0, 1.0, 0.0, 2.0], index=IDX[:4])
    lev = S62.leverage(flag, 2.0)
    assert list(lev) == [2, 1, 2, 1]
    assert abs(S62.matched_constant(lev, gross) - 5 / 4) < 1e-12


def test_episodes_and_days_to():
    c = pd.Series([10.0, 12, 9, 11, 20], index=IDX[:5])
    f = pd.Series([False, True, True, False, True], index=IDX[:5])
    e = S62.episodes(c, f)
    assert len(e) == 2 and abs(e[0]["btc_return_pct"] - (11 / 12 - 1) * 100) < 1e-9
    assert abs(e[0]["btc_max_dd_pct"] + 25) < 1e-9
    assert S62.days_to(f, IDX[0], True) == 1 and S62.days_to(f, IDX[1], False) == 2
    assert S62.days_to(f[:1], IDX[0], True) is None
