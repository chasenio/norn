package cherrypick

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/chasenio/norn/internal"
	tp "github.com/chasenio/norn/pkg/types"
	"github.com/sirupsen/logrus"
)

// Service provides cherry-pick operations with configurable templates.
// It manages the creation of summary and result comments for cherry-pick tasks.
type Service struct {
	provider tp.Provider
}

type Options struct {
	SHA      string // commit sha
	Repo     string
	Target   string // target branch
	RepoPath string
	Pr       int
}

type Mode int

const (
	MergeRequest Mode = iota
	CheeryPick
)

type Task struct {
	Repo           string
	Branches       []string // target branches
	From           string   // from branch
	SHA            *string
	MergeRequestID string
	IsSummary      bool // generate summary comment
	PickMode       Mode
	Strategy       tp.PickStrategy // direct | pr | auto (default: auto)
	RepoPath       string
	BranchPrefix   string // branch prefix for temp branch
}

type Status string

const (
	SucceedStatus   Status = "Succeed"
	PRCreatedStatus Status = "PR Created"
	FailedStatus    Status = "Failed"
	PendingStatus   Status = "Pending"
	SkipStatus      Status = "Skip"
)

type TaskResult struct {
	Status Status
	Branch string
	Reason string
}

// CherryPickFailureError is returned when one or more target branches fail to cherry-pick.
// Callers (e.g. background job runners) can inspect HasRetryable to decide whether to retry.
type CherryPickFailureError struct {
	Results      []*TaskResult
	FailedCount  int
	HasRetryable bool
}

func (e *CherryPickFailureError) Error() string {
	var failed []string
	for _, r := range e.Results {
		if r.Status == FailedStatus {
			failed = append(failed, fmt.Sprintf("%s (%s)", r.Branch, r.Reason))
		}
	}
	return fmt.Sprintf("cherry-pick failed for %d branch(es): %s", e.FailedCount, strings.Join(failed, "; "))
}

func (e *CherryPickFailureError) IsRetryable() bool {
	return e.HasRetryable
}

// NewService creates a new cherry-pick service with the given provider.
// It uses default templates. Use NewServiceWithTemplates for custom templates.
func NewService(provider tp.Provider) *Service {
	return &Service{
		provider: provider,
	}
}

func (s *Service) FindCommentWithTask(ctx context.Context, task *Task, flag string) ([]tp.Comment, tp.Comment, error) {
	comments, err := s.provider.Comment().Find(ctx, &tp.FindCommentOption{MergeRequestID: task.MergeRequestID, Repo: task.Repo})
	if err != nil {
		logrus.Warnf("Get merge request comments failed: %s", err)
		return nil, nil, err
	}

	if comment := FindSummaryWithFlag(comments, flag); comment != nil {
		return comments, comment, nil
	}
	return comments, nil, nil
}

func (s *Service) GetSelected(ctx context.Context, task *Task, template *MessageTemplate) ([]string, error) {
	comments, err := s.provider.Comment().Find(ctx, &tp.FindCommentOption{MergeRequestID: task.MergeRequestID, Repo: task.Repo})
	if err != nil {
		logrus.Warnf("Get merge request comments failed: %s", err)
		return nil, err
	}

	comment := FindSummaryWithFlag(comments, template.UniqueID)
	if comment == nil {
		logrus.Warnf("not found pick summary for unique ID [%s]", template.UniqueID)
		return nil, nil
	}

	// get selected branches
	selected := parseSelectedBranches(comment.Body())
	return selected, nil
}

