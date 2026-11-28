package llm

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// newSummarizeServer serves a fixed chat-completions body for every request.
func newSummarizeServer(t *testing.T, body string) *Client {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(body))
	}))
	t.Cleanup(srv.Close)
	return NewClient(srv.URL, "test-key", GLMDefaultModel)
}

// TestSummarizeRejectsEmptyContent (fix-empty-completion-accepted-as-summary)
// proves a success-shaped completion with no text is an error, not a summary.
// A provider can answer 200 with an empty content — finish_reason
// "content_filter", a reasoning/tool-call-only response, or a proxy returning
// {"choices":[{"message":{}}]}. v0.10.0 returned ("", nil) for that, so
// `suiter agent run summarize-and-schedule` built a blank-titled 钉钉 calendar
// event and printed `scheduled: <id>` at exit 0 — an unusable payload reported
// as success.
func TestSummarizeRejectsEmptyContent(t *testing.T) {
	cases := []struct {
		name string
		body string
	}{
		{"content_filter", `{"choices":[{"finish_reason":"content_filter","message":{"content":""}}]}`},
		{"whitespace_only", `{"choices":[{"message":{"content":"  \n\t "}}]}`},
		{"missing_content_field", `{"choices":[{"message":{}}]}`},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			c := newSummarizeServer(t, tc.body)
			got, err := c.Summarize(context.Background(), "doc body")
			if err == nil {
				t.Fatalf("Summarize = (%q, nil), want an error — an empty completion must not be handed on as a summary", got)
			}
			if !strings.Contains(err.Error(), "no content") {
				t.Fatalf("err = %q, want it to name the missing content", err.Error())
			}
		})
	}
}

// TestSummarizeReturnsContent pins the success path unchanged.
func TestSummarizeReturnsContent(t *testing.T) {
	c := newSummarizeServer(t, `{"choices":[{"message":{"content":"  会议结论：推进 v0.11.0  "}}]}`)
	got, err := c.Summarize(context.Background(), "doc body")
	if err != nil {
		t.Fatalf("Summarize: %v", err)
	}
	if !strings.Contains(got, "v0.11.0") {
		t.Fatalf("Summarize = %q, want the model content", got)
	}
}
