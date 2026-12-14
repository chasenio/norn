package github

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"

	tp "github.com/chasenio/norn/pkg/types"
	gh "github.com/google/go-github/v62/github"
)

type fakeGitHubEnv struct {
	mu                 sync.Mutex
	targetSHA          string
	targetTreeSHA      string
	sourceSHA          string
	sourceParentSHA    string
	sourceParentsEmpty bool
	updateTargetFunc   func(attempt int, force bool, sha string) (int, string)
	mergeFunc          func(base, head string) (int, string)
	createRefConflict  bool
	existingOpenPRs    []*gh.PullRequest

	targetPatchCount   int
	targetForceFlags   []bool
	deletedRefs        []string
	createdPRs         []gh.NewPullRequest
	tempRefResetCount  int
}

func newTestGitHubClient(t *testing.T, handler http.Handler) *gh.Client {
	t.Helper()
	srv := httptest.NewServer(handler)
	t.Cleanup(srv.Close)

	client := gh.NewClient(srv.Client())
	baseURL, err := url.Parse(srv.URL + "/")
	if err != nil {
		t.Fatalf("parse url: %v", err)
	}
	client.BaseURL = baseURL
	return client
}

func (e *fakeGitHubEnv) handler(t *testing.T) http.Handler {
	t.Helper()
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		e.mu.Lock()
		defer e.mu.Unlock()

		path := r.URL.Path
		switch {
		case r.Method == http.MethodGet && path == "/repos/acme/app/git/commits/"+e.sourceSHA:
			parents := []*gh.Commit{{SHA: gh.String(e.sourceParentSHA)}}
			if e.sourceParentsEmpty {
				parents = nil
			}
			_ = json.NewEncoder(w).Encode(&gh.Commit{
				SHA:     gh.String(e.sourceSHA),
				Message: gh.String("feat: fix bug\n\ndetails"),
				Author:  &gh.CommitAuthor{Name: gh.String("Alice"), Email: gh.String("alice@example.com")},
				Committer: &gh.CommitAuthor{
					Name:  gh.String("Alice"),
					Email: gh.String("alice@example.com"),
				},
				Parents: parents,
			})

		case r.Method == http.MethodGet && path == "/repos/acme/app/git/ref/heads/master":
			_ = json.NewEncoder(w).Encode(&gh.Reference{
				Ref:    gh.String("refs/heads/master"),
				Object: &gh.GitObject{SHA: gh.String(e.targetSHA)},
			})

		case r.Method == http.MethodGet && strings.HasPrefix(path, "/repos/acme/app/git/commits/"):
			sha := strings.TrimPrefix(path, "/repos/acme/app/git/commits/")
			_ = json.NewEncoder(w).Encode(&gh.Commit{
				SHA:  gh.String(sha),
				Tree: &gh.Tree{SHA: gh.String(e.targetTreeSHA)},
			})

		case r.Method == http.MethodPost && path == "/repos/acme/app/git/refs":
			if e.createRefConflict {
				e.createRefConflict = false
				w.WriteHeader(http.StatusUnprocessableEntity)
				_, _ = w.Write([]byte(`{"message":"Reference already exists"}`))
				return
			}
			w.WriteHeader(http.StatusCreated)
			_ = json.NewEncoder(w).Encode(&gh.Reference{Ref: gh.String("refs/heads/temp")})

		case r.Method == http.MethodDelete && strings.HasPrefix(path, "/repos/acme/app/git/refs/"):
			ref := strings.TrimPrefix(path, "/repos/acme/app/git/refs/")
			e.deletedRefs = append(e.deletedRefs, ref)
			w.WriteHeader(http.StatusNoContent)

		case r.Method == http.MethodPost && path == "/repos/acme/app/git/commits":
			var req struct {
				Message string   `json:"message"`
				Parents []string `json:"parents"`
			}
			_ = json.NewDecoder(r.Body).Decode(&req)
			sha := "newcommit1234567890"
			if strings.HasPrefix(req.Message, "Sibling of ") {
				sha = "sibling1234567890"
			} else if len(req.Parents) > 0 {
				sha = "picked_on_" + req.Parents[0]
			}
			w.WriteHeader(http.StatusCreated)
			_ = json.NewEncoder(w).Encode(&gh.Commit{SHA: gh.String(sha)})

		case r.Method == http.MethodPost && path == "/repos/acme/app/merges":
			var req struct {
				Base string `json:"base"`
				Head string `json:"head"`
			}
			_ = json.NewDecoder(r.Body).Decode(&req)
			if e.mergeFunc != nil {
				code, body := e.mergeFunc(req.Base, req.Head)
				w.WriteHeader(code)
				_, _ = w.Write([]byte(body))
				return
			}
			w.WriteHeader(http.StatusCreated)
			_ = json.NewEncoder(w).Encode(&gh.RepositoryCommit{
				Commit: &gh.Commit{Tree: &gh.Tree{SHA: gh.String("mergedtree12345")}},
			})

		case r.Method == http.MethodPatch && path == "/repos/acme/app/git/refs/heads/master":
			var req struct {
				SHA   string `json:"sha"`
				Force bool   `json:"force"`
			}
			_ = json.NewDecoder(r.Body).Decode(&req)
			e.targetPatchCount++
			e.targetForceFlags = append(e.targetForceFlags, req.Force)
			if e.updateTargetFunc != nil {
				code, body := e.updateTargetFunc(e.targetPatchCount, req.Force, req.SHA)
				w.WriteHeader(code)
				_, _ = w.Write([]byte(body))
				return
			}
			e.targetSHA = req.SHA
			_ = json.NewEncoder(w).Encode(&gh.Reference{
				Ref:    gh.String("refs/heads/master"),
				Object: &gh.GitObject{SHA: gh.String(req.SHA)},
			})

		case r.Method == http.MethodPatch && strings.HasPrefix(path, "/repos/acme/app/git/refs/heads/"):
			e.tempRefResetCount++
			_ = json.NewEncoder(w).Encode(&gh.Reference{Ref: gh.String("refs/heads/temp")})

		case r.Method == http.MethodGet && path == "/repos/acme/app/pulls":
			_ = json.NewEncoder(w).Encode(e.existingOpenPRs)

		case r.Method == http.MethodPost && path == "/repos/acme/app/pulls":
			var req gh.NewPullRequest
			_ = json.NewDecoder(r.Body).Decode(&req)
			e.createdPRs = append(e.createdPRs, req)
			w.WriteHeader(http.StatusCreated)
			_ = json.NewEncoder(w).Encode(&gh.PullRequest{
				Number:  gh.Int(99),
				HTMLURL: gh.String("https://github.com/acme/app/pull/99"),
			})

		default:
			t.Errorf("unexpected request: %s %s", r.Method, path)
			w.WriteHeader(http.StatusNotFound)
		}
	})
}

