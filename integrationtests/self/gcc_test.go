package self_test

import (
	"context"
	"io"
	"net"
	"testing"
	"testing/synctest"
	"time"

	"github.com/quic-go/quic-go"
	"github.com/quic-go/quic-go/testutils/simnet"

	"github.com/stretchr/testify/require"
)

// TestGCCBulkTransfer checks that a backlogged sender using gcc fills a 1.25 Mbit/s link
// without building a large queue.
func TestGCCBulkTransfer(t *testing.T) { testDelayBasedBulkTransfer(t, "gcc") }

// TestCopaBulkTransfer is TestGCCBulkTransfer for copa.
func TestCopaBulkTransfer(t *testing.T) { testDelayBasedBulkTransfer(t, "copa") }

func testDelayBasedBulkTransfer(t *testing.T, cc string) {
	synctest.Test(t, func(t *testing.T) {
		n := &simnet.Simnet{Router: &simnet.PerfectRouter{}}
		defer n.Close()
		clientConn := n.NewEndpoint(&net.UDPAddr{IP: net.ParseIP("1.0.0.1"), Port: 9001},
			simnet.NodeBiDiLinkSettings{Latency: 20 * time.Millisecond, Uplink: simnet.LinkSettings{Bandwidth: 1_250_000}})
		defer clientConn.Close()
		serverConn := n.NewEndpoint(&net.UDPAddr{IP: net.ParseIP("1.0.0.2"), Port: 9002},
			simnet.NodeBiDiLinkSettings{Latency: 20 * time.Millisecond})
		defer serverConn.Close()
		ln, err := quic.Listen(serverConn, getTLSConfig(), getQuicConfig(nil))
		require.NoError(t, err)
		defer ln.Close()
		conn, err := quic.Dial(context.Background(), clientConn, ln.Addr(), getTLSClientConfig(), getQuicConfig(&quic.Config{CongestionControl: cc}))
		require.NoError(t, err)
		defer conn.CloseWithError(0, "")
		sconn, err := ln.Accept(context.Background())
		require.NoError(t, err)
		const size = 1 << 20
		go func() {
			str, _ := conn.OpenUniStream()
			str.Write(make([]byte, size))
			str.Close()
		}()
		str, err := sconn.AcceptUniStream(context.Background())
		require.NoError(t, err)
		start := time.Now()
		received, err := io.Copy(io.Discard, str)
		require.NoError(t, err)
		require.Equal(t, int64(size), received)
		throughput := float64(size*8) / time.Since(start).Seconds()
		stats := conn.ConnectionStats()
		t.Logf("throughput %.2f Mbit/s, smoothed RTT %s, %d packets lost", throughput/1e6, stats.SmoothedRTT, stats.PacketsLost)
		require.Greater(t, throughput, 0.8*1_250_000)
		require.Less(t, stats.SmoothedRTT, 40*time.Millisecond+30*time.Millisecond)
	})
}
