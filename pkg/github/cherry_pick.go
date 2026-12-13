package github

import (
	"context"
	"fmt"
	"net/http"
	"strings"
	"time"

	"github.com/chasenio/norn/pkg/types"
	tp "github.com/chasenio/norn/pkg/types"
	gh "github.com/google/go-github/v62/github"
	"github.com/sirupsen/logrus"
)

const (
	defaultBranchPrefix = "cherry-pick"
	defaultMaxRetries   = 3
	defaultRetryDelay   = 500 * time.Millisecond
)

var (
	_ tp.CherryService        = (*CherryPickService)(nil)
	_ tp.CherryOutcomeService = (*CherryPickService)(nil)
)

type CherryPickService struct {
	client     *gh.Client
	retryDelay time.Duration
}

type RepoOption struct {
	Owner string
	Repo  string
}

func NewCherryPickService(client *gh.Client) *CherryPickService {
	return &CherryPickService{
		client:     client,
		retryDelay: defaultRetryDelay,
	}
}

func parseRepo(repo string) (*RepoOption, error) {
	// parse "kentio/norn" 字符串分割
	parts := strings.Split(repo, "/")
	if len(parts) != 2 || parts[0] == "" || parts[1] == "" {
		return nil, fmt.Errorf("invalid repo: %s", repo)
	}
	return &RepoOption{
		Owner: parts[0],
		Repo:  parts[1],
	}, nil
}

func (c *CherryPickService) CherryPick(ctx context.Context, repo string, opt *tp.Option) error {
	_, err := c.CherryPickWithOutcome(ctx, repo, opt)
	return err
}

func (c *CherryPickService) CherryPickWithOutcome(ctx context.Context, repo string, opt *tp.Option) (*tp.CherryPickOutcome, error) {
	if opt == nil || opt.Branch == "" || opt.SHA == "" {
		return nil, types.ErrInvalidOptions
	}
	repoOpt, err := parseRepo(repo)
	if err != nil {
		return nil, err
	}

	prefix := defaultBranchPrefix
	if opt.Prefix != "" {
		prefix = opt.Prefix
	}
	strategy := opt.Strategy
	if strategy == "" {
		strategy = tp.PickStrategyAuto
	}
	maxRetries := opt.MaxRetries
	if maxRetries <= 0 {
		maxRetries = defaultMaxRetries
	}

	// 需要 cherry-pick 的 commit（源 commit 不可变，只查一次）
	sourceCommit, _, err := c.client.Git.GetCommit(ctx, repoOpt.Owner, repoOpt.Repo, opt.SHA)
	if err != nil {
		logrus.Errorf("get source commit %s error: %v", opt.SHA, err)
		return nil, err
	}
	if len(sourceCommit.Parents) == 0 || sourceCommit.Parents[0] == nil || sourceCommit.Parents[0].GetSHA() == "" {
		return nil, tp.ErrNoParentCommit
	}

	delay := c.retryDelay
	if delay <= 0 {
		delay = defaultRetryDelay
	}

	var lastErr error
	for attempt := 1; attempt <= maxRetries; attempt++ {
		outcome, retryable, err := c.cherryPickOnce(ctx, repoOpt, opt, sourceCommit, prefix, strategy)
		if err == nil {
			return outcome, nil
		}
		lastErr = err
		if !retryable || attempt == maxRetries {
			return nil, lastErr
		}
		logrus.Warnf("cherry-pick %s to %s attempt %d/%d hit non-fast-forward, retrying: %v",
			opt.SHA, opt.Branch, attempt, maxRetries, err)
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-time.After(delay * time.Duration(attempt)):
		}
	}
	return nil, lastErr
}

