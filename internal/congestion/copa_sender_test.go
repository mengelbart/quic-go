package congestion

import (
	"testing"
	"time"

	"github.com/quic-go/quic-go/internal/monotime"
	"github.com/quic-go/quic-go/internal/protocol"
	"github.com/quic-go/quic-go/internal/utils"

	"github.com/stretchr/testify/require"
)

type copaInFlight struct {
	pn       protocol.PacketNumber
	sent     time.Duration
	acked    time.Duration
	inFlight protocol.ByteCount
}

// copaStepRun simulates an application sending at the pacing rate over a
// 1.25 -> 0.625 -> 1.25 Mbit/s link with 40 ms base RTT. It returns the
// utilization and p95 queueing delay per phase (steady, down, up).
func copaStepRun(t *testing.T, offset time.Duration) (util, p95 [3]float64) {
	down, up, end := 5*time.Second, 10*time.Second+offset, 15*time.Second+offset
	rttStats := utils.NewRTTStats()
	c := NewCopaSender(rttStats, 1200, nil)
	start := monotime.Now()
	var queue []copaInFlight
	var inFlight protocol.ByteCount
	var lastDeparture time.Duration
	var pn protocol.PacketNumber
	var bytes [3]float64
	var delays [3][]time.Duration
	phase := func(t time.Duration) int {
		switch {
		case t >= up:
			return 2
		case t >= down:
			return 1
		case t >= 2*time.Second:
			return 0
		}
		return -1
	}
	processAcks := func(now time.Duration) {
		for len(queue) > 0 && queue[0].acked <= now {
			p := queue[0]
			queue = queue[1:]
			rtt := p.acked - p.sent
			rttStats.UpdateRTT(rtt, 0)
			c.OnRTTSample(start.Add(p.sent), start.Add(p.acked), rtt)
			c.OnPacketAcked(p.pn, 1200, inFlight)
			inFlight -= 1200
		}
	}
	for now := time.Duration(0); now < end; {
		processAcks(now)
		if !c.CanSend(inFlight) {
			now = queue[0].acked
			continue
		}
		link := uint64(1_250_000)
		if now >= down && now < up {
			link = 625_000
		}
		departure := max(now, lastDeparture) + time.Duration(1200*8*uint64(time.Second)/link)
		lastDeparture = departure
		c.OnPacketSent(start.Add(now), pn, 1200, true)
		inFlight += 1200
		queue = append(queue, copaInFlight{pn: pn, sent: now, acked: departure + 40*time.Millisecond})
		pn++
		if ph := phase(now); ph >= 0 {
			bytes[ph] += 1200
			delays[ph] = append(delays[ph], departure-now)
		}
		now += time.Duration(1200 * 8 * uint64(time.Second) / c.PacingRate())
	}
	durations := [3]float64{3, (up - down).Seconds(), 5}
	rates := [3]float64{1.25e6, 0.625e6, 1.25e6}
	for i := range 3 {
		util[i] = bytes[i] * 8 / durations[i] / rates[i]
		d := delays[i]
		if len(d) == 0 {
			continue
		}
		// p95 by partial sort
		for j := range d {
			for k := j + 1; k < len(d); k++ {
				if d[k] < d[j] {
					d[j], d[k] = d[k], d[j]
				}
			}
			if j > len(d)*95/100 {
				break
			}
		}
		p95[i] = float64(d[len(d)*95/100]) / float64(time.Millisecond)
	}
	return util, p95
}

func TestCopaStepScenario(t *testing.T) {
	var util, p95 [3]float64
	n := 0
	for off := time.Duration(0); off < 2*time.Second; off += 250 * time.Millisecond {
		u, p := copaStepRun(t, off)
		for i := range 3 {
			util[i] += u[i]
			p95[i] += p[i]
		}
		n++
	}
	for i := range 3 {
		util[i] /= float64(n)
		p95[i] /= float64(n)
	}
	t.Logf("utilization: steady %.2f, down %.2f, up %.2f", util[0], util[1], util[2])
	t.Logf("queueing delay p95 (ms): steady %.1f, down %.1f, up %.1f", p95[0], p95[1], p95[2])
	require.Greater(t, util[0], 0.8)
	require.Greater(t, util[1], 0.8)
	require.Less(t, p95[0], 50.0)
}

func TestCopaWindowedMin(t *testing.T) {
	var w windowedMin
	now := monotime.Now()
	w.Add(now, 50*time.Millisecond)
	w.Add(now.Add(10*time.Millisecond), 40*time.Millisecond)
	w.Add(now.Add(20*time.Millisecond), 60*time.Millisecond)
	require.Equal(t, 40*time.Millisecond, w.Get(now.Add(20*time.Millisecond), time.Second))
	require.Equal(t, 60*time.Millisecond, w.Get(now.Add(40*time.Millisecond), 25*time.Millisecond))
	// the latest sample is kept
	require.Equal(t, 60*time.Millisecond, w.Get(now.Add(time.Second), 25*time.Millisecond))
}

func TestCopaNames(t *testing.T) {
	require.NoError(t, ValidateName(Copa))
	require.IsType(t, &copaSender{}, New(Copa, utils.NewRTTStats(), 1200, nil))
}
