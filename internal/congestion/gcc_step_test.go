package congestion

import (
	"testing"
	"time"

	"github.com/quic-go/quic-go/internal/monotime"
	"github.com/quic-go/quic-go/internal/utils"

	"github.com/stretchr/testify/require"
)

// TestGCCStepScenario runs 1.25 -> 0.625 -> 1.25 Mbit/s steps with the step up at
// different offsets, and checks the average utilization per phase.
func TestGCCStepScenario(t *testing.T) {
	var sumUp, sumDown, sumSteady float64
	n := 0
	for off := time.Duration(0); off < 2*time.Second; off += 100 * time.Millisecond {
		down, up := 5*time.Second, 10*time.Second+off
		rttStats := utils.NewRTTStats()
		c := NewGCCSender(rttStats, 1200, nil)
		start := monotime.Now()
		var lastDeparture time.Duration
		var bUp, bDown, bSteady float64
		for t := time.Duration(0); t < up+5*time.Second; {
			link := uint64(1_250_000)
			if t >= down && t < up {
				link = 625_000
			}
			departure := max(t, lastDeparture) + time.Duration(1200*8*uint64(time.Second)/link)
			lastDeparture = departure
			rtt := departure - t + 40*time.Millisecond
			sendTime := start.Add(t)
			c.OnPacketSent(sendTime, 0, 1200, true)
			rttStats.UpdateRTT(rtt, 0)
			c.OnRTTSample(sendTime, sendTime.Add(rtt), rtt)
			c.OnPacketAcked(0, 1200, 0)
			switch {
			case t >= up:
				bUp += 1200
			case t >= down:
				bDown += 1200
			case t >= 2*time.Second:
				bSteady += 1200
			}
			t += time.Duration(1200 * 8 * uint64(time.Second) / c.PacingRate())
		}
		sumUp += bUp * 8 / 5 / 1.25e6
		sumDown += bDown * 8 / (up - down).Seconds() / 0.625e6
		sumSteady += bSteady * 8 / 3 / 1.25e6
		n++
	}
	t.Logf("utilization: steady %.2f, after step down %.2f, after step up %.2f", sumSteady/float64(n), sumDown/float64(n), sumUp/float64(n))
	require.Greater(t, sumSteady/float64(n), 0.9)
	require.Greater(t, sumDown/float64(n), 0.85)
	require.Greater(t, sumUp/float64(n), 0.65)
}
