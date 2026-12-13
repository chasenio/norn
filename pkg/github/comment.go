package github

import (
	"context"
	"fmt"
	tp "github.com/chasenio/norn/pkg/types"
	gh "github.com/google/go-github/v62/github"
	"github.com/samber/lo"
	"github.com/sirupsen/logrus"
	"strconv"
)

type CommentService struct {
	client *gh.Client
}

type Comment struct {
	commentId string
	body      string
}

func NewCommentService(client *gh.Client) *CommentService {
	return &CommentService{
		client: client,
	}
}

// Create Comment creates a new comment on the given merge request.
func (s *CommentService) Create(ctx context.Context, opt *tp.CreateCommentOption) (tp.Comment, error) {
	if opt == nil {
		return nil, tp.ErrInvalidOptions
	}
	repoOpt, err := parseRepo(opt.Repo)
	if err != nil {
		logrus.Errorf("Failed to parse repo: %v", err)
		return nil, err
	}

	mergeId, err := strconv.Atoi(opt.MergeRequestID)
	if err != nil {
		logrus.Errorf("failed to convert merge id to int: %v", err)
		return nil, fmt.Errorf("failed to convert merge id to int: %w", err)
	}
	prComment, response, err := s.client.Issues.CreateComment(ctx,
		repoOpt.Owner,
		repoOpt.Repo, mergeId,
		&gh.IssueComment{
			Body: gh.String(opt.Body),
			User: &gh.User{
				Name:  gh.String("github-action[bot]"),
				Email: gh.String("github-actions[bot]@users.noreply.github.com"),
			},
		})
	logrus.Debugf("Add Comment Response: %+v", response)
	if err != nil {
		logrus.Warnf("Failed to add comment: %v", err)
		return nil, err
	}
	if response != nil && response.StatusCode != 201 {
		logrus.Warnf("Add comment status code: %v", response.Status)
		return nil, fmt.Errorf("failed to add comment: %v", response.Status)
	}
	return newIssueComment(prComment), nil
}

// Find Comment finds comments on the given merge request.
func (s *CommentService) Find(ctx context.Context, opt *tp.FindCommentOption) ([]tp.Comment, error) {
	if opt == nil {
		return nil, tp.ErrInvalidOptions
	}
	logrus.Debugf("Find Comment Opt: %+v", *opt)
	repoOpt, err := parseRepo(opt.Repo)
	if err != nil {
		logrus.Errorf("Failed to parse repo: %v", err)
		return nil, err
	}
	// pull request to int
	mrId, err := strconv.Atoi(opt.MergeRequestID)
	if err != nil {
		logrus.Errorf("failed to convert merge id to int: %v", err)
		return nil, fmt.Errorf("failed to convert merge id to int: %v", err)
	}

	logrus.Debugf("Merge Request ID: %v", mrId)
	// find comments across all pages so busy PRs never miss summary/result flags
	listOpts := &gh.IssueListCommentsOptions{
		ListOptions: gh.ListOptions{PerPage: 100},
	}
	var allComments []*gh.IssueComment
	for {
		comments, response, err := s.client.Issues.ListComments(ctx, repoOpt.Owner, repoOpt.Repo, mrId, listOpts)
		if err != nil {
			logrus.Warnf("Failed to list comments request: %v， response: %v", err, response)
			return nil, err
		}
		allComments = append(allComments, comments...)
		if response == nil || response.NextPage == 0 {
			break
		}
		listOpts.Page = response.NextPage
	}

	return lo.Map(allComments, func(c *gh.IssueComment, _ int) tp.Comment {
		return newIssueComment(c)
	}), nil
}

// Update Comment updates a comment on the given merge request.
func (s *CommentService) Update(ctx context.Context, opt *tp.UpdateCommentOption) (tp.Comment, error) {
	if opt == nil {
		return nil, tp.ErrInvalidOptions
	}
	repoOpt, err := parseRepo(opt.Repo)
	if err != nil {
		return nil, err
	}
	logrus.Debugf("Update Comment Opt: %+v", *opt)
	_commentID, err := strconv.Atoi(opt.CommentID)
	commentID := int64(_commentID)
	if err != nil {
		logrus.Errorf("failed to convert comment id to int: %v", err)
		return nil, err
	}
	comment, response, err := s.client.Issues.EditComment(ctx, repoOpt.Owner, repoOpt.Repo, commentID, &gh.IssueComment{
		ID:   &commentID,
		Body: gh.String(opt.Body),
	})
	if err != nil {
		logrus.Warnf("Failed to update comment request: %v", err)
		return nil, err
	}
	logrus.Debugf("Update Comment %s Response: %d", opt.CommentID, response.StatusCode)
	return newIssueComment(comment), nil
}

// Delete Comment deletes a comment on the given merge request.
func (s *CommentService) Delete(ctx context.Context, opt *tp.DeleteCommentOption) error {
	if opt == nil {
		return tp.ErrInvalidOptions
	}
	repoOpt, err := parseRepo(opt.Repo)
	if err != nil {
		return err
	}

	_commentID, err := strconv.Atoi(opt.CommentID)
	commentID := int64(_commentID)
	if err != nil {
		logrus.Errorf("failed to convert comment id to int: %v", err)
		return err
	}
	response, err := s.client.Issues.DeleteComment(ctx, repoOpt.Owner, repoOpt.Repo, commentID)
	if err != nil {
		logrus.Warnf("Failed to delete comment: %v", err)
		return err
	}
	logrus.Debugf("Delete Comment %s Response: %d", opt.CommentID, response.StatusCode)
	return nil
}

func newIssueComment(comment *gh.IssueComment) *Comment {
	return &Comment{
		commentId: strconv.FormatInt(comment.GetID(), 10),
		body:      comment.GetBody(),
	}
}

func newPRComment(comment *gh.PullRequestComment) *Comment {
	return &Comment{
		commentId: strconv.FormatInt(comment.GetID(), 10),
		body:      comment.GetBody(),
	}
}

func (c *Comment) CommentID() string {
	return c.commentId
}

func (c *Comment) Body() string {
	return c.body
}
