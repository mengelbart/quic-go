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