func newDefaultEnv() *fakeGitHubEnv {
	return &fakeGitHubEnv{
		targetSHA:       "head0000000",
		targetTreeSHA:   "tree0000000",
		sourceSHA:       "src1234567890abcdef",
		sourceParentSHA: "parent0000000",
	}
}

func TestCherryPickNeverForcePushesTargetBranch(t *testing.T) {
	env := newDefaultEnv()
	client := newTestGitHubClient(t, env.handler(t))
	svc := NewCherryPickService(client)
	svc.retryDelay = time.Millisecond

	outcome, err := svc.CherryPickWithOutcome(context.Background(), "acme/app", &tp.Option{
		SHA:    env.sourceSHA,
		Branch: "master",
		Prefix: "cherry-kit",
	})
	if err != nil {
		t.Fatalf("expected success, got err: %v", err)
	}
	if outcome.Mode != tp.PickStrategyDirect {
		t.Fatalf("expected direct mode, got %s", outcome.Mode)
	}
	if len(env.targetForceFlags) != 1 || env.targetForceFlags[0] != false {
		t.Fatalf("target branch UpdateRef MUST use force=false, got %v", env.targetForceFlags)
	}
	if len(env.deletedRefs) != 1 {
		t.Fatalf("expected temp ref to be deleted once, got %v", env.deletedRefs)
	}
}

func TestCherryPickRetriesOnNonFastForwardWithoutOverwritingConcurrentCommit(t *testing.T) {
	env := newDefaultEnv()
	env.updateTargetFunc = func(attempt int, force bool, sha string) (int, string) {
		if force {
			t.Errorf("attempt %d passed force=true!", attempt)
		}
		if attempt == 1 {
			// Simulate another PR landing on master while attempt 1 was in flight.
			env.targetSHA = "head1111111_from_other_pr"
			return http.StatusUnprocessableEntity, `{"message":"Update is not a fast forward"}`
		}
		if sha != "picked_on_head1111111_from_other_pr" {
			t.Errorf("attempt 2 must base new commit on latest target HEAD, got %s", sha)
		}
		env.targetSHA = sha
		return http.StatusOK, fmt.Sprintf(`{"ref":"refs/heads/master","object":{"sha":"%s"}}`, sha)
	}

	client := newTestGitHubClient(t, env.handler(t))
	svc := NewCherryPickService(client)
	svc.retryDelay = time.Millisecond

	outcome, err := svc.CherryPickWithOutcome(context.Background(), "acme/app", &tp.Option{
		SHA:    env.sourceSHA,
		Branch: "master",
		Prefix: "cherry-kit",
	})
	if err != nil {
		t.Fatalf("expected retry to succeed, got err: %v", err)
	}
	if env.targetPatchCount != 2 {
		t.Fatalf("expected 2 attempts, got %d", env.targetPatchCount)
	}
	if outcome.CommitSHA != "picked_on_head1111111_from_other_pr" {
		t.Fatalf("unexpected commit sha: %s", outcome.CommitSHA)
	}
	if len(env.deletedRefs) != 2 {
		t.Fatalf("expected temp ref cleanup after each attempt, got %d deletions", len(env.deletedRefs))
	}
}

