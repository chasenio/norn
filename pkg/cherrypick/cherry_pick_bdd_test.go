package cherrypick

import (
	"context"
	"errors"
	"strings"
	"testing"

	tp "github.com/chasenio/norn/pkg/types"
)

type stubComment struct {
	id   string
	body string
}

func (c *stubComment) CommentID() string { return c.id }
func (c *stubComment) Body() string      { return c.body }

type mockCommentService struct {
	comments    []*stubComment
	createCalls int
	updateCalls int
	createErr   error
}

func (m *mockCommentService) Create(_ context.Context, opt *tp.CreateCommentOption) (tp.Comment, error) {
	m.createCalls++
	if m.createErr != nil {
		return nil, m.createErr
	}
	c := &stubComment{id: "created-1", body: opt.Body}
	m.comments = append(m.comments, c)
	return c, nil
}

func (m *mockCommentService) Find(_ context.Context, _ *tp.FindCommentOption) ([]tp.Comment, error) {
	out := make([]tp.Comment, 0, len(m.comments))
	for _, c := range m.comments {
		out = append(out, c)
	}
	return out, nil
}

func (m *mockCommentService) Update(_ context.Context, opt *tp.UpdateCommentOption) (tp.Comment, error) {
	m.updateCalls++
	for _, c := range m.comments {
		if c.id == opt.CommentID {
			c.body = opt.Body
			return c, nil
		}
	}
	return &stubComment{id: opt.CommentID, body: opt.Body}, nil
}

func (m *mockCommentService) Delete(_ context.Context, _ *tp.DeleteCommentOption) error { return nil }

type mockCherryService struct {
	pickedBranches []string
	outcomeFn      func(branch string) (*tp.CherryPickOutcome, error)
}

func (m *mockCherryService) CherryPick(ctx context.Context, repo string, opt *tp.Option) error {
	_, err := m.CherryPickWithOutcome(ctx, repo, opt)
	return err
}

func (m *mockCherryService) CherryPickWithOutcome(_ context.Context, _ string, opt *tp.Option) (*tp.CherryPickOutcome, error) {
	m.pickedBranches = append(m.pickedBranches, opt.Branch)
	if m.outcomeFn != nil {
		return m.outcomeFn(opt.Branch)
	}
	return &tp.CherryPickOutcome{Mode: tp.PickStrategyDirect, CommitSHA: "newsha"}, nil
}

type mockProvider struct {
	comments *mockCommentService
	cherry   *mockCherryService
}

func (p *mockProvider) Commit() tp.CommitService             { return nil }
func (p *mockProvider) Reference() tp.ReferenceService       { return nil }
func (p *mockProvider) MergeRequest() tp.MergeRequestService { return nil }
func (p *mockProvider) Comment() tp.CommentService           { return p.comments }
func (p *mockProvider) Repository() tp.RepositoryService     { return nil }
func (p *mockProvider) ProviderID() tp.ProviderType          { return tp.GitHubProvider }
func (p *mockProvider) Cherry() tp.CherryService             { return p.cherry }

func TestCherryPickPropagatesErrorsAndClassifiesRetryability(t *testing.T) {
	sha := "abc1234567890"
	summary := "Will be cherry-picked to the following branches:\n\n- [x] master\n\n" + tp.CherryPickSummaryFlag

	t.Run("permanent conflict propagates non-retryable CherryPickFailureError", func(t *testing.T) {
		prov := &mockProvider{
			comments: &mockCommentService{comments: []*stubComment{{id: "1", body: summary}}},
			cherry: &mockCherryService{outcomeFn: func(branch string) (*tp.CherryPickOutcome, error) {
				return nil, tp.ErrConflict
			}},
		}
		svc := NewService(prov)
		err := svc.CherryPick(context.Background(), &Task{
			Repo:           "acme/app",
			Branches:       []string{"release/1", "master"},
			From:           "release/1",
			SHA:            &sha,
			MergeRequestID: "10",
		}, nil)
		if err == nil {
			t.Fatal("expected CherryPick to propagate failure error, got nil")
		}
		var failErr *CherryPickFailureError
		if !errors.As(err, &failErr) {
			t.Fatalf("expected CherryPickFailureError, got %T: %v", err, err)
		}
		if failErr.IsRetryable() {
			t.Fatal("conflict error should not be retryable")
		}
	})

	t.Run("transient API error propagates retryable CherryPickFailureError", func(t *testing.T) {
		prov := &mockProvider{
			comments: &mockCommentService{comments: []*stubComment{{id: "1", body: summary}}},
			cherry: &mockCherryService{outcomeFn: func(branch string) (*tp.CherryPickOutcome, error) {
				return nil, errors.New("PATCH https://api.github.com/...: 502 Bad Gateway")
			}},
		}
		svc := NewService(prov)
		err := svc.CherryPick(context.Background(), &Task{
			Repo:           "acme/app",
			Branches:       []string{"release/1", "master"},
			From:           "release/1",
			SHA:            &sha,
			MergeRequestID: "10",
		}, nil)
		var failErr *CherryPickFailureError
		if !errors.As(err, &failErr) || !failErr.IsRetryable() {
			t.Fatalf("expected retryable CherryPickFailureError, got %v", err)
		}
	})

	t.Run("comment creation failure is not swallowed", func(t *testing.T) {
		prov := &mockProvider{
			comments: &mockCommentService{
				comments:  []*stubComment{{id: "1", body: summary}},
				createErr: errors.New("github 500"),
			},
			cherry: &mockCherryService{},
		}
		svc := NewService(prov)
		err := svc.CherryPick(context.Background(), &Task{
			Repo:           "acme/app",
			Branches:       []string{"release/1", "master"},
			From:           "release/1",
			SHA:            &sha,
			MergeRequestID: "10",
		}, nil)
		if err == nil || !strings.Contains(err.Error(), "github 500") {
			t.Fatalf("expected comment error to be returned, got %v", err)
		}
	})
}

