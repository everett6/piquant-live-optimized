"""Fetch Coinbase public 5-minute candles (free, no key) to ~/piquant-collect/train/<product>_5m.parquet."""
from __future__ import annotations

import json
import os
import sys
import time
import urllib.request

import pandas as pd

URL = "https://api.exchange.coinbase.com/products/{}/candles?granularity=300&start={}&end={}"


def get(url: str) -> list:
    for k in range(6):
        try:
            req = urllib.request.Request(url, headers={"User-Agent": "candle-fetch/1.0"})
            with urllib.request.urlopen(req, timeout=20) as r:
                return json.load(r)
        except OSError:
            time.sleep(1 + 2 * k)
    raise RuntimeError(f"no answer after 6 tries: {url}")


def main(product: str, start: str, end: str) -> None:
    t, stop = pd.Timestamp(start, tz="UTC"), pd.Timestamp(end, tz="UTC")
    rows = []
    while t < stop:
        e = min(t + pd.Timedelta(minutes=5 * 299), stop)
        fmt = "%Y-%m-%dT%H:%M:%SZ"
        rows += get(URL.format(product, t.strftime(fmt), e.strftime(fmt)))
        t = e + pd.Timedelta(minutes=5)
        time.sleep(0.12)
    df = pd.DataFrame(rows, columns=["t", "l", "h", "o", "c", "v"]).drop_duplicates("t").sort_values("t")
    df.index = pd.to_datetime(df["t"], unit="s", utc=True)
    df = df[(df.index < stop) & (df["c"] > 0)][["o", "h", "l", "c", "v"]].astype("float64")
    out = os.path.expanduser(f"~/piquant-collect/train/{product}_5m.parquet")
    df.to_parquet(out + ".tmp")
    os.replace(out + ".tmp", out)
    n = pd.Series(1, index=df.index).groupby(df.index.floor("D")).sum()
    print(out, len(df), df.index[0], df.index[-1], "days >=95%:", round(float((n >= 0.95 * 288).mean()), 4))


if __name__ == "__main__":
    main(*sys.argv[1:4])
