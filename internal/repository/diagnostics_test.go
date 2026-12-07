package repository

import (
	"testing"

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