func (c *CherryPickService) cherryPickOnce(
	ctx context.Context,
	repoOpt *RepoOption,
	opt *tp.Option,
	sourceCommit *gh.Commit,
	prefix string,
	strategy tp.PickStrategy,
) (*tp.CherryPickOutcome, bool, error) {
	// get target ref details
	targetRef, refResp, err := c.client.Git.GetRef(ctx, repoOpt.Owner, repoOpt.Repo, "refs/heads/"+opt.Branch)
	if err != nil {
		if refResp != nil && refResp.StatusCode == http.StatusNotFound {
			return nil, false, tp.NotFound
		}
		return nil, false, err
	}

	// get target latest commit details
	latestCommit, _, err := c.client.Git.GetCommit(ctx, repoOpt.Owner, repoOpt.Repo, targetRef.Object.GetSHA())
	if err != nil {
		logrus.Errorf("get target commit %s error: %v", targetRef.Object.GetSHA(), err)
		return nil, false, err
	}

	shortSHA := opt.SHA
	if len(shortSHA) > 9 {
		shortSHA = shortSHA[:9]
	}
	tempBranch := fmt.Sprintf("%s/%s/%s", prefix, shortSHA, opt.Branch)
	tempRef := "refs/heads/" + tempBranch

	keepTempRef := false
	defer func() {
		if keepTempRef {
			return
		}
		_, delErr := c.client.Git.DeleteRef(ctx, repoOpt.Owner, repoOpt.Repo, tempRef)
		if delErr != nil {
			logrus.Errorf("Failed to delete temporary ref %s: %v", tempRef, delErr)
		}
	}()

	if err := c.createOrResetTempRef(ctx, repoOpt, tempRef, targetRef.Object.GetSHA()); err != nil {
		logrus.Errorf("Failed to prepare temporary ref %s: %v", tempRef, err)
		return nil, false, err
	}

	// 创建一个新的 sibling commit
	siblingCommit, _, err := c.client.Git.CreateCommit(ctx, repoOpt.Owner, repoOpt.Repo, &gh.Commit{
		Author:    sourceCommit.Author,
		Committer: sourceCommit.Committer,
		Message:   gh.String(fmt.Sprintf("Sibling of %s", sourceCommit.GetSHA())),
		Tree:      &gh.Tree{SHA: latestCommit.Tree.SHA},
		Parents:   []*gh.Commit{{SHA: sourceCommit.Parents[0].SHA}},
	}, nil)
	if err != nil {
		logrus.Errorf("Failed to create sibling commit: %v", err)
		return nil, false, err
	}

	// update temp ref to sibling commit (temp branch only, never target branch)
	_, _, err = c.client.Git.UpdateRef(ctx, repoOpt.Owner, repoOpt.Repo, &gh.Reference{
		Ref: gh.String(tempRef),
		Object: &gh.GitObject{
			SHA: siblingCommit.SHA,
		},
	}, true)
	if err != nil {
		logrus.Errorf("Failed to update temp ref %s: %v", tempRef, err)
		return nil, false, err
	}

	// merge pick commit to temp branch
	mergeSha, err := c.Merge(ctx, &MergeOption{
		Owner: repoOpt.Owner,
		Repo:  repoOpt.Repo,
		Base:  tempRef,
		SHA:   opt.SHA,
	})
	if err != nil {
		return nil, false, err
	}

	// clone committer metadata safely without mutating sourceCommit
	var committer *gh.CommitAuthor
	if sourceCommit.Committer != nil {
		copied := *sourceCommit.Committer
		copied.Date = &gh.Timestamp{Time: time.Now()}
		committer = &copied
	} else if sourceCommit.Author != nil {
		copied := *sourceCommit.Author
		copied.Date = &gh.Timestamp{Time: time.Now()}
		committer = &copied
	}

	short7 := sourceCommit.GetSHA()
	if len(short7) > 7 {
		short7 = short7[:7]
	}
	message := fmt.Sprintf("%s\n\n(cherry picked from commit %s)", sourceCommit.GetMessage(), short7)
	commit := &gh.Commit{
		Author:    sourceCommit.Author,
		Committer: committer,
		Message:   gh.String(message),
		Tree:      &gh.Tree{SHA: mergeSha, Truncated: gh.Bool(false)},
		Parents:   []*gh.Commit{{SHA: latestCommit.SHA}},
	}
	newCommit, _, err := c.client.Git.CreateCommit(ctx, repoOpt.Owner, repoOpt.Repo, commit, nil)
	if err != nil {
		logrus.Errorf("creating final cherry-pick commit failed: %v", err)
		return nil, false, err
	}

	// update temp ref to the final cherry-pick commit (clean single-commit diff over latestCommit)
	_, _, err = c.client.Git.UpdateRef(ctx, repoOpt.Owner, repoOpt.Repo, &gh.Reference{
		Ref: gh.String(tempRef),
		Object: &gh.GitObject{
			SHA: newCommit.SHA,
		},
	}, true)
	if err != nil {
		logrus.Errorf("update temp branch %s error: %v", tempRef, err)
		return nil, false, err
	}

	if strategy == tp.PickStrategyPR {
		pr, prErr := c.ensureCherryPickPR(ctx, repoOpt, opt, sourceCommit, tempBranch)
		if prErr != nil {
			return nil, false, prErr
		}
		keepTempRef = true
		return &tp.CherryPickOutcome{
			Mode:        tp.PickStrategyPR,
			CommitSHA:   newCommit.GetSHA(),
			PullRequest: pr.GetHTMLURL(),
			PRNumber:    pr.GetNumber(),
			HeadBranch:  tempBranch,
		}, false, nil
	}

	// Update target branch STRICTLY with force=false to guarantee fast-forward
	// and never overwrite concurrent commits pushed to the target branch.
	_, updateResp, err := c.client.Git.UpdateRef(ctx, repoOpt.Owner, repoOpt.Repo, &gh.Reference{
		Ref: targetRef.Ref,
		Object: &gh.GitObject{
			SHA: newCommit.SHA,
		},
	}, false)
	if err == nil {
		return &tp.CherryPickOutcome{
			Mode:      tp.PickStrategyDirect,
			CommitSHA: newCommit.GetSHA(),
		}, false, nil
	}

	if isNotFastForwardError(updateResp, err) {
		return nil, true, fmt.Errorf("%w: %v", tp.ErrNotFastForward, err)
	}

	if isBranchProtectedError(updateResp, err) {
		if strategy == tp.PickStrategyAuto {
			logrus.Infof("target branch %s is protected, falling back to cherry-pick PR from %s", opt.Branch, tempBranch)
			pr, prErr := c.ensureCherryPickPR(ctx, repoOpt, opt, sourceCommit, tempBranch)
			if prErr != nil {
				return nil, false, prErr
			}
			keepTempRef = true
			return &tp.CherryPickOutcome{
				Mode:        tp.PickStrategyPR,
				CommitSHA:   newCommit.GetSHA(),
				PullRequest: pr.GetHTMLURL(),
				PRNumber:    pr.GetNumber(),
				HeadBranch:  tempBranch,
			}, false, nil
		}
		return nil, false, fmt.Errorf("%w: %v", tp.ErrBranchProtected, err)
	}

	logrus.Errorf("update target branch %s error: %v", targetRef.GetRef(), err)
	return nil, false, err
}

