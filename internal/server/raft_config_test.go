package server

import (
	"testing"
	"time"

	"gotest.tools/v3/assert"
)

func TestValidateRaftTimingsDesiredPeerReapAfter(t *testing.T) {
	validate := func(grace, reap time.Duration) error {
		return validateRaftTimings(grace, 0, reap,
			8760*time.Hour, 168*time.Hour, 262800*time.Hour,
			24*time.Hour, 30*time.Second, 5*time.Second)
	}

	assert.NilError(t, validate(60*time.Second, 0), "zero derives the library default")
	assert.NilError(t, validate(60*time.Second, 120*time.Second))
	assert.ErrorContains(t, validate(60*time.Second, 119*time.Second), "at least 2x --raft-termination-grace-period (2m0s)")
	assert.ErrorContains(t, validate(60*time.Second, -time.Second), "must be >= 0")
	assert.NilError(t, validate(15*time.Second, 30*time.Second))
	assert.ErrorContains(t, validate(15*time.Second, 29*time.Second), "2x --raft-termination-grace-period (30s)")
}