func TestCherryPickExhaustedNonFastForwardReturnsError(t *testing.T) {
	env := newDefaultEnv()
	env.updateTargetFunc = func(attempt int, force bool, sha string) (int, string) {
		return http.StatusUnprocessableEntity, `{"message":"Update is not a fast forward"}`
	}

	client := newTestGitHubClient(t, env.handler(t))
	svc := NewCherryPickService(client)
	svc.retryDelay = time.Millisecond

	_, err := svc.CherryPickWithOutcome(context.Background(), "acme/app", &tp.Option{
		SHA:        env.sourceSHA,
		Branch:     "master",
		MaxRetries: 2,
	})
	if !errors.Is(err, tp.ErrNotFastForward) {
		t.Fatalf("expected ErrNotFastForward, got %v", err)
	}
	if env.targetPatchCount != 2 {
		t.Fatalf("expected 2 attempts, got %d", env.targetPatchCount)
	}
}

func TestCherryPickAutoFallsBackToPROnProtectedBranch(t *testing.T) {
	env := newDefaultEnv()
	env.updateTargetFunc = func(attempt int, force bool, sha string) (int, string) {
		return http.StatusUnprocessableEntity, `{"message":"Changes must be made through a pull request."}`
	}

	client := newTestGitHubClient(t, env.handler(t))
	svc := NewCherryPickService(client)
	svc.retryDelay = time.Millisecond

	outcome, err := svc.CherryPickWithOutcome(context.Background(), "acme/app", &tp.Option{
		SHA:            env.sourceSHA,
		Branch:         "master",
		Prefix:         "cherry-kit",
		MergeRequestID: "316",
		FromBranch:     "release/26.04",
	})
	if err != nil {
		t.Fatalf("expected auto fallback to PR to succeed, got err: %v", err)
	}
	if outcome.Mode != tp.PickStrategyPR {
		t.Fatalf("expected PickStrategyPR, got %s", outcome.Mode)
	}
	if outcome.PullRequest != "https://github.com/acme/app/pull/99" || outcome.PRNumber != 99 {
		t.Fatalf("unexpected PR outcome: %+v", outcome)
	}
	if len(env.deletedRefs) != 0 {
		t.Fatalf("temp branch MUST be preserved for PR, got deletions: %v", env.deletedRefs)
	}
	if len(env.createdPRs) != 1 {
		t.Fatalf("expected 1 PR created, got %d", len(env.createdPRs))
	}
	if env.createdPRs[0].GetBase() != "master" || env.createdPRs[0].GetHead() != "cherry-kit/src123456/master" {
		t.Fatalf("unexpected PR head/base: %+v", env.createdPRs[0])
	}
}

func TestCherryPickPRFallbackReusesExistingOpenPR(t *testing.T) {
	env := newDefaultEnv()
	env.existingOpenPRs = []*gh.PullRequest{{
		Number:  gh.Int(88),
		HTMLURL: gh.String("https://github.com/acme/app/pull/88"),
	}}
	client := newTestGitHubClient(t, env.handler(t))
	svc := NewCherryPickService(client)

	outcome, err := svc.CherryPickWithOutcome(context.Background(), "acme/app", &tp.Option{
		SHA:      env.sourceSHA,
		Branch:   "master",
		Strategy: tp.PickStrategyPR,
	})
	if err != nil {
		t.Fatalf("expected reuse to succeed, got %v", err)
	}
	if env.targetPatchCount != 0 {
		t.Fatalf("PR strategy must not patch target ref directly, got %d patches", env.targetPatchCount)
	}
	if len(env.createdPRs) != 0 {
		t.Fatalf("expected existing open PR to be reused, not create new PR")
	}
	if outcome.PRNumber != 88 || outcome.PullRequest != "https://github.com/acme/app/pull/88" {
		t.Fatalf("unexpected outcome: %+v", outcome)
	}
}

func TestCherryPickDirectModeFailsOnProtectedBranch(t *testing.T) {
	env := newDefaultEnv()
	env.updateTargetFunc = func(attempt int, force bool, sha string) (int, string) {
		return http.StatusUnprocessableEntity, `{"message":"Changes must be made through a pull request."}`
	}
	client := newTestGitHubClient(t, env.handler(t))
	svc := NewCherryPickService(client)

	_, err := svc.CherryPickWithOutcome(context.Background(), "acme/app", &tp.Option{
		SHA:      env.sourceSHA,
		Branch:   "master",
		Strategy: tp.PickStrategyDirect,
	})
	if !errors.Is(err, tp.ErrBranchProtected) {
		t.Fatalf("expected ErrBranchProtected, got %v", err)
	}
	if len(env.createdPRs) != 0 {
		t.Fatalf("direct mode must not open a PR")
	}
	if len(env.deletedRefs) != 1 {
		t.Fatalf("expected temp ref cleanup on direct protected failure, got %v", env.deletedRefs)
	}
}

