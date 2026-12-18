package create //nolint:testpackage // exercises the unexported TTL conversion

import (
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func TestTTLSecondsRoundsUpSoAPositiveTTLStaysFinite(t *testing.T) {
	for ttl, want := range map[time.Duration]uint64{
		0:                       0,
		500 * time.Millisecond:  1,
		time.Nanosecond:         1,
		time.Second:             1,
		1500 * time.Millisecond: 2,
		time.Hour:               3600,
	} {
		require.Equal(t, want, ttlSeconds(ttl), ttl.String())
	}
}
