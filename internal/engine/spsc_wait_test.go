package engine

import (
	"runtime"
	"testing"
	"time"
)

// Every event must be seen although the consumer sleeps between bursts: a lost wake-up would hang here.
func TestRingWaitLosesNoWakeups(t *testing.T) {
	const n = 200000
	r := NewSPSCRing(256)
	done := make(chan struct{})
	got := make(chan uint64, 1)
	go func() {
		var next uint64
		for next < n && r.Wait(done) {
			ev, ok := r.Pop()
			if !ok {
				continue
			}
			if ev.Sequence != next {
				break
			}
			next++
		}
		got <- next
	}()
	for i := uint64(0); i < n; i++ {
		for !r.Push(MarketEvent{Sequence: i}) {
			runtime.Gosched()
		}
		if i%64 == 0 {
			time.Sleep(time.Microsecond) // let the consumer go idle
		}
	}
	select {
	case v := <-got:
		if v != n {
			t.Fatalf("stopped at %d", v)
		}
	case <-time.After(20 * time.Second):
		t.Fatal("consumer hung")
	}
}

func TestRingWaitStopsAndWakesForBatches(t *testing.T) {
	r := NewSPSCRing(8)
	done := make(chan struct{})
	res := make(chan bool, 1)
	go func() { res <- r.Wait(done) }()
	time.Sleep(5 * time.Millisecond)
	r.PushBatch([]MarketEvent{{}, {}})
	if !<-res {
		t.Fatal("PushBatch must wake the consumer")
	}
	r.PopBatch(make([]MarketEvent, 8))
	go func() { res <- r.Wait(done) }()
	time.Sleep(5 * time.Millisecond)
	close(done)
	if <-res {
		t.Fatal("closing done with an empty ring must return false")
	}
}

func TestRingPushDoesNotAllocate(t *testing.T) {
	r := NewSPSCRing(8)
	r.waiting.Store(true)
	if n := testing.AllocsPerRun(100, func() { r.Push(MarketEvent{}); r.Pop() }); n != 0 {
		t.Fatalf("%v allocs", n)
	}
}

// Delay from Push to an idle consumer seeing the event.
func benchWake(b *testing.B, wait func(*SPSCRing, chan struct{}) bool) {
	r := NewSPSCRing(64)
	done := make(chan struct{})
	ack := make(chan int64)
	go func() {
		for wait(r, done) {
			if ev, ok := r.Pop(); ok {
				ack <- time.Now().UnixNano() - ev.Timestamp
			}
		}
	}()
	var sum int64
	for i := 0; i < b.N; i++ {
		// Spin for an uneven gap: sleeping would line the producer up with a polling consumer's timer.
		for t, gap := time.Now(), time.Duration(200+i*37%800)*time.Microsecond; time.Since(t) < gap; {
		}
		r.Push(MarketEvent{Timestamp: time.Now().UnixNano()})
		sum += <-ack
	}
	close(done)
	b.ReportMetric(float64(sum)/float64(b.N), "ns/wake")
}

func BenchmarkWakeEvent(b *testing.B) {
	benchWake(b, func(r *SPSCRing, d chan struct{}) bool { return r.Wait(d) })
}

// The polling loop this replaced.
func BenchmarkWakePoll50us(b *testing.B) {
	benchWake(b, func(r *SPSCRing, d chan struct{}) bool {
		for r.Len() == 0 {
			select {
			case <-d:
				return false
			default:
				time.Sleep(50 * time.Microsecond)
			}
		}
		return true
	})
}
