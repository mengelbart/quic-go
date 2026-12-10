package congestion

import (
	"testing"

	"github.com/mengelbart/cca/copa"
	"github.com/mengelbart/cca/gcc"

	"github.com/quic-go/quic-go/internal/utils"

	"github.com/stretchr/testify/require"
)

func TestCongestionControlNames(t *testing.T) {
	require.NoError(t, ValidateName(""))
	require.NoError(t, ValidateName(Reno))
	require.NoError(t, ValidateName(GCC))
	require.NoError(t, ValidateName(Copa))
	require.Error(t, ValidateName("cubic"))
	require.IsType(t, &renoSender{}, New("", utils.NewRTTStats(), 1200, nil))
	require.IsType(t, &gcc.Sender{}, New(GCC, utils.NewRTTStats(), 1200, nil).(*ccaSender).cc)
	require.IsType(t, &copa.Sender{}, New(Copa, utils.NewRTTStats(), 1200, nil).(*ccaSender).cc)
}
