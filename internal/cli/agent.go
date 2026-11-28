// Package cli — agent loops. The m3 star-moment: `suiter agent run
// summarize-and-schedule <feishu-doc-id>` wires the end-to-end loop
// read 飞书 doc → GLM/DeepSeek summarize → write 钉钉 calendar event, all
// behind the Suite interface + shared TokenStore + the OpenAI-compatible LLM
// client. No per-suite glue, no model hosting.
package cli

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"strings"
	"time"

	"github.com/spf13/cobra"
	"github.com/spf13/viper"

	"github.com/SuperMarioYL/suiter/internal/llm"
	"github.com/SuperMarioYL/suiter/internal/suite"
)

// summarizer is the subset of the LLM client the agent loop needs. Declared as
// an interface so the loop is unit-testable with a fake summarizer (no live
// GLM/DeepSeek call required to prove the read→summarize→write wiring).
type summarizer interface {
	Summarize(ctx context.Context, content string) (string, error)
}

// newAgentCommand builds the `suiter agent run <loop>` tree. m3 ships the
// summarize-and-schedule loop for real (no "lands in m3" stub).
func newAgentCommand(reg *suite.Registry) *cobra.Command {
	agentCmd := &cobra.Command{
		Use:   "agent",
		Short: "Agent loops",
	}
	runCmd := &cobra.Command{
		Use:   "run",
		Short: "Run an agent loop",
	}
	sumSchedCmd := &cobra.Command{
		Use:   "summarize-and-schedule <feishu-doc-id>",
		Short: "Read a 飞书 doc → GLM/DeepSeek summarize → 钉钉 calendar event",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			llmClient := newLLMClientFromConfig()
			out := cmd.OutOrStdout()
			// fix-agent-subcommand-ignores-json-flag: the root help promises
			// "所有子命令支持 --json 输出 agent-readable JSON", so the agent
			// command must honour the flag like suites/login/logout do.
			jsonFlag, _ := cmd.Flags().GetBool("json")
			return summarizeAndSchedule(cmd.Context(), reg, llmClient, args[0], jsonFlag, out)
		},
	}
	runCmd.AddCommand(sumSchedCmd)
	agentCmd.AddCommand(runCmd)
	return agentCmd
}

// newLLMClientFromConfig wires the OpenAI-compatible GLM/DeepSeek client from
// viper env (SUITER_LLM_BASE_URL / SUITER_LLM_API_KEY / SUITER_LLM_MODEL),
// defaulting to GLM-4.6. Returns nil if no API key is set; the loop errors
// clearly in that case rather than failing at the HTTP layer.
//
// feat-llm-default-model-by-provider: when SUITER_LLM_MODEL is unset, default
// the model from the resolved base URL (GLMBaseURL → glm-4.6, DeepSeekBaseURL
// → deepseek-chat) so `suiter agent run` works with only SUITER_LLM_API_KEY set
// (the minimal setup the README advertises; previously model:"" was sent and
// the m3 star-moment failed opaquely at the LLM layer). An explicit
// SUITER_LLM_MODEL always wins. Defaulting by provider — not a single global
// default — avoids sending glm-4.6 to DeepSeek, which would regress the
// DeepSeek path. A custom base URL with no model still errors clearly at the
// HTTP layer (defaultLLMModel returns "" for unknown providers).
func newLLMClientFromConfig() *llm.Client {
	baseURL := viper.GetString("llm_base_url")
	if baseURL == "" {
		baseURL = llm.GLMBaseURL
	}
	model := viper.GetString("llm_model")
	if model == "" {
		model = defaultLLMModel(baseURL)
	}
	return llm.NewClient(baseURL, viper.GetString("llm_api_key"), model)
}

// defaultLLMModel picks the provider's canonical model when SUITER_LLM_MODEL
// is unset, keying off the RESOLVED base URL so a user who sets only
// SUITER_LLM_API_KEY gets a working model per provider. Returns "" for an
// unknown provider so a custom base URL with no model surfaces the error at the
// HTTP layer (unchanged behavior, not a silent wrong-model send).
func defaultLLMModel(baseURL string) string {
	switch baseURL {
	case llm.GLMBaseURL:
		return llm.GLMDefaultModel
	case llm.DeepSeekBaseURL:
		return llm.DeepSeekDefaultModel
	default:
		return ""
	}
}

