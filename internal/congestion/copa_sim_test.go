package congestion

import (
	"slices"
	"testing"
	"time"

	"github.com/quic-go/quic-go/internal/monotime"
	"github.com/quic-go/quic-go/internal/protocol"
	"github.com/quic-go/quic-go/internal/utils"

	"github.com/stretchr/testify/require"
)

const (
	simPacketSize  = 1200
	simPayloadSize = 1150 // application bytes per packet
	simWireSize    = 1228 // with UDP and IP headers
)

var simDebug func(time.Duration)

type simEvent struct {
	at   time.Duration
	pn   protocol.PacketNumber
	sent time.Duration
	lost bool
}

type simFlow struct {
	cc       SendAlgorithm
	rttStats *utils.RTTStats
	appLimit bool // send at the pacing rate, otherwise bulk
	active   func(time.Duration) bool

	inFlight protocol.ByteCount
	pn       protocol.PacketNumber
	events   []simEvent
	appBytes float64
	lastApp  time.Duration
	backlog  []time.Duration // creation times of queued application packets

	delivered []float64 // bytes per phase
	delays    [][]time.Duration
}

type simLink struct {
	rate     func(time.Duration) uint64 // bit/s
	buffer   protocol.ByteCount
	owd      time.Duration
	lastDept time.Duration
}

type simResult struct {
	util   []float64 // of the link per phase, per flow
	rate   [][]float64
	p95    [][]float64
	phases []time.Duration
}

// simRun runs the flows over a shared drop-tail FIFO. phases are the phase boundaries.
func simRun(link *simLink, flows []*simFlow, phases []time.Duration) simResult {
	// negative times, as with synctest
	start := monotime.Now().Add(-time.Hour)
	end := phases[len(phases)-1]
	phaseOf := func(t time.Duration) int {
		for i := 1; i < len(phases); i++ {
			if t < phases[i] {
				if t < phases[0] {
					return -1
				}
				return i - 1
			}
		}
		return -1
	}
	n := len(phases) - 1
	for _, f := range flows {
		f.delivered = make([]float64, n)
		f.delays = make([][]time.Duration, n)
	}
	const tick = 100 * time.Microsecond
	for now := time.Duration(0); now < end; now += tick {
		if simDebug != nil {
			simDebug(now)
		}
		for _, f := range flows {
			for len(f.events) > 0 && f.events[0].at <= now {
				ev := f.events[0]
				f.events = f.events[1:]
				prior := f.inFlight
				f.inFlight -= simPacketSize
				if ev.lost {
					f.cc.OnCongestionEvent(ev.pn)
					continue
				}
				rtt := ev.at - ev.sent
				f.rttStats.UpdateRTT(rtt, 0)
				f.cc.OnRTTSample(start.Add(ev.sent), start.Add(ev.at), f.rttStats.LatestRTT())
				f.cc.MaybeExitSlowStart()
				f.cc.OnPacketAcked(ev.pn, simPacketSize, prior)
			}
			if f.active != nil && !f.active(now) {
				f.lastApp = now
				continue
			}
			if f.appLimit {
				// the application produces packets at the pacing rate and queues them
				f.appBytes += float64(f.cc.PacingRate()) / 8 * (now - f.lastApp).Seconds()
				f.lastApp = now
				for f.appBytes >= simPayloadSize {
					f.appBytes -= simPayloadSize
					f.backlog = append(f.backlog, now)
				}
			}
			for (!f.appLimit || len(f.backlog) > 0) && f.cc.CanSend(f.inFlight) && f.cc.HasPacingBudget(start.Add(now)) {
				created := now
				if f.appLimit {
					created = f.backlog[0]
					f.backlog = f.backlog[1:]
				}
				f.cc.OnPacketSent(start.Add(now), f.pn, simPacketSize, true)
				f.inFlight += simPacketSize
				rate := link.rate(now)
				queued := protocol.ByteCount(uint64(max(link.lastDept-now, 0)) * rate / 8 / uint64(time.Second))
				ev := simEvent{pn: f.pn, sent: now}
				if queued+simWireSize > link.buffer {
					ev.lost = true
					ev.at = max(link.lastDept, now) + 2*link.owd + 5*time.Millisecond
				} else {
					dept := max(link.lastDept, now) + time.Duration(simWireSize*8*uint64(time.Second)/rate)
					link.lastDept = dept
					ev.at = dept + 2*link.owd
					if ph := phaseOf(now); ph >= 0 {
						f.delivered[ph] += simWireSize
						f.delays[ph] = append(f.delays[ph], dept-created)
					}
				}
				i, _ := slices.BinarySearchFunc(f.events, ev.at, func(e simEvent, t time.Duration) int { return int(e.at - t) })
				f.events = slices.Insert(f.events, i, ev)
				f.pn++
			}
		}
	}
	res := simResult{phases: phases, util: make([]float64, n)}
	for _, f := range flows {
		rates := make([]float64, n)
		p95s := make([]float64, n)
		for i := range n {
			d := (phases[i+1] - phases[i]).Seconds()
			rates[i] = f.delivered[i] * 8 / d / 1e6
			if ds := f.delays[i]; len(ds) > 0 {
				slices.Sort(ds)
				p95s[i] = float64(ds[len(ds)*95/100]) / float64(time.Millisecond)
			}
		}
		res.rate = append(res.rate, rates)
		res.p95 = append(res.p95, p95s)
	}
	return res
}

