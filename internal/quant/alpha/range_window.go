package alpha

import "time"

// RangeWindow keeps the highest and lowest price of a sliding time window in amortized constant time (two monotonic
// queues), instead of scanning the window on every tick. Times must not decrease. The zero value is ready to use.
type RangeWindow struct {
	hi, lo rangeQueue
}

type rangeQueue struct {
	pts  []SnapshotPoint
	head int
}

func (q *rangeQueue) push(p SnapshotPoint, dominated func(old, new float64) bool) {
	for len(q.pts) > q.head && dominated(q.pts[len(q.pts)-1].Price, p.Price) {
		q.pts = q.pts[:len(q.pts)-1]
	}
	if q.head > 64 && q.head*2 > len(q.pts) { // reuse the space of expired points
		q.pts = q.pts[:copy(q.pts, q.pts[q.head:])]
		q.head = 0
	}
	q.pts = append(q.pts, p)
}

func (q *rangeQueue) expire(cutoff time.Time) {
	for q.head < len(q.pts) && q.pts[q.head].Time.Before(cutoff) {
		q.head++
	}
}

// Push adds an observation.
func (w *RangeWindow) Push(t time.Time, price float64) {
	p := SnapshotPoint{Time: t, Price: price}
	w.hi.push(p, func(old, new float64) bool { return old <= new })
	w.lo.push(p, func(old, new float64) bool { return old >= new })
}

// Range drops observations before cutoff and returns the high and low of the rest, with price itself included.
func (w *RangeWindow) Range(cutoff time.Time, price float64) (high, low float64) {
	w.hi.expire(cutoff)
	w.lo.expire(cutoff)
	high, low = price, price
	if w.hi.head < len(w.hi.pts) {
		high = max(high, w.hi.pts[w.hi.head].Price)
	}
	if w.lo.head < len(w.lo.pts) {
		low = min(low, w.lo.pts[w.lo.head].Price)
	}
	return high, low
}
