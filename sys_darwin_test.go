package main

import "testing"

func TestPlist(t *testing.T) {
	p := tmp + "/x.plist"
	write(p, string(must(plistText(agentJobs[1], "/a & b/cow", "t"))))
	equal(t, sh(tmp, "plutil", "-extract", "ProgramArguments", "json", "-o", "-", p), `["\/a & b\/cow","--repo","t","tick"]`)
}
