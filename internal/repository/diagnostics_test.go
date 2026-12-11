package repository

import (
	"testing"

	hraft "github.com/hashicorp/raft"
	"gotest.tools/v3/assert"
)

// TestParseRaftTerm covers the operational error paths of the Raft term stat:
// a missing stat must never surface as a silent zero, and a malformed value
// must report the raw string it rejected.
func TestParseRaftTerm(t *testing.T) {
	tests := []struct {
		name    string
		raw     string
		want    uint64
		wantErr string
	}{
		{name: "missing stat", raw: "", wantErr: "read raft term: missing from node stats"},
		{name: "valid term", raw: "7", want: 7},
		{name: "large term", raw: "18446744073709551615", want: 18446744073709551615},
		{name: "malformed term", raw: "not-a-number", wantErr: `read raft term "not-a-number"`},
		{name: "negative term", raw: "-1", wantErr: `read raft term "-1"`},
		{name: "overflowing term", raw: "18446744073709551616", wantErr: `read raft term "18446744073709551616"`},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			term, err := parseRaftTerm(tc.raw)
			if tc.wantErr != "" {
				assert.Assert(t, err != nil, "expected an operational error")
				assert.ErrorContains(t, err, tc.wantErr)
				return
			}
			assert.NilError(t, err)
			assert.Equal(t, term, tc.want)
		})
	}
}

// TestScanCommittedConfiguration proves the committed view comes from log
// entries at or below commit_index and never from a later, uncommitted
// configuration entry.
func TestScanCommittedConfiguration(t *testing.T) {
	logs := hraft.NewInmemStore()
	committed := hraft.Configuration{Servers: []hraft.Server{
		{Suffrage: hraft.Voter, ID: "sts-0", Address: "sts-0:6001"},
		{Suffrage: hraft.Voter, ID: "sts-1", Address: "sts-1:6001"},
	}}
	uncommitted := hraft.Configuration{Servers: []hraft.Server{
		{Suffrage: hraft.Voter, ID: "sts-0", Address: "sts-0:6001"},
	}}
	assert.NilError(t, logs.StoreLogs([]*hraft.Log{
		{Index: 1, Term: 1, Type: hraft.LogCommand, Data: []byte(`{}`)},
		{Index: 2, Term: 1, Type: hraft.LogConfiguration, Data: hraft.EncodeConfiguration(committed)},
		{Index: 3, Term: 1, Type: hraft.LogCommand, Data: []byte(`{}`)},
		// Index 4 is the removal entry and is NOT committed at commit=3.
		{Index: 4, Term: 1, Type: hraft.LogConfiguration, Data: hraft.EncodeConfiguration(uncommitted)},
	}))

	index, cfg, err := scanCommittedConfiguration(logs, 3)
	assert.NilError(t, err)
	assert.Equal(t, index, uint64(2))
	assert.Equal(t, len(cfg.Servers), 2, "the committed view must still contain the removed server")

	index, cfg, err = scanCommittedConfiguration(logs, 4)
	assert.NilError(t, err)
	assert.Equal(t, index, uint64(4))
	assert.Equal(t, len(cfg.Servers), 1)

	_, _, err = scanCommittedConfiguration(logs, 0)
	assert.ErrorContains(t, err, "no retained log entry")

	// A truncated log that no longer holds the configuration entry must report
	// unavailability rather than substitute the latest configuration.
	assert.NilError(t, logs.DeleteRange(1, 3))
	_, _, err = scanCommittedConfiguration(logs, 3)
	assert.ErrorContains(t, err, "no retained log entry")
}

// TestNewRaftConfigViewSelfPresent covers the allowlisted self-presence flag
// used to decide whether a draining node observed its own removal.
func TestNewRaftConfigViewSelfPresent(t *testing.T) {
	cfg := hraft.Configuration{Servers: []hraft.Server{
		{Suffrage: hraft.Voter, ID: "sts-0", Address: "sts-0:6001"},
		{Suffrage: hraft.Nonvoter, ID: "sts-1", Address: "sts-1:6001"},
	}}
	present := newRaftConfigView("get_configuration", 0, cfg, "sts-0")
	assert.Assert(t, present.Available)
	assert.Assert(t, present.SelfPresent)
	assert.Equal(t, len(present.Members), 2)

	absent := newRaftConfigView("log_store", 9, cfg, "sts-2")
	assert.Assert(t, absent.SelfPresent == false)
	assert.Equal(t, absent.Index, uint64(9))
	assert.Equal(t, absent.Members[1].Suffrage, "Nonvoter")

	unavailable := configViewFromScanResult(0, hraft.Configuration{}, false, "no configuration entry", "sts-0")
	assert.Assert(t, unavailable.Available == false)
	assert.Equal(t, unavailable.Error, "no configuration entry")
}
