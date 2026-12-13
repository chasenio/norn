package types

import "context"

// PickStrategy controls how a cherry-picked commit is applied to a target branch.
type PickStrategy string

const (
	// PickStrategyAuto tries a fast-forward direct ref update first (force=false),
	// and falls back to opening a cherry-pick PR if the target branch is protected.
	PickStrategyAuto PickStrategy = "auto"
	// PickStrategyDirect performs a fast-forward direct ref update only (never force-pushes).
	PickStrategyDirect PickStrategy = "direct"
	// PickStrategyPR always keeps the cherry-pick branch and opens a pull request.
	PickStrategyPR PickStrategy = "pr"
)

type Option struct {
	SHA            string
	Branch         string
	Prefix         string
	Strategy       PickStrategy
	MergeRequestID string
	FromBranch     string
	MaxRetries     int
}

// CherryPickOutcome describes the result of a successful cherry-pick onto a target branch.
type CherryPickOutcome struct {
	Mode        PickStrategy
	CommitSHA   string
	PullRequest string
	PRNumber    int
	HeadBranch  string
}

type CherryService interface {
	CherryPick(ctx context.Context, repo string, opt *Option) error
}

// CherryOutcomeService is an optional extension of CherryService that returns
// structured outcome details (e.g., created PR URL when falling back to PR mode).
type CherryOutcomeService interface {
	CherryPickWithOutcome(ctx context.Context, repo string, opt *Option) (*CherryPickOutcome, error)
}