// PerformPickToBranches performs cherry-picks from task.From to each selected branch,
// updates (or creates) the result comment in place, and returns a CherryPickFailureError
// if any target branch fails.
func (s *Service) PerformPickToBranches(ctx context.Context, task *Task, selected []string, template *MessageTemplate) (result []*TaskResult, err error) {
	if task == nil || task.SHA == nil || *task.SHA == "" {
		return nil, tp.ErrInvalidOptions
	}
	if template == nil {
		template = DefaultTemplates().CherryPickResult
	}

	logrus.Debugf("Start to pick ...")
	logrus.Infof("Selected branches: %s", selected)

	// Look up existing result comment first so we can:
	// 1) avoid re-picking branches that already succeeded on a prior attempt, and
	// 2) update the existing result comment in place instead of posting duplicates (#57).
	_, existingResultComment, findErr := s.FindCommentWithTask(ctx, task, template.UniqueID)
	if findErr != nil {
		logrus.Warnf("lookup existing result comment failed (will continue): %v", findErr)
	}
	var alreadyCompleted map[string]*TaskResult
	if existingResultComment != nil {
		alreadyCompleted = parseCompletedResults(existingResultComment.Body())
	}

	var failedCount int
	var hasRetryable bool

	for _, branch := range selected {
		var status Status
		if branch == task.From {
			logrus.Debugf("Skip from branch: %s", branch)
			continue
		}

		// if select branch not in defined branches, skip
		if !internal.StringInSlice(branch, task.Branches) {
			logrus.Debugf("Skip pick: %s, not in defined %s", branch, task.Branches)
			continue
		}

		if prev, ok := alreadyCompleted[branch]; ok {
			logrus.Infof("cherry-pick %s to %s already completed (%s), skipping", *task.SHA, branch, prev.Status)
			result = append(result, prev)
			continue
		}

		logrus.Debugf("cherry-pick [%s] to [%s]", *task.SHA, branch)
		pickOpt := &tp.Option{
			Branch:         branch,
			SHA:            *task.SHA,
			Prefix:         task.BranchPrefix,
			Strategy:       task.Strategy,
			MergeRequestID: task.MergeRequestID,
			FromBranch:     task.From,
		}

		var outcome *tp.CherryPickOutcome
		var pickErr error
		if detailed, ok := s.provider.Cherry().(tp.CherryOutcomeService); ok {
			outcome, pickErr = detailed.CherryPickWithOutcome(ctx, task.Repo, pickOpt)
		} else {
			pickErr = s.provider.Cherry().CherryPick(ctx, task.Repo, pickOpt)
		}

		if pickErr != nil {
			logrus.Warnf("Cherry-pick %s to %s failed: %s", *task.SHA, branch, pickErr)
			status = FailedStatus
			if errors.Is(pickErr, tp.NotFound) {
				status = SkipStatus
			} else {
				failedCount++
				if isRetryablePickError(pickErr) {
					hasRetryable = true
				}
			}
			displayErr := pickErr
			var e *tp.ProviderError
			if !errors.As(pickErr, &e) { // 如果不是 ProviderError 需要对信息做处理
				// format error message, 如果能够通过空格分割 1 次，取后面的部分
				message := strings.Split(pickErr.Error(), " ")
				if len(message) > 1 {
					logrus.Warnf("source error: %s", pickErr)
					displayErr = errors.New(strings.Join(message[1:], " "))
				}
			}
			result = append(result, &TaskResult{Status: status, Branch: branch, Reason: displayErr.Error()})
		} else if outcome != nil && outcome.Mode == tp.PickStrategyPR {
			status = PRCreatedStatus
			reason := outcome.PullRequest
			if reason == "" && outcome.PRNumber > 0 {
				reason = fmt.Sprintf("#%d", outcome.PRNumber)
			}
			result = append(result, &TaskResult{Status: status, Branch: branch, Reason: reason})
		} else {
			status = SucceedStatus
			result = append(result, &TaskResult{Status: status, Branch: branch})
		}
		logrus.Infof("cherry-pick %s to %s %s", *task.SHA, branch, status)
	}
	logrus.Infof("Pick Result %v", result)

	if len(result) == 0 {
		logrus.Warnf("No branch to pick")
		return nil, nil
	}

	// generate content
	logrus.Infof("Generate pick result content")
	content, err := NewResultComment(template.Text, result)
	if err != nil {
		logrus.Errorf("Generate pick result content failed: %s", err)
		return result, err
	}

	// upsert pick result comment on merge request (update existing if present to avoid duplicates)
	if existingResultComment != nil {
		_, err = s.provider.Comment().Update(ctx, &tp.UpdateCommentOption{
			Repo:      task.Repo,
			CommentID: existingResultComment.CommentID(),
			Body:      content,
		})
	} else {
		_, err = s.provider.Comment().Create(ctx, &tp.CreateCommentOption{
			Repo:           task.Repo,
			MergeRequestID: task.MergeRequestID,
			Body:           content,
		})
	}
	logrus.Infof("Submit Result Comment: \n%s", content)
	if err != nil {
		return result, err
	}

	if failedCount > 0 {
		return result, &CherryPickFailureError{
			Results:      result,
			FailedCount:  failedCount,
			HasRetryable: hasRetryable,
		}
	}
	return result, nil
}

