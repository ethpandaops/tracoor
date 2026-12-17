package indexer

import (
	"testing"
	"time"

	"github.com/ethpandaops/beacon/pkg/human"
	"github.com/stretchr/testify/require"
)

func TestConfigValidateCheckpointStates(t *testing.T) {
	hours := func(h int) human.Duration { return human.Duration{Duration: time.Duration(h) * time.Hour} }

	cases := []struct {
		name    string
		states  human.Duration
		hold    CheckpointStatesConfig
		wantErr string
	}{
		{name: "off", states: hours(168), hold: CheckpointStatesConfig{}},
		{name: "longer than the state retention", states: hours(168), hold: CheckpointStatesConfig{Retention: hours(17520), IntervalSlots: 8192}},
		{name: "as long as the state retention", states: hours(168), hold: CheckpointStatesConfig{Retention: hours(168), IntervalSlots: 8192}},
		{
			name:    "shorter than the state retention",
			states:  hours(168),
			hold:    CheckpointStatesConfig{Retention: hours(24), IntervalSlots: 8192},
			wantErr: "checkpointStates.retention 24h0m0s is shorter than retention.beaconStates 168h0m0s",
		},
		{
			name:    "no interval",
			states:  hours(1),
			hold:    CheckpointStatesConfig{Retention: hours(24)},
			wantErr: "checkpointStates.intervalSlots must be between 1 and 9223372036854775807",
		},
	}

	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			config := &Config{Retention: RetentionConfig{BeaconStates: c.states}, CheckpointStates: c.hold}

			err := config.Validate()
			if c.wantErr == "" {
				require.NoError(t, err)

				return
			}

			require.EqualError(t, err, c.wantErr)
		})
	}
}
