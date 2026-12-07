package congestion

import (
	"testing"
	"time"

	"github.com/quic-go/quic-go/internal/monotime"
	"github.com/quic-go/quic-go/internal/protocol"
	"github.com/quic-go/quic-go/internal/utils"

	"github.com/stretchr/testify/require"
)

// gccDrive sends one 1200 byte packet every interval for the given duration.
// rtt maps the send offset to the RTT sample of that packet.
func gccDrive(c *gccSender, rttStats *utils.RTTStats, start monotime.Time, pn *protocol.PacketNumber, d, interval time.Duration, rtt func(time.Duration) time.Duration, offset time.Duration) {
	for t := time.Duration(0); t < d; t += interval {
		sendTime := start.Add(offset + t)
		r := rtt(offset + t)
		c.OnPacketSent(sendTime, *pn, 1200, true)
		rttStats.UpdateRTT(r, 0)
		c.OnRTTSample(sendTime, sendTime.Add(r), r)
		c.OnPacketAcked(*pn, 1200, 0)
		*pn++
	}
}

func TestGCCIncreasesWithStableDelay(t *testing.T) {
	rttStats := utils.NewRTTStats()
	c := NewGCCSender(rttStats, 1200, nil)
	start := monotime.Now()
	var pn protocol.PacketNumber
	initial := c.PacingRate()
	// 2 Mbit/s of acked traffic
	gccDrive(c, rttStats, start, &pn, 3*time.Second, 4800*time.Microsecond, func(time.Duration) time.Duration { return 40 * time.Millisecond }, 0)
	require.Equal(t, usageNormal, c.trendline.Usage())
	require.Greater(t, c.PacingRate(), initial)
}

func TestGCCDecreasesOnGrowingDelay(t *testing.T) {
	rttStats := utils.NewRTTStats()
	c := NewGCCSender(rttStats, 1200, nil)
	start := monotime.Now()
	var pn protocol.PacketNumber
	interval := 9600 * time.Microsecond // 1 Mbit/s
	gccDrive(c, rttStats, start, &pn, 2*time.Second, interval, func(time.Duration) time.Duration { return 40 * time.Millisecond }, 0)
	before := c.PacingRate()
	// queue builds up by 100 ms per second
	gccDrive(c, rttStats, start, &pn, time.Second, interval, func(t time.Duration) time.Duration {
		return 40*time.Millisecond + (t-2*time.Second)/10
	}, 2*time.Second)
	require.Less(t, c.PacingRate(), before)
	require.Less(t, c.PacingRate(), uint64(1_000_000))
}

func TestGCCLossReducesRate(t *testing.T) {
	rttStats := utils.NewRTTStats()
	c := NewGCCSender(rttStats, 1200, nil)
	start := monotime.Now()
	var pn protocol.PacketNumber
	interval := 9600 * time.Microsecond
	stable := func(time.Duration) time.Duration { return 40 * time.Millisecond }
	gccDrive(c, rttStats, start, &pn, time.Second, interval, stable, 0)
	before := c.PacingRate()
	for range 30 {
		c.OnCongestionEvent(pn)
	}
	gccDrive(c, rttStats, start, &pn, 200*time.Millisecond, interval, stable, time.Second)
	require.Less(t, c.PacingRate(), before)
}

func TestCongestionControlNames(t *testing.T) {
	require.NoError(t, ValidateName(""))
	require.NoError(t, ValidateName(Reno))
	require.NoError(t, ValidateName(GCC))
	require.Error(t, ValidateName("cubic"))
	require.IsType(t, &gccSender{}, New(GCC, utils.NewRTTStats(), 1200, nil))
	require.IsType(t, &renoSender{}, New("", utils.NewRTTStats(), 1200, nil))
}

func TestGCCMultiplicativeIncreaseRamp(t *testing.T) {
	c := NewGCCSender(utils.NewRTTStats(), 1200, nil)
	require.InDelta(t, 0.08, c.multiplicativeIncrease(0), 1e-9)
	require.InDelta(t, 0.16, c.multiplicativeIncrease(time.Second), 1e-9)
	require.InDelta(t, gccMaxMultiplicativeInc, c.multiplicativeIncrease(10*time.Second), 1e-9)
}

