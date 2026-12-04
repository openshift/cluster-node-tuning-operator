package utils

import "testing"

func TestKnownIssueJiraShouldSkip(t *testing.T) {
	tests := []struct {
		name       string
		status     string
		resolution string
		want       bool
	}{
		{name: "new issue", status: "New", want: true},
		{name: "assigned issue", status: "Assigned", want: true},
		{name: "in progress issue", status: "In Progress", want: true},
		{name: "on qa issue", status: "ON_QA", want: true},
		{name: "reopened with stale won't do resolution", status: "Reopened", resolution: "Won't Do", want: true},
		{name: "verified issue", status: "Verified", want: false},
		{name: "verified with stale won't do resolution", status: "Verified", resolution: "Won't Do", want: false},
		{name: "done with stale won't do resolution", status: "Done", resolution: "Won't Do", want: false},
		{name: "closed done issue", status: "Closed", resolution: "Done-Errata", want: false},
		{name: "closed done work", status: "Closed", resolution: "Done", want: false},
		{name: "closed won't fix issue", status: "Closed", resolution: "Won't Fix", want: true},
		{name: "closed won't do issue", status: "Closed", resolution: "Won't Do", want: true},
		{name: "closed can't do issue", status: "Closed", resolution: "Can't Do", want: true},
		{name: "closed declined issue", status: "Closed", resolution: "Declined", want: true},
		{name: "closed wontfix issue", status: "Closed", resolution: "WONTFIX", want: true},
		{name: "closed cannot reproduce issue", status: "Closed", resolution: "Cannot Reproduce", want: false},
		{name: "closed duplicate issue", status: "Closed", resolution: "Duplicate", want: false},
		{name: "closed not a bug issue", status: "Closed", resolution: "Not a Bug", want: false},
		{name: "closed mirror orphan issue", status: "Closed", resolution: "MirrorOrphan", want: false},
		{name: "closed obsolete issue", status: "Closed", resolution: "Obsolete", want: false},
		{name: "closed test pending issue", status: "Closed", resolution: "Test Pending", want: false},
		{name: "unknown status", status: "", want: false},
		{name: "unknown status with won't do resolution", status: "", resolution: "Won't Do", want: false},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := knownIssueJiraShouldSkip(tt.status, tt.resolution); got != tt.want {
				t.Errorf("knownIssueJiraShouldSkip(%q, %q) = %v, want %v", tt.status, tt.resolution, got, tt.want)
			}
		})
	}
}