func (c *CherryPickService) createOrResetTempRef(ctx context.Context, repoOpt *RepoOption, tempRef, sha string) error {
	_, resp, err := c.client.Git.CreateRef(ctx, repoOpt.Owner, repoOpt.Repo, &gh.Reference{
		Ref: gh.String(tempRef),
		Object: &gh.GitObject{
			SHA: gh.String(sha),
		},
	})
	if err == nil {
		return nil
	}
	if resp != nil && resp.StatusCode == http.StatusUnprocessableEntity &&
		strings.Contains(strings.ToLower(err.Error()), "reference already exists") {
		_, _, updateErr := c.client.Git.UpdateRef(ctx, repoOpt.Owner, repoOpt.Repo, &gh.Reference{
			Ref: gh.String(tempRef),
			Object: &gh.GitObject{
				SHA: gh.String(sha),
			},
		}, true)
		return updateErr
	}
	return err
}

func (c *CherryPickService) ensureCherryPickPR(
	ctx context.Context,
	repoOpt *RepoOption,
	opt *tp.Option,
	sourceCommit *gh.Commit,
	headBranch string,
) (*gh.PullRequest, error) {
	existing, _, err := c.client.PullRequests.List(ctx, repoOpt.Owner, repoOpt.Repo, &gh.PullRequestListOptions{
		State: "open",
		Head:  fmt.Sprintf("%s:%s", repoOpt.Owner, headBranch),
		Base:  opt.Branch,
	})
	if err == nil && len(existing) > 0 {
		return existing[0], nil
	}

	title := buildCherryPickPRTitle(opt.Branch, sourceCommit.GetMessage(), opt.SHA)
	body := buildCherryPickPRBody(opt)
	pr, _, err := c.client.PullRequests.Create(ctx, repoOpt.Owner, repoOpt.Repo, &gh.NewPullRequest{
		Title: gh.String(title),
		Head:  gh.String(headBranch),
		Base:  gh.String(opt.Branch),
		Body:  gh.String(body),
	})
	if err != nil {
		logrus.Errorf("create cherry-pick PR (%s -> %s) error: %v", headBranch, opt.Branch, err)
		return nil, err
	}
	return pr, nil
}