func TestGCCRecoversAfterCapacityIncrease(t *testing.T) {
	rttStats := utils.NewRTTStats()
	c := NewGCCSender(rttStats, 1200, nil)
	start := monotime.Now()
	var pn protocol.PacketNumber
	interval := 9600 * time.Microsecond
	stable := func(time.Duration) time.Duration { return 40 * time.Millisecond }
	gccDrive(c, rttStats, start, &pn, 2*time.Second, interval, stable, 0)
	gccDrive(c, rttStats, start, &pn, time.Second, interval, func(t time.Duration) time.Duration {
		return 40*time.Millisecond + (t-2*time.Second)/10
	}, 2*time.Second)
	require.GreaterOrEqual(t, c.capacityAvg, 0.0)
	low := c.PacingRate()
	// app sends at the target rate, delay is stable again
	offset := 3 * time.Second
	for range 50 {
		iv := time.Duration(float64(time.Second) * 1200 * 8 / float64(c.PacingRate()))
		gccDrive(c, rttStats, start, &pn, 100*time.Millisecond, iv, func(time.Duration) time.Duration { return 40 * time.Millisecond }, offset)
		offset += 100 * time.Millisecond
	}
	require.Less(t, c.capacityAvg, 0.0)
	require.Greater(t, c.PacingRate(), 2*low)
}

func TestGCCIgnoresLossesBeforeDecrease(t *testing.T) {
	rttStats := utils.NewRTTStats()
	c := NewGCCSender(rttStats, 1200, nil)
	start := monotime.Now()
	var pn protocol.PacketNumber
	interval := 9600 * time.Microsecond
	stable := func(time.Duration) time.Duration { return 40 * time.Millisecond }
	gccDrive(c, rttStats, start, &pn, time.Second, interval, stable, 0)
	for i := range 30 {
		c.OnCongestionEvent(pn - 1 - protocol.PacketNumber(i))
	}
	gccDrive(c, rttStats, start, &pn, 200*time.Millisecond, interval, stable, time.Second)
	afterFirst := c.PacingRate()
	// more losses of packets sent before the decrease
	for i := range 30 {
		c.OnCongestionEvent(protocol.PacketNumber(80 + i))
	}
	gccDrive(c, rttStats, start, &pn, 300*time.Millisecond, interval, stable, 1200*time.Millisecond)
	require.GreaterOrEqual(t, c.PacingRate(), afterFirst)
}

func TestGCCDetectsModerateOveruseQuickly(t *testing.T) {
	rttStats := utils.NewRTTStats()
	c := NewGCCSender(rttStats, 1200, nil)
	start := monotime.Now()
	var pn protocol.PacketNumber
	interval := 7680 * time.Microsecond // 1.25 Mbit/s
	gccDrive(c, rttStats, start, &pn, 2*time.Second, interval, func(time.Duration) time.Duration { return 40 * time.Millisecond }, 0)
	require.True(t, c.lastDecrease.IsZero())
	// 5% overload: queue grows by 50 ms per second
	gccDrive(c, rttStats, start, &pn, 250*time.Millisecond, interval, func(t time.Duration) time.Duration {
		return 40*time.Millisecond + (t-2*time.Second)/20
	}, 2*time.Second)
	require.False(t, c.lastDecrease.IsZero())
}

func TestGCCBacklogSendRateBounded(t *testing.T) {
	c := NewGCCSender(utils.NewRTTStats(), 1200, nil)
	target := c.PacingRate()
	start := monotime.Now()
	now := start
	var sent protocol.ByteCount
	var pn protocol.PacketNumber
	for now.Sub(start) < time.Second {
		if c.HasPacingBudget(now) {
			c.OnPacketSent(now, pn, 1200, true)
			pn++
			sent += 1200
			continue
		}
		next := c.TimeUntilSend()
		require.True(t, next.After(now))
		now = next
	}
	bucket := protocol.ByteCount(float64(target) / 8 * gccRateBucket.Seconds())
	require.InDelta(t, gccRateBucketFactor*float64(target)/8, float64(sent-bucket), 2*1200)
}

func TestGCCPacingInvariant(t *testing.T) {
	// synctest bubbles use negative monotonic times
	for _, start := range []monotime.Time{monotime.Now(), monotime.Time(-849992393932216677)} {
		c := NewGCCSender(utils.NewRTTStats(), 1200, nil)
		now := start
		var pn protocol.PacketNumber
		for range 1000 {
			if c.HasPacingBudget(now) {
				c.OnPacketSent(now, pn, 1200, true)
				pn++
				continue
			}
			next := c.TimeUntilSend()
			require.False(t, next.IsZero())
			require.True(t, next.After(now))
			now = next
			require.True(t, c.HasPacingBudget(now))
		}
	}
}