func isRetryablePickError(err error) bool {
	if errors.Is(err, tp.ErrConflict) ||
		errors.Is(err, tp.ErrNoParentCommit) ||
		errors.Is(err, tp.ErrBranchProtected) ||
		errors.Is(err, tp.ErrInvalidOptions) {
		return false
	}
	return true
}

// CreateSummary submit pick summary comment
func (s *Service) CreateSummary(ctx context.Context, task *Task, template *Templates) error {
	if template == nil {
		template = DefaultTemplates()
	}
	// generate branch list of comment body
	targets := generateTargetBranches(task)
	logrus.Debugf("Summary branches: %+v", targets)
	if len(targets) == 0 {
		logrus.Debug("No target branches, delete summary comment if exists")
		s.DeleteSummaryWithFlag(ctx, task)
		return nil
	}

	// generate comment body
	summaryComment, err := NewSummaryComment(template.Summary.Text, targets)
	if err != nil {
		logrus.Errorf("NewSummaryComment failed: %+v", err)
		return err
	}

	// Check if the comment is existed
	// if exists, regen summary
	_, comment, err := s.FindCommentWithTask(ctx, task, template.Summary.UniqueID)
	if err != nil {
		logrus.Debugf("CheckSummaryExist failed: %+v", err)
		return err
	}

	switch comment {
	case nil:
		// if not exists, submit summary comment
		_, err = s.provider.Comment().Create(ctx, &tp.CreateCommentOption{
			MergeRequestID: task.MergeRequestID,
			Body:           summaryComment,
			Repo:           task.Repo,
		})
		if err != nil {
			return err
		}
	default:
		// diff summary branches and exist branches, if different, update the comment
		// if same, skip
		existSelected := parseSelectedBranches(comment.Body())
		if EqualSlice(existSelected, targets) {
			logrus.Infof("Summary branches are same as exist, skip")
			return nil
		}

		// update the comment
		logrus.Info("pick comment already exists, regenerate summary comment.")
		_, err = s.provider.Comment().Update(ctx, &tp.UpdateCommentOption{
			CommentID: comment.CommentID(),
			Body:      summaryComment,
			Repo:      task.Repo,
		})
		if err != nil {
			return err
		}
	}
	logrus.Infof("Submit summary comment: %s", summaryComment)
	return nil
}

func (s *Service) CherryPick(ctx context.Context, task *Task, template *Templates) error {
	if template == nil {
		template = DefaultTemplates()
	}
	if task.IsSummary {
		if err := s.CreateSummary(ctx, task, template); err != nil {
			logrus.Errorf("create summary err: %s", err)
			return err
		}
		return nil
	}

	// get selected branches
	selected, err := s.GetSelected(ctx, task, template.Summary)
	if err != nil {
		logrus.Errorf("get selected branches err: %s", err)
		return err
	}
	if len(selected) == 0 {
		logrus.Warnf("no selected branches")
		return nil
	}

	// summary comment exists, perform pick and propagate any failure
	if _, err := s.PerformPickToBranches(ctx, task, selected, template.CherryPickResult); err != nil {
		logrus.Errorf("perform pick err: %s", err)
		return err
	}
	return nil
}

// FindSummaryWithFlag check if comment is in merge request
func FindSummaryWithFlag(comments []tp.Comment, flag string) tp.Comment {
	for _, c := range comments {
		if strings.Contains(c.Body(), flag) {
			return c
		}
	}
	return nil
}

// DeleteSummaryWithFlag delete summary comment
// - find summary comment with flag
// - delete summary comment
func (s *Service) DeleteSummaryWithFlag(ctx context.Context, task *Task) {
	comments, err := s.provider.Comment().Find(ctx, &tp.FindCommentOption{MergeRequestID: task.MergeRequestID, Repo: task.Repo})
	if err != nil {
		logrus.Warnf("Get merge request comments failed: %s", err)
		return
	}
	comment := FindSummaryWithFlag(comments, tp.CherryPickSummaryFlag)
	if comment != nil {
		err = s.provider.Comment().Delete(ctx, &tp.DeleteCommentOption{
			CommentID: comment.CommentID(),
			Repo:      task.Repo,
		})
		if err != nil {
			logrus.Warnf("Delete summary comment failed: %s", err)
		}
	}
}
