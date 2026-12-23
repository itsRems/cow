package main

// PR state for many branches in one GitHub GraphQL call.

import (
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"time"
)

type pullRequest struct {
	Number     int        `json:"number"`
	State      string     `json:"state"`
	HeadRefOid string     `json:"headRefOid"`
	MergedAt   *time.Time `json:"mergedAt"`
	ClosedAt   *time.Time `json:"closedAt"`
	URL        string     `json:"url"`
}

type prCache struct {
	At       int64                  `json:"at"`
	Branches map[string]pullRequest `json:"branches"`
}

// endedFor is how long ago a PR merged or closed. False when it is open.
func (p pullRequest) endedFor() (time.Duration, bool) {
	at := p.MergedAt
	if at == nil {
		at = p.ClosedAt
	}
	if at == nil || (p.State != "MERGED" && p.State != "CLOSED") {
		return 0, false
	}
	return time.Since(*at), true
}

func (p pullRequest) String() string {
	return fmt.Sprintf("#%d %s", p.Number, strings.ToLower(p.State))
}

// lookupPRs finds each branch's newest PR. A var so a test can answer for GitHub.
var lookupPRs = func(r *Repo, branches []string) (map[string]pullRequest, error) {
	branches = slices.Clone(branches)
	slices.Sort(branches)
	branches = slices.Compact(branches)
	owner, name, ok := strings.Cut(r.Github, "/")
	if !ok {
		return nil, fmt.Errorf("no GitHub repo known for %s", r.Name)
	}
	out := map[string]pullRequest{}
	for chunk := range slices.Chunk(branches, 60) { // well under GraphQL's node limits
		var q strings.Builder
		fmt.Fprintf(&q, "query { repository(owner: %s, name: %s) {", jsonText(owner), jsonText(name))
		for i, b := range chunk {
			fmt.Fprintf(&q, " b%d: pullRequests(headRefName: %s, first: 1, orderBy: {field: CREATED_AT, "+
				"direction: DESC}) { nodes { number state headRefOid mergedAt closedAt url } }", i, jsonText(b))
		}
		q.WriteString(" } }")
		res, err := run(r.ctx, cmdOpts{timeout: time.Minute, input: q.String()},
			"gh", "api", "graphql", "-F", "query=@-")
		if err != nil {
			return nil, err
		}
		var answer struct {
			Data struct {
				Repository map[string]struct{ Nodes []pullRequest }
			}
		}
		if err := json.Unmarshal([]byte(res.out), &answer); err != nil {
			return nil, err
		}
		if answer.Data.Repository == nil {
			return nil, fmt.Errorf("GitHub knows no repo %s", r.Github)
		}
		for i, b := range chunk {
			if n := answer.Data.Repository[fmt.Sprintf("b%d", i)].Nodes; len(n) > 0 {
				out[b] = n[0]
			}
		}
	}
	return out, nil
}