func TestGCCStandingQueue(t *testing.T) {
	rttStats := utils.NewRTTStats()
	c := NewGCCSender(rttStats, 1200, nil)
	start := monotime.Now()
	var pn protocol.PacketNumber
	interval := 9600 * time.Microsecond
	gccDrive(c, rttStats, start, &pn, time.Second, interval, func(time.Duration) time.Duration { return 40 * time.Millisecond }, 0)
	require.True(t, c.lastDecrease.IsZero())
	before := c.PacingRate()
	// full buffer: RTT is high but flat, so the trendline sees no gradient
	gccDrive(c, rttStats, start, &pn, 500*time.Millisecond, interval, func(time.Duration) time.Duration { return 100 * time.Millisecond }, time.Second)
	require.Equal(t, usageNormal, c.trendline.Usage())
	require.False(t, c.lastDecrease.IsZero())
	require.Less(t, c.PacingRate(), before)
	// a queue below the threshold isn't a standing queue
	c2 := NewGCCSender(utils.NewRTTStats(), 1200, nil)
	pn = 0
	gccDrive(c2, c2.rttStats, start, &pn, time.Second, interval, func(time.Duration) time.Duration { return 40 * time.Millisecond }, 0)
	gccDrive(c2, c2.rttStats, start, &pn, 500*time.Millisecond, interval, func(time.Duration) time.Duration { return 60 * time.Millisecond }, time.Second)
	require.False(t, c2.standingQueue())
}

// gccDriveLink sends 1200 byte packets at the sender's target rate through a FIFO
// bottleneck with the given rate and base RTT, and feeds the RTT samples back.
func gccDriveLink(c *gccSender, rttStats *utils.RTTStats, start monotime.Time, d time.Duration, link func(time.Duration) uint64, baseRTT time.Duration) {
	var pn protocol.PacketNumber
	var lastDeparture time.Duration
	for t := time.Duration(0); t < d; {
		serialization := time.Duration(1200 * 8 * uint64(time.Second) / link(t))
		departure := max(t, lastDeparture) + serialization
		lastDeparture = departure
		rtt := departure - t + baseRTT
		sendTime := start.Add(t)
		c.OnPacketSent(sendTime, pn, 1200, true)
		rttStats.UpdateRTT(rtt, 0)
		c.OnRTTSample(sendTime, sendTime.Add(rtt), rtt)
		c.OnPacketAcked(pn, 1200, 0)
		pn++
		t += time.Duration(1200 * 8 * uint64(time.Second) / c.PacingRate())
	}
}

func TestGCCKeepsCapacityEstimateWhileLinkLimited(t *testing.T) {
	rttStats := utils.NewRTTStats()
	c := NewGCCSender(rttStats, 1200, nil)
	gccDriveLink(c, rttStats, monotime.Now(), 8*time.Second, func(time.Duration) uint64 { return 1_000_000 }, 40*time.Millisecond)
	require.False(t, c.lastDecrease.IsZero())
	require.GreaterOrEqual(t, c.capacityAvg, 0.0)
	require.InDelta(t, 1000, c.capacityAvg, 150)
}

func TestGCCLinkStepUp(t *testing.T) {
	rttStats := utils.NewRTTStats()
	c := NewGCCSender(rttStats, 1200, nil)
	link := func(t time.Duration) uint64 {
		if t < 5*time.Second {
			return 625_000
		}
		return 1_250_000
	}
	gccDriveLink(c, rttStats, monotime.Now(), 9*time.Second, link, 40*time.Millisecond)
	// within 4 s of the step up, the rate recovers to at least 75% of the new capacity
	require.Greater(t, c.PacingRate(), uint64(937_500))
}

func TestGCCCapacityEstimateFollowsStepDown(t *testing.T) {
	rttStats := utils.NewRTTStats()
	c := NewGCCSender(rttStats, 1200, nil)
	link := func(t time.Duration) uint64 {
		if t < 5*time.Second {
			return 1_250_000
		}
		return 625_000
	}
	gccDriveLink(c, rttStats, monotime.Now(), 8*time.Second, link, 40*time.Millisecond)
	require.InDelta(t, 625, c.capacityAvg, 60)
}
