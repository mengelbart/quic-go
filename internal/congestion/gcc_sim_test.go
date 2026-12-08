package congestion

import (
	"fmt"
	"os"
	"testing"
	"time"

	"github.com/quic-go/quic-go/internal/protocol"

	"github.com/stretchr/testify/require"
)

func TestGCCSimCrossTraffic(t *testing.T) {
	for _, bdps := range []protocol.ByteCount{1, 10} {
		t.Run(fmt.Sprintf("%d BDP", bdps), func(t *testing.T) { testGCCSimCrossTraffic(t, bdps) })
	}
}

// testGCCSimCrossTraffic runs a Reno flow from about 5 to 15 s with different
// offsets and reports per phase averages.
func testGCCSimCrossTraffic(t *testing.T, bdps protocol.ByteCount) {
	const runs = 8
	var gccRate, renoRate, p95 [5]float64
	for i := range runs {
		start := 5*time.Second + time.Duration(i)*110*time.Millisecond
		stop := 15*time.Second + time.Duration(i)*170*time.Millisecond
		link := &simLink{
			rate:   func(time.Duration) uint64 { return 1_250_000 },
			buffer: bdps * 6250,
			owd:    20 * time.Millisecond,
		}
		gcc := newSimFlow(GCC, true)
		traceGCC(t, gcc)
		reno := newSimFlow(Reno, false)
		reno.active = func(t time.Duration) bool { return t >= start && t < stop }
		res := simRun(link, []*simFlow{gcc, reno}, []time.Duration{2 * time.Second, start, start + 5*time.Second, stop, stop + 2*time.Second, stop + 5*time.Second})
		for j := range 5 {
			gccRate[j] += res.rate[0][j] / runs
			renoRate[j] += res.rate[1][j] / runs
			p95[j] += res.p95[0][j] / runs
		}
	}
	t.Logf("%2d BDP, Reno from start to stop: phases 2-start | +0-5 | +5-stop | stop+0-2 | stop+2-5 s", bdps)
	t.Logf("  gcc  rate %.2f | %.2f | %.2f | %.2f | %.2f Mbit/s", gccRate[0], gccRate[1], gccRate[2], gccRate[3], gccRate[4])
	t.Logf("  reno rate %.2f | %.2f | %.2f | %.2f | %.2f Mbit/s", renoRate[0], renoRate[1], renoRate[2], renoRate[3], renoRate[4])
	t.Logf("  gcc  p95  %.0f | %.0f | %.0f | %.0f | %.0f ms", p95[0], p95[1], p95[2], p95[3], p95[4])
	require.Less(t, p95[0], 100.0)
	require.Greater(t, gccRate[1], 0.4)
	require.Greater(t, gccRate[2], 0.35)
	require.Greater(t, gccRate[3], 0.7)
	require.Greater(t, gccRate[4], 1.1)
}

func TestGCCSimStep(t *testing.T) {
	for _, bdps := range []protocol.ByteCount{1, 10} {
		t.Run(fmt.Sprintf("%d BDP", bdps), func(t *testing.T) { testGCCSimStep(t, bdps) })
	}
}

// testGCCSimStep runs 1.25 -> 0.625 -> 1.25 Mbit/s steps with the step up at
// different offsets and reports per phase averages.
func testGCCSimStep(t *testing.T, bdps protocol.ByteCount) {
	const runs = 10
	var util, p95 [5]float64
	for i := range runs {
		down := 5*time.Second + time.Duration(i)*170*time.Millisecond
		up := 10*time.Second + time.Duration(i)*130*time.Millisecond
		link := &simLink{
			rate: func(t time.Duration) uint64 {
				if t >= down && t < up {
					return 625_000
				}
				return 1_250_000
			},
			buffer: bdps * 6250,
			owd:    20 * time.Millisecond,
		}
		gcc := newSimFlow(GCC, true)
		traceGCC(t, gcc)
		res := simRun(link, []*simFlow{gcc}, []time.Duration{0, 2 * time.Second, down, up, up + 2*time.Second, up + 5*time.Second})
		if os.Getenv("GCC_TRACE") != "" {
			t.Logf("run %d: down-up util %.2f, up+0-2 util %.2f", i, res.rate[0][2]/0.625, res.rate[0][3]/1.25)
		}
		for j, c := range []float64{1.25, 1.25, 0.625, 1.25, 1.25} {
			util[j] += res.rate[0][j] / c / runs
			p95[j] += res.p95[0][j] / runs
		}
	}
	t.Logf("%2d BDP step, phases 0-2 | 2-down | down-up | up+0-2 | up+2-5 s", bdps)
	t.Logf("  util %.2f | %.2f | %.2f | %.2f | %.2f", util[0], util[1], util[2], util[3], util[4])
	t.Logf("  p95  %.0f | %.0f | %.0f | %.0f | %.0f ms", p95[0], p95[1], p95[2], p95[3], p95[4])
	require.Greater(t, util[1], 0.85)
	require.Greater(t, util[2], 0.8)
	require.Greater(t, util[3], 0.6)
	require.Greater(t, util[4], 0.9)
	require.Less(t, p95[0], 100.0)
	require.Less(t, p95[1], 100.0)
}

// traceGCC logs the sender state every 250 ms if GCC_TRACE is set.
func traceGCC(t *testing.T, f *simFlow) {
	if os.Getenv("GCC_TRACE") == "" {
		simDebug = nil
		return
	}
	c := f.cc.(*gccSender)
	next := time.Duration(0)
	simDebug = func(now time.Duration) {
		if now < next {
			return
		}
		next = now + 100*time.Millisecond
		d, _ := c.queueDelay()
		t.Logf("%5.2fs rate %4.0f cap %4.0f±%3.0f q %3dms %s ref %4.0f qref %4.0f drain %v", now.Seconds(), float64(c.delayRate)/1000, c.capacityAvg, c.capacityStdOrZero(), d.Milliseconds(), c.lastState, c.refCapacity, c.queueRefCapacity, c.queueDraining)
	}
}
