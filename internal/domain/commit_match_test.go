package domain

import "testing"

func TestCommitMatchesSHA(t *testing.T) {
	const full = "0123456789abcdef0123456789abcdef01234567"
	tests := []struct {
		name   string
		commit string
		sha    string
		want   bool
	}{
		{name: "exact", commit: full, sha: full, want: true},
		{name: "exact mixed case", commit: "ABCDEF0123456789ABCDEF0123456789ABCDEF01", sha: "abcdef0123456789abcdef0123456789abcdef01", want: true},
		{name: "seven-char prefix", commit: "0123456", sha: full, want: true},
		{name: "twelve-char prefix", commit: "0123456789ab", sha: full, want: true},
		{name: "six-char prefix rejected", commit: "012345", sha: full, want: false},
		{name: "different commit", commit: "fedcba9876543210fedcba9876543210fedcba98", sha: full, want: false},
		{name: "commit longer than sha", commit: full + "00", sha: full, want: false},
		{name: "empty commit", commit: "", sha: full, want: false},
		{name: "empty sha", commit: full, sha: "", want: false},
		{name: "whitespace trimmed", commit: " 0123456789ab ", sha: " " + full + " ", want: true},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if got := CommitMatchesSHA(tc.commit, tc.sha); got != tc.want {
				t.Fatalf("CommitMatchesSHA(%q, %q) = %v, want %v", tc.commit, tc.sha, got, tc.want)
			}
		})
	}
}