func buildCherryPickPRTitle(targetBranch, commitMessage, sha string) string {
	subject := strings.TrimSpace(strings.Split(commitMessage, "\n")[0])
	if subject == "" {
		short := sha
		if len(short) > 7 {
			short = short[:7]
		}
		subject = "commit " + short
	}
	return fmt.Sprintf("cherry-pick(%s): %s", targetBranch, subject)
}

func buildCherryPickPRBody(opt *tp.Option) string {
	var b strings.Builder
	b.WriteString(fmt.Sprintf("Automated cherry-pick of commit `%s` into `%s`.", opt.SHA, opt.Branch))
	if opt.MergeRequestID != "" {
		b.WriteString(fmt.Sprintf("\n\nSource PR: #%s", opt.MergeRequestID))
	}
	if opt.FromBranch != "" {
		b.WriteString(fmt.Sprintf("\nSource branch: `%s`", opt.FromBranch))
	}
	return b.String()
}

func isNotFastForwardError(resp *gh.Response, err error) bool {
	if err == nil {
		return false
	}
	if resp != nil && resp.StatusCode != http.StatusUnprocessableEntity {
		return false
	}
	msg := strings.ToLower(err.Error())
	return strings.Contains(msg, "not a fast forward") || strings.Contains(msg, "non-fast-forward")
}

func isBranchProtectedError(resp *gh.Response, err error) bool {
	if err == nil {
		return false
	}
	if resp != nil && resp.StatusCode != http.StatusUnprocessableEntity && resp.StatusCode != http.StatusForbidden {
		return false
	}
	msg := strings.ToLower(err.Error())
	patterns := []string{
		"changes must be made through a pull request",
		"protected branch",
		"required status check",
		"repository rule violations",
		"cannot be pushed to",
		"review is required",
	}
	for _, p := range patterns {
		if strings.Contains(msg, p) {
			return true
		}
	}
	return false
}

type MergeOption struct {
	Owner string
	Repo  string
	Base  string
	SHA   string
}

func (c *CherryPickService) Merge(ctx context.Context, opt *MergeOption) (*string, error) {
	logrus.Infof("merge new commit %s to temp branch %s", opt.SHA, opt.Base)
	mergeCommit, mergeResp, err := c.client.Repositories.Merge(ctx, opt.Owner, opt.Repo, &gh.RepositoryMergeRequest{
		Base:          gh.String(opt.Base),
		Head:          gh.String(opt.SHA),
		CommitMessage: gh.String(fmt.Sprintf("Merge %s into %s", opt.SHA, opt.Base)),
	})
	if err != nil {
		// merge conflict (guard mergeResp != nil to prevent panic on network errors)
		if mergeResp != nil && mergeResp.StatusCode == http.StatusConflict && strings.Contains(strings.ToLower(err.Error()), "conflict") {
			logrus.Warnf("merge sha %s to %s conflict: %s in %s/%s", opt.SHA, opt.Base, mergeResp.Status, opt.Owner, opt.Repo)
			return nil, types.ErrConflict
		}
		logrus.Errorf("merge new commit to temp branch error %s: %v", opt.Base, err)
		return nil, err
	}
	if mergeCommit == nil || mergeCommit.Commit == nil || mergeCommit.Commit.Tree == nil || mergeCommit.Commit.Tree.SHA == nil {
		return nil, fmt.Errorf("merge commit tree SHA is missing for %s into %s", opt.SHA, opt.Base)
	}
	return mergeCommit.Commit.Tree.SHA, nil
}