func TestPerformPickUpdatesExistingResultCommentAndSkipsCompletedBranchesOnRetry(t *testing.T) {
	sha := "abc1234567890"
	summary := "Will be cherry-picked to the following branches:\n\n- [x] release/2\n- [x] master\n\n" + tp.CherryPickSummaryFlag

	masterAttempts := 0
	prov := &mockProvider{
		comments: &mockCommentService{comments: []*stubComment{{id: "summary-1", body: summary}}},
		cherry: &mockCherryService{outcomeFn: func(branch string) (*tp.CherryPickOutcome, error) {
			if branch == "master" {
				masterAttempts++
				if masterAttempts == 1 {
					return nil, errors.New("PATCH https://api.github.com/...: 503 Service Unavailable")
				}
				return &tp.CherryPickOutcome{
					Mode:        tp.PickStrategyPR,
					PullRequest: "https://github.com/acme/app/pull/317",
					PRNumber:    317,
				}, nil
			}
			return &tp.CherryPickOutcome{Mode: tp.PickStrategyDirect, CommitSHA: "sha-r2"}, nil
		}},
	}

	svc := NewService(prov)
	task := &Task{
		Repo:           "acme/app",
		Branches:       []string{"release/1", "release/2", "master"},
		From:           "release/1",
		SHA:            &sha,
		MergeRequestID: "316",
	}

	// Attempt 1: release/2 succeeds, master fails transiently -> creates 1 result comment
	err := svc.CherryPick(context.Background(), task, nil)
	if err == nil {
		t.Fatal("expected attempt 1 to return error for failed master branch")
	}
	if prov.comments.createCalls != 1 || prov.comments.updateCalls != 0 {
		t.Fatalf("expected 1 create / 0 update on attempt 1, got %d/%d", prov.comments.createCalls, prov.comments.updateCalls)
	}

	// Attempt 2 (retry): release/2 MUST be skipped, only master picked -> updates existing result comment in place
	prov.cherry.pickedBranches = nil
	err = svc.CherryPick(context.Background(), task, nil)
	if err != nil {
		t.Fatalf("expected attempt 2 to succeed, got %v", err)
	}
	if len(prov.cherry.pickedBranches) != 1 || prov.cherry.pickedBranches[0] != "master" {
		t.Fatalf("expected retry to only pick failed branch 'master', picked: %v", prov.cherry.pickedBranches)
	}
	if prov.comments.createCalls != 1 || prov.comments.updateCalls != 1 {
		t.Fatalf("expected existing result comment to be updated (1 create / 1 update), got %d/%d",
			prov.comments.createCalls, prov.comments.updateCalls)
	}

	resultBody := prov.comments.comments[1].body
	if !strings.Contains(resultBody, "release/2") || !strings.Contains(resultBody, "✅ Succeed") {
		t.Fatalf("expected carried-forward release/2 success in updated result comment:\n%s", resultBody)
	}
	if !strings.Contains(resultBody, "🔀 PR Created") || !strings.Contains(resultBody, "https://github.com/acme/app/pull/317") {
		t.Fatalf("expected unbroken PR URL and PR Created status in updated result comment:\n%s", resultBody)
	}
}