func TestCherryPickGuardsRootCommitAndNilMergeResponse(t *testing.T) {
	t.Run("root commit with no parents returns ErrNoParentCommit without panic", func(t *testing.T) {
		env := newDefaultEnv()
		env.sourceParentsEmpty = true
		client := newTestGitHubClient(t, env.handler(t))
		svc := NewCherryPickService(client)

		_, err := svc.CherryPickWithOutcome(context.Background(), "acme/app", &tp.Option{
			SHA:    env.sourceSHA,
			Branch: "master",
		})
		if !errors.Is(err, tp.ErrNoParentCommit) {
			t.Fatalf("expected ErrNoParentCommit, got %v", err)
		}
	})

	t.Run("network error with nil response in Merge does not panic", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {}))
		closedURL := srv.URL + "/"
		srv.Close() // closed server produces transport error with nil *gh.Response

		client := gh.NewClient(nil)
		client.BaseURL, _ = url.Parse(closedURL)
		svc := NewCherryPickService(client)

		_, err := svc.Merge(context.Background(), &MergeOption{
			Owner: "acme",
			Repo:  "app",
			Base:  "refs/heads/temp",
			SHA:   "abc1234",
		})
		if err == nil {
			t.Fatal("expected network error, got nil")
		}
	})
}

func TestCherryPickResetsStaleTempRefAndHandlesMergeConflict(t *testing.T) {
	t.Run("existing temp ref is reset cleanly", func(t *testing.T) {
		env := newDefaultEnv()
		env.createRefConflict = true
		client := newTestGitHubClient(t, env.handler(t))
		svc := NewCherryPickService(client)

		_, err := svc.CherryPickWithOutcome(context.Background(), "acme/app", &tp.Option{
			SHA:    env.sourceSHA,
			Branch: "master",
		})
		if err != nil {
			t.Fatalf("expected stale temp ref reset to succeed, got %v", err)
		}
	})

	t.Run("merge conflict returns ErrConflict without retry", func(t *testing.T) {
		env := newDefaultEnv()
		env.mergeFunc = func(base, head string) (int, string) {
			return http.StatusConflict, `{"message":"Merge conflict"}`
		}
		client := newTestGitHubClient(t, env.handler(t))
		svc := NewCherryPickService(client)

		_, err := svc.CherryPickWithOutcome(context.Background(), "acme/app", &tp.Option{
			SHA:    env.sourceSHA,
			Branch: "master",
		})
		if !errors.Is(err, tp.ErrConflict) {
			t.Fatalf("expected ErrConflict, got %v", err)
		}
		if len(env.deletedRefs) != 1 {
			t.Fatalf("expected temp ref cleanup after conflict, got %v", env.deletedRefs)
		}
	})
}

func TestCommentServiceFindPaginatesAllPages(t *testing.T) {
	var srvURL string
	mux := http.NewServeMux()
	mux.HandleFunc("/repos/acme/app/issues/42/comments", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		page := r.URL.Query().Get("page")
		if page == "" || page == "1" {
			w.Header().Set("Link", fmt.Sprintf(`<%s/repos/acme/app/issues/42/comments?page=2>; rel="next"`, srvURL))
			_ = json.NewEncoder(w).Encode([]*gh.IssueComment{
				{ID: gh.Int64(1), Body: gh.String("comment page 1")},
			})
			return
		}
		_ = json.NewEncoder(w).Encode([]*gh.IssueComment{
			{ID: gh.Int64(2), Body: gh.String("comment page 2 " + tp.CherryPickResultFlag)},
		})
	})
	srv := httptest.NewServer(mux)
	defer srv.Close()
	srvURL = srv.URL

	client := gh.NewClient(srv.Client())
	client.BaseURL, _ = url.Parse(srv.URL + "/")
	commentSvc := NewCommentService(client)

	comments, err := commentSvc.Find(context.Background(), &tp.FindCommentOption{
		Repo:           "acme/app",
		MergeRequestID: "42",
	})
	if err != nil {
		t.Fatalf("Find failed: %v", err)
	}
	if len(comments) != 2 {
		t.Fatalf("expected 2 comments across 2 pages, got %d", len(comments))
	}
	if comments[1].CommentID() != "2" {
		t.Fatalf("unexpected second comment id: %s", comments[1].CommentID())
	}
}