// summarizeAndSchedule is the end-to-end m3 star-moment loop, extracted so it
// is unit-testable with a fake summarizer + fake suites:
//  1. feishu.Read("doc", docID) → agent-readable doc body
//  2. llm.Summarize(body) → one-paragraph summary
//  3. build a 钉钉 calendar event from the summary + write it via
//     dingtalk.Write("calendar", "primary", event)
//
// It prints the created event id: the v0.9.0 plain block when jsonFlag is
// false, or the same four fields as agent-readable JSON when true
// (fix-agent-subcommand-ignores-json-flag — the root help promises --json on
// every subcommand, mirroring writeLoginResult/writeLogoutResult in auth.go).
// Errors at each stage surface clearly so a coding agent can act on them.
func summarizeAndSchedule(ctx context.Context, reg *suite.Registry, sm summarizer, feishuDocID string, jsonFlag bool, w io.Writer) error {
	feishu, ok := reg.Get("feishu")
	if !ok {
		return fmt.Errorf("agent: feishu suite not registered")
	}
	dingtalk, ok := reg.Get("dingtalk")
	if !ok {
		return fmt.Errorf("agent: dingtalk suite not registered")
	}

	docBody, err := feishu.Read(ctx, "doc", feishuDocID)
	if err != nil {
		return fmt.Errorf("agent: read feishu doc %q: %w", feishuDocID, err)
	}

	summary, err := sm.Summarize(ctx, string(docBody))
	if err != nil {
		return fmt.Errorf("agent: summarize: %w", err)
	}

	event, err := calendarEventFromSummary(summary)
	if err != nil {
		return fmt.Errorf("agent: build calendar event: %w", err)
	}

	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	eventID, err := dingtalk.Write(ctx, "calendar", "primary", event)
	if err != nil {
		return fmt.Errorf("agent: write dingtalk calendar: %w", err)
	}

	if jsonFlag {
		enc := json.NewEncoder(w)
		enc.SetIndent("", "  ")
		// A structured mirror of the plain block's four fields, so an agent
		// wrapping the m3 star-moment can parse the result instead of scraping
		// a sentence. summary is truncated with the same rune-safe helper the
		// plain path uses, so both surfaces agree.
		return enc.Encode(map[string]string{
			"event_id": eventID,
			"doc":      feishuDocID,
			"summary":  truncate(summary, 80),
			"event":    eventID,
		})
	}
	fmt.Fprintf(w, "scheduled: %s\n  doc:      %s\n  summary:  %s\n  event:    %s\n",
		eventID, feishuDocID, truncate(summary, 80), eventID)
	return nil
}

// dingTalkZone is the fixed +08:00 zone the agent-loop calendar event is
// expressed in (the zone its "timeZone" field names). Fixed rather than
// time.LoadLocation so a minimal/scratch container without tzdata still stamps
// correct offsets; China has not observed DST since 1991.
var dingTalkZone = time.FixedZone("Asia/Shanghai", 8*60*60)

// calendarEventFromSummary builds a minimal 钉钉 calendar event JSON from a
// summary: the summary is the event title, the start is now+1h, end now+2h.
// 钉钉's calendar create accepts a summary + start/end; a coding agent can
// edit the resulting event for specifics. This is the demo-loop shape, not a
// full scheduler.
func calendarEventFromSummary(summary string) ([]byte, error) {
	// fix-calendar-event-timezone-offset-mismatch: the event labels its times
	// "Asia/Shanghai" (below), so the instants must be stamped IN that zone.
	// time.Now() carries the host's local offset, which made off-+08:00 hosts
	// emit e.g. "2026-11-28T14:34:27-05:00" next to "timeZone":"Asia/Shanghai" —
	// a self-contradicting pair 钉钉 resolves hours away from now+1h (CI runs
	// UTC, so its events landed at the wrong hour). A fixed offset keeps the
	// binary free of a host tzdata dependency; China has had no DST since 1991.
	now := time.Now().In(dingTalkZone)
	title := summary
	// fix-calendar-title-utf8-truncation: truncate by rune count, not bytes.
	// A Chinese summary is ~3 bytes/rune, so the old title[:80] byte slice
	// landed mid-rune → invalid UTF-8 → json.Marshal emitted U+FFFD mojibake
	// in the 钉钉 calendar event title. Rune-safe truncation stays valid UTF-8.
	if r := []rune(title); len(r) > 80 {
		title = string(r[:80])
	}
	// fix-dingtalk-event-datetime-format: DingTalk's create-event contract
	// defines start.date as an ALL-DAY event date (yyyy-MM-dd) and start.time
	// (RFC3339, yyyy-MM-dd'T'HH:mm:ss±hh:mm) plus timeZone for timed events.
	// The old body put a "yyyy-MM-dd HH:mm:ss" datetime string in the date key
	// with no time/timeZone — invalid under both shapes, so the m3 star-moment
	// write was rejected at the last step. Emit timed events via the time key
	// with an explicit numeric offset ("2006-01-02T15:04:05Z07:00").
	stamp := func(t time.Time) map[string]string {
		return map[string]string{
			"time":     t.Format("2006-01-02T15:04:05Z07:00"),
			"timeZone": "Asia/Shanghai",
		}
	}
	evt := map[string]any{
		"summary":     title,
		"start":       stamp(now.Add(1 * time.Hour)),
		"end":         stamp(now.Add(2 * time.Hour)),
		"description": summary,
	}
	return json.Marshal(evt)
}

func truncate(s string, n int) string {
	s = strings.TrimSpace(s)
	// fix-calendar-title-utf8-truncation: rune-safe so a multibyte summary is
	// never split mid-rune (the stdout `summary:` line would otherwise mojibake).
	if len([]rune(s)) <= n {
		return s
	}
	return string([]rune(s)[:n]) + "…"
}