func newSimFlow(name string, appLimit bool) *simFlow {
	rttStats := utils.NewRTTStats()
	return &simFlow{cc: New(name, rttStats, simPacketSize, nil), rttStats: rttStats, appLimit: appLimit}
}

func TestCopaSimCrossTraffic(t *testing.T) {
	for _, bdps := range []protocol.ByteCount{1, 10} {
		link := &simLink{
			rate:   func(time.Duration) uint64 { return 1_250_000 },
			buffer: bdps * 6250,
			owd:    20 * time.Millisecond,
		}
		copa := newSimFlow(Copa, true)
		reno := newSimFlow(Reno, false)
		reno.active = func(t time.Duration) bool { return t >= 5*time.Second && t < 15*time.Second }
		res := simRun(link, []*simFlow{copa, reno}, []time.Duration{2 * time.Second, 5 * time.Second, 10 * time.Second, 15 * time.Second, 17 * time.Second, 20 * time.Second})
		t.Logf("%2d BDP  phases 2-5 | 5-10 | 10-15 | 15-17 | 17-20 s", bdps)
		t.Logf("  copa rate %.2f | %.2f | %.2f | %.2f | %.2f Mbit/s", res.rate[0][0], res.rate[0][1], res.rate[0][2], res.rate[0][3], res.rate[0][4])
		t.Logf("  reno rate %.2f | %.2f | %.2f | %.2f | %.2f Mbit/s", res.rate[1][0], res.rate[1][1], res.rate[1][2], res.rate[1][3], res.rate[1][4])
		t.Logf("  copa p95  %.0f | %.0f | %.0f | %.0f | %.0f ms", res.p95[0][0], res.p95[0][1], res.p95[0][2], res.p95[0][3], res.p95[0][4])
		require.Less(t, res.p95[0][0], 80.0)
		require.Greater(t, res.rate[0][2], 0.3)
		require.Greater(t, res.rate[0][4], 1.0)
	}
}

func TestCopaSimStep(t *testing.T) {
	for _, bdps := range []protocol.ByteCount{1, 10} {
		link := &simLink{
			rate: func(t time.Duration) uint64 {
				if t >= 5*time.Second && t < 10*time.Second {
					return 625_000
				}
				return 1_250_000
			},
			buffer: bdps * 6250,
			owd:    20 * time.Millisecond,
		}
		copa := newSimFlow(Copa, true)
		res := simRun(link, []*simFlow{copa}, []time.Duration{2 * time.Second, 5 * time.Second, 10 * time.Second, 15 * time.Second})
		t.Logf("%2d BDP step: util %.2f | %.2f | %.2f, p95 %.0f | %.0f | %.0f ms", bdps,
			res.rate[0][0]/1.25, res.rate[0][1]/0.625, res.rate[0][2]/1.25, res.p95[0][0], res.p95[0][1], res.p95[0][2])
		require.Greater(t, res.rate[0][0]/1.25, 0.9)
		require.Greater(t, res.rate[0][1]/0.625, 0.9)
		require.Greater(t, res.rate[0][2]/1.25, 0.9)
		require.Less(t, res.p95[0][0], 80.0)
		require.Less(t, res.p95[0][1], 200.0)
	}
}
