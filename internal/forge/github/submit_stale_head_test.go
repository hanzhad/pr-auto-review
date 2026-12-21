package github_test

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"

	"github.com/hanzhad/pr-auto-review/internal/forge"
	"github.com/hanzhad/pr-auto-review/internal/forge/github"
	"github.com/hanzhad/pr-auto-review/internal/model"
)

func TestSubmitReviewStaleHead422ParityWithAndWithoutComments(t *testing.T) {
	const (
		currSHA = "1111111111111111111111111111111111111111"
		newSHA  = "2222222222222222222222222222222222222222"
	)

	patTok := syntheticPAT("StaleHead7711")
	var postCount atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/user":
			_, _ = w.Write([]byte(`{"login":"alice","type":"User"}`))
		case r.Method == http.MethodGet && r.URL.Path == "/repos/acme/api/pulls/7":
			_, _ = w.Write([]byte(`{"number":7,"title":"T","user":{"login":"bob"},"head":{"sha":"` + newSHA + `","ref":"f"},"base":{"ref":"main"}}`))
		case r.Method == http.MethodPost && r.URL.Path == "/repos/acme/api/pulls/7/reviews":
			postCount.Add(1)
			w.WriteHeader(http.StatusUnprocessableEntity)
			_, _ = w.Write([]byte(`{"message":"commit not found"}`))
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	fg, err := github.New(model.AuthProfile{
		Kind: "github-pat", TokenSecret: "gh-pat", BaseURL: srv.URL,
	}, newTestStore(t, "gh-pat", patTok), srv.Client())
	if err != nil {
		t.Fatalf("github.New: %v", err)
	}

	cases := []struct {
		name     string
		comments []model.InlineComment
	}{
		{name: "without_comments", comments: nil},
		{
			name: "with_comments",
			comments: []model.InlineComment{
				{Path: "src/app.go", Line: 3, Side: "RIGHT", Body: "`src/app.go:3` issue."},
			},
		},
	}

	var results []*forge.SubmitError
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			postCount.Store(0)
			_, err := fg.SubmitReview(context.Background(), "acme/api", 7, forge.SubmitReviewRequest{
				CommitID:     currSHA,
				Body:         "summary",
				FallbackBody: "full summary",
				Verdict:      model.Verdict{Kind: model.VerdictFindings, Findings: 1},
				PRAuthor:     "bob",
				Comments:     tc.comments,
			})
			if err == nil {
				t.Fatal("expected stale_head error, got nil")
			}
			var se *forge.SubmitError
			if !errors.As(err, &se) {
				t.Fatalf("expected *forge.SubmitError, got %T: %v", err, err)
			}
			if se.Kind != "stale_head" || se.HTTPStatus != http.StatusUnprocessableEntity || se.Retryable {
				t.Fatalf("SubmitError = %+v, want kind=stale_head status=422 retryable=false", se)
			}
			if got := postCount.Load(); got != 1 {
				t.Fatalf("POST count = %d, want 1", got)
			}
			results = append(results, se)
		})
	}

	if len(results) == 2 {
		if results[0].Kind != results[1].Kind ||
			results[0].HTTPStatus != results[1].HTTPStatus ||
			results[0].Retryable != results[1].Retryable ||
			results[0].Message != results[1].Message {
			t.Fatalf("stale_head SubmitError mismatch between without_comments (%+v) and with_comments (%+v)", results[0], results[1])
		}
	}
}
