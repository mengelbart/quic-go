package congestion

import (
	"testing"
	"time"

	"github.com/quic-go/quic-go/internal/monotime"
	"github.com/quic-go/quic-go/internal/utils"

	"github.com/stretchr/testify/require"
)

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
