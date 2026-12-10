package congestion

import (
	"testing"

	"github.com/quic-go/quic-go/internal/utils"

	"github.com/stretchr/testify/require"
)

func TestCongestionControlNames(t *testing.T) {
	require.NoError(t, ValidateName(""))
	require.Error(t, ValidateName("cubic"))
	require.IsType(t, &renoSender{}, New("", utils.NewRTTStats(), 1200, nil))
	require.Equal(t, "newreno", QlogName(""))
	names := Names()
	require.Greater(t, len(names), 1)
	for _, name := range names {
		require.NoError(t, ValidateName(name))
		if IsReno(name) {
			continue
		}
		require.IsType(t, &ccaSender{}, New(name, utils.NewRTTStats(), 1200, nil))
		require.Equal(t, name, QlogName(name))
	}
}
