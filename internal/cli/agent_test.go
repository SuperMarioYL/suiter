package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"regexp"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/spf13/cobra"
	"github.com/spf13/viper"

	"github.com/SuperMarioYL/suiter/internal/llm"
	"github.com/SuperMarioYL/suiter/internal/suite"
)

// agentFeishu is a fake feishu Suite that returns a fixed doc body on Read and
// records nothing — used to prove the agent loop's read stage.
type agentFeishu struct{ docBody []byte }

func (f *agentFeishu) Name() string { return "feishu" }
func (f *agentFeishu) Login(context.Context) (suite.Token, error) {
	return suite.Token{}, errors.New("unused")
}
func (f *agentFeishu) Read(_ context.Context, _, _ string) ([]byte, error) { return f.docBody, nil }
func (f *agentFeishu) Write(context.Context, string, string, []byte) (string, error) {
	return "", errors.New("feishu write unused")
}

// agentDingtalk is a fake dingtalk Suite that records the calendar Write body
// and returns a fixed event id — used to prove the agent loop's write stage.
type agentDingtalk struct {
	gotBody []byte
	gotKind string
}

func (d *agentDingtalk) Name() string { return "dingtalk" }
func (d *agentDingtalk) Login(context.Context) (suite.Token, error) {
	return suite.Token{}, errors.New("unused")
}
func (d *agentDingtalk) Read(context.Context, string, string) ([]byte, error) {
	return nil, errors.New("dingtalk read unused")
}
func (d *agentDingtalk) Write(_ context.Context, kind, _ string, body []byte) (string, error) {
	d.gotKind = kind
	d.gotBody = body
	return "evt-42", nil
}

// fakeSummarizer returns a fixed summary, recording the content it received.
type fakeSummarizer struct {
	gotContent string
	out        string
	err        error
}

func (s *fakeSummarizer) Summarize(_ context.Context, content string) (string, error) {
	s.gotContent = content
	return s.out, s.err
}

// TestSummarizeAndSchedule_EndToEnd proves the m3 star-moment loop wiring:
// read 飞书 doc → summarize → write 钉钉 calendar event, with the summary
// landing in the event body and the event id surfacing on stdout.
func TestSummarizeAndSchedule_EndToEnd(t *testing.T) {
	reg := suite.NewRegistry()
	feishu := &agentFeishu{docBody: []byte(`{"doc":{"title":"Q3 plan","body":"ship m3..."}}`)}
	dingtalk := &agentDingtalk{}
	reg.Register(feishu)
	reg.Register(dingtalk)

	sm := &fakeSummarizer{out: "Q3 plan: ship m3 this week; owner: yulei"}
	var out bytes.Buffer

	if err := summarizeAndSchedule(context.Background(), reg, sm, "doc-7", false, &out); err != nil {
		t.Fatalf("summarizeAndSchedule: %v", err)
	}

	// feishu was read for the right doc id
	if !strings.Contains(string(feishu.docBody), "ship m3") {
		t.Fatalf("feishu doc body unexpected: %s", feishu.docBody)
	}

	// summarizer received the doc body content
	if !strings.Contains(sm.gotContent, "ship m3") {
		t.Fatalf("summarizer got %q, want the doc body content", sm.gotContent)
	}

	// dingtalk calendar Write received the summary in the event JSON
	if dingtalk.gotKind != "calendar" {
		t.Fatalf("dingtalk write kind = %q, want calendar", dingtalk.gotKind)
	}
	if !strings.Contains(string(dingtalk.gotBody), "Q3 plan: ship m3") {
		t.Fatalf("calendar event body = %s, want it to carry the summary", dingtalk.gotBody)
	}

	// event id surfaced on stdout
	if !strings.Contains(out.String(), "evt-42") {
		t.Fatalf("stdout = %q, want event id evt-42", out.String())
	}
}

// TestSummarizeAndSchedule_MissingSuite proves a missing feishu/dingtalk suite
// errors clearly (no nil-map panic).
func TestSummarizeAndSchedule_MissingSuite(t *testing.T) {
	reg := suite.NewRegistry() // empty
	sm := &fakeSummarizer{out: "x"}
	if err := summarizeAndSchedule(context.Background(), reg, sm, "doc-1", false, &bytes.Buffer{}); err == nil {
		t.Fatal("want error when feishu suite not registered")
	}
}

// TestSummarizeAndSchedule_SummarizeError proves an LLM error surfaces.
func TestSummarizeAndSchedule_SummarizeError(t *testing.T) {
	reg := suite.NewRegistry()
	reg.Register(&agentFeishu{docBody: []byte("doc")})
	reg.Register(&agentDingtalk{})
	sm := &fakeSummarizer{err: errors.New("glm 429 too many requests")}
	err := summarizeAndSchedule(context.Background(), reg, sm, "doc-1", false, &bytes.Buffer{})
	if err == nil || !strings.Contains(err.Error(), "429") {
		t.Fatalf("err = %v, want 429 surfaced", err)
	}
}

// TestCalendarEventFromSummary proves the event JSON carries the summary as
// title + description and has start/end dates.
func TestCalendarEventFromSummary(t *testing.T) {
	body, err := calendarEventFromSummary("meeting notes: ship m3")
	if err != nil {
		t.Fatalf("calendarEventFromSummary: %v", err)
	}
	s := string(body)
	for _, want := range []string{"ship m3", "start", "end", "summary", "description"} {
		if !strings.Contains(s, want) {
			t.Fatalf("event body = %s, want substring %q", s, want)
		}
	}
}

// TestTruncate proves the helper.
func TestTruncate(t *testing.T) {
	if got := truncate("hello", 10); got != "hello" {
		t.Fatalf("truncate(hello,10) = %q, want hello", got)
	}
	if got := truncate("hello world", 5); !strings.HasPrefix(got, "hello") {
		t.Fatalf("truncate(hello world,5) = %q, want hello…", got)
	}
}

// TestCalendarEventFromSummary_UTF8Truncation (fix-calendar-title-utf8-truncation)
// proves a long summary — especially a Chinese one (~3 bytes/rune) — is
// truncated to <=80 runes AND stays valid UTF-8. Before the fix, title[:80]
// sliced mid-rune → invalid UTF-8 → json.Marshal emitted U+FFFD mojibake in the
// 钉钉 calendar event title.
func TestCalendarEventFromSummary_UTF8Truncation(t *testing.T) {
	cases := []struct {
		name    string
		summary string
	}{
		{"ascii-over-80-runes", strings.Repeat("a", 200)},
		{"chinese-over-80-runes", strings.Repeat("钉", 100)}, // 100 runes = 300 bytes; old title[:80] hit mid-rune at byte 80 (rune 27)
		{"chinese-mixed", "会议纪要：" + strings.Repeat("项目进展", 50)},
		{"under-limit", strings.Repeat("钉", 40)}, // 40 runes, must pass through unchanged
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			body, err := calendarEventFromSummary(tc.summary)
			if err != nil {
				t.Fatalf("calendarEventFromSummary: %v", err)
			}
			// The whole JSON body must be valid UTF-8 (no U+FFFD substitution).
			if !utf8.Valid(body) {
				t.Fatalf("event body is not valid UTF-8: %q", body)
			}
			var evt map[string]any
			if err := json.Unmarshal(body, &evt); err != nil {
				t.Fatalf("unmarshal event: %v (body=%s)", err, body)
			}
			title, _ := evt["summary"].(string)
			if !utf8.ValidString(title) {
				t.Fatalf("title not valid UTF-8: %q", title)
			}
			if strings.Contains(title, "\ufffd") { // U+FFFD replacement char from mid-rune slicing
				t.Fatalf("title contains U+FFFD mojibake from mid-rune slicing: %q", title)
			}
			if rc := utf8.RuneCountInString(title); rc > 80 {
				t.Fatalf("title rune count = %d, want <= 80", rc)
			}
		})
	}
}

// TestTruncate_RuneSafe (fix-calendar-title-utf8-truncation) proves truncate
// never splits a multibyte rune and that the ellipsis still appends as one rune.
func TestTruncate_RuneSafe(t *testing.T) {
	s := strings.Repeat("钉", 10) // 10 runes, 30 bytes
	got := truncate(s, 5)
	if !utf8.ValidString(got) {
		t.Fatalf("truncate produced invalid UTF-8: %q", got)
	}
	// 5 truncated runes + "…" (one rune) = 6 runes total.
	if rc := utf8.RuneCountInString(got); rc != 6 {
		t.Fatalf("truncate rune count = %d, want 6 (5 + …)", rc)
	}
	if !strings.HasSuffix(got, "…") {
		t.Fatalf("truncate = %q, want … suffix", got)
	}

	// ASCII path must behave identically to the old byte-based implementation.
	if got := truncate("hello world", 5); got != "hello…" {
		t.Fatalf("truncate(hello world,5) = %q, want hello…", got)
	}
}

// TestNewLLMClientFromConfig_DefaultModelByProvider (feat-llm-default-model-by-provider)
// proves newLLMClientFromConfig defaults the model from the RESOLVED base URL
// when SUITER_LLM_MODEL is unset — GLMBaseURL → glm-4.6, DeepSeekBaseURL →
// deepseek-chat — so `suiter agent run summarize-and-schedule` works with only
// SUITER_LLM_API_KEY set (the minimal setup the README advertises; the m3
// star-moment used to fail opaquely at the LLM layer sending model:""). The
// function's own doc comment claims "defaulting to GLM-4.6" yet before this it
// passed viper.GetString("llm_model") (== "" when unset) through verbatim. An
// explicit SUITER_LLM_MODEL always wins. Defaulting BY provider (not a single
// global default) avoids sending glm-4.6 to DeepSeek, which would regress the
// DeepSeek path.
func TestNewLLMClientFromConfig_DefaultModelByProvider(t *testing.T) {
	t.Cleanup(viper.Reset)
	cases := []struct {
		name       string
		baseURLEnv string // value for SUITER_LLM_BASE_URL ("" => default to GLM)
		modelEnv   string // value for SUITER_LLM_MODEL ("" => default by provider)
		want       string
	}{
		{"glm_default", "", "", llm.GLMDefaultModel},
		{"deepseek_default", llm.DeepSeekBaseURL, "", llm.DeepSeekDefaultModel},
		{"explicit_model_wins", "", "my-model", "my-model"},
		{"explicit_model_wins_over_deepseek", llm.DeepSeekBaseURL, "my-model", "my-model"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			setupViperForTest(t)
			t.Setenv("SUITER_LLM_API_KEY", "test-key")
			t.Setenv("SUITER_LLM_BASE_URL", tc.baseURLEnv)
			t.Setenv("SUITER_LLM_MODEL", tc.modelEnv)

			got := newLLMClientFromConfig().Model()
			if got != tc.want {
				t.Fatalf("model = %q, want %q (provider-based model defaulting broken)", got, tc.want)
			}
		})
	}
}

// TestCalendarEventBodyUsesRFC3339Time (fix-dingtalk-event-datetime-format)
// proves the agent-loop calendar event carries start/end.time in RFC3339 with
// an explicit offset plus timeZone — NOT a "yyyy-MM-dd HH:mm:ss" datetime
// string in the `date` field. DingTalk's create-event contract defines
// start.date as an ALL-DAY event date (yyyy-MM-dd) and start.time (RFC3339)
// + timeZone for timed events; the v0.8.0 body was invalid under both shapes,
// so the m3 star-moment write was rejected at the last step.
func TestCalendarEventBodyUsesRFC3339Time(t *testing.T) {
	evt, err := calendarEventFromSummary("评审会议：确定 v0.9.0 范围，负责人：李雷")
	if err != nil {
		t.Fatalf("calendarEventFromSummary: %v", err)
	}
	var e struct {
		Summary string            `json:"summary"`
		Start   map[string]string `json:"start"`
		End     map[string]string `json:"end"`
	}
	if err := json.Unmarshal(evt, &e); err != nil {
		t.Fatalf("parse event body %s: %v", evt, err)
	}
	for _, stage := range []struct {
		key string
		m   map[string]string
	}{{"start", e.Start}, {"end", e.End}} {
		if _, hasDate := stage.m["date"]; hasDate {
			t.Errorf("%s carries a date key — DingTalk treats date as an ALL-DAY field (yyyy-MM-dd); a timed event needs time+timeZone", stage.key)
		}
		tv, hasTime := stage.m["time"]
		if !hasTime {
			t.Errorf("%s missing time key (want RFC3339 with explicit offset)", stage.key)
			continue
		}
		ok, _ := regexp.MatchString(`^\d{4}-\d{2}-\d{2}T\d{2}:\d{2}:\d{2}([+-]\d{2}:\d{2}|Z)$`, tv)
		if !ok {
			t.Errorf("%s.time = %q, want RFC3339 with explicit offset (yyyy-MM-ddTHH:mm:ss±hh:mm)", stage.key, tv)
		}
		if stage.m["timeZone"] == "" {
			t.Errorf("%s.timeZone empty — DingTalk expects a timeZone for timed events", stage.key)
		}
	}
	if e.Summary != "评审会议：确定 v0.9.0 范围，负责人：李雷" {
		t.Errorf("summary = %q, want the untruncated input (≤80 runes)", e.Summary)
	}
}

// newAgentTestRoot builds a cobra root carrying the same persistent --json flag
// the real root registers (internal/cli/root.go:55) plus the real
// newAgentCommand tree wired against fake feishu/dingtalk suites. The LLM client
// is NOT faked: newAgentCommand's RunE resolves it from viper
// (newLLMClientFromConfig), so the test points SUITER_LLM_BASE_URL at an
// httptest chat-completions endpoint instead of injecting a summarizer.
func newAgentTestRoot() *cobra.Command {
	reg := suite.NewRegistry()
	reg.Register(&agentFeishu{docBody: []byte(`{"doc":{"title":"Q3 plan","body":"ship v0.10.0"}}`)})
	reg.Register(&agentDingtalk{})
	root := &cobra.Command{Use: "suiter", SilenceUsage: true}
	root.PersistentFlags().Bool("json", false, "output agent-readable JSON")
	root.AddCommand(newAgentCommand(reg))
	return root
}

// TestAgentSubcommandHonorsJSONFlag (fix-agent-subcommand-ignores-json-flag)
// proves the flagship agent command honours --json. The CLI's own root Long help
// promises "所有子命令支持 --json 输出 agent-readable JSON"
// (internal/cli/root.go:36) — the README shows --json on a resource op
// (README.md:58) — but v0.9.0's fix-suite-subcommands-ignore-json-flag brought
// only suites/login/logout into line: newAgentCommand never read the
// flag, so `suiter agent run summarize-and-schedule <doc> --json` printed the
// plain "scheduled: …" block and an agent piping the m3 star-moment into a JSON
// parser failed. The JSON assertion below FAILS on the v0.9.0 code.
func TestAgentSubcommandHonorsJSONFlag(t *testing.T) {
	llmSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"choices":[{"message":{"content":"评审会议：确定 v0.10.0 范围，负责人：李雷"}}]}`))
	}))
	t.Cleanup(llmSrv.Close)

	setupViperForTest(t)
	t.Setenv("SUITER_LLM_API_KEY", "test-key")
	t.Setenv("SUITER_LLM_BASE_URL", llmSrv.URL)
	t.Cleanup(viper.Reset)

	// --json: stdout must be agent-readable JSON carrying the documented keys.
	root := newAgentTestRoot()
	var out bytes.Buffer
	root.SetOut(&out)
	root.SetErr(&out)
	root.SetArgs([]string{"agent", "run", "summarize-and-schedule", "doc-1", "--json"})
	if err := root.Execute(); err != nil {
		t.Fatalf("agent … --json: %v (out=%s)", err, out.String())
	}
	var parsed struct {
		EventID string `json:"event_id"`
		Doc     string `json:"doc"`
		Summary string `json:"summary"`
		Event   string `json:"event"`
	}
	if err := json.Unmarshal([]byte(out.String()), &parsed); err != nil {
		t.Fatalf("agent --json output = %q, not JSON (the CLI help promises 所有子命令支持 --json): %v", out.String(), err)
	}
	if parsed.EventID != "evt-42" {
		t.Fatalf("event_id = %q, want evt-42", parsed.EventID)
	}
	if parsed.Event != "evt-42" {
		t.Fatalf("event = %q, want evt-42", parsed.Event)
	}
	if parsed.Doc != "doc-1" {
		t.Fatalf("doc = %q, want doc-1", parsed.Doc)
	}
	if !strings.Contains(parsed.Summary, "v0.10.0") {
		t.Fatalf("summary = %q, want the model summary", parsed.Summary)
	}

	// Without --json the v0.9.0 plain block is byte-identical (a fresh root:
	// cobra persistent flag values survive across Executes on the same command,
	// so the earlier --json would leak into this run).
	root2 := newAgentTestRoot()
	var out2 bytes.Buffer
	root2.SetOut(&out2)
	root2.SetErr(&out2)
	root2.SetArgs([]string{"agent", "run", "summarize-and-schedule", "doc-1"})
	if err := root2.Execute(); err != nil {
		t.Fatalf("agent …: %v", err)
	}
	want := "scheduled: evt-42\n  doc:      doc-1\n  summary:  评审会议：确定 v0.10.0 范围，负责人：李雷\n  event:    evt-42\n"
	if got := out2.String(); got != want {
		t.Fatalf("plain output = %q, want %q (plain-text contract unchanged)", got, want)
	}
}

// TestCalendarEventStampsShanghaiOffset (fix-calendar-event-timezone-offset-
// mismatch) proves the event's numeric offset agrees with the "Asia/Shanghai"
// timeZone it labels. v0.10.0 stamped time.Now() in the HOST's local zone, so a
// UTC or non-+08:00 host emitted e.g. "2026-11-28T14:34:27-05:00" next to
// "timeZone":"Asia/Shanghai" — an eight-hour-contradicting pair that made 钉钉
// place the event hours away from now+1h (CI runs UTC, so the star-moment wrote
// the wrong hour). The test forces time.Local to UTC so the assertion is
// deterministic regardless of the machine running the suite; it FAILS on the
// v0.10.0 code (which emits "Z").
func TestCalendarEventStampsShanghaiOffset(t *testing.T) {
	saved := time.Local
	time.Local = time.UTC
	t.Cleanup(func() { time.Local = saved })

	before := time.Now()
	body, err := calendarEventFromSummary("评审会议：确定 v0.11.0 范围")
	if err != nil {
		t.Fatalf("calendarEventFromSummary: %v", err)
	}
	var evt struct {
		Start map[string]string `json:"start"`
		End   map[string]string `json:"end"`
	}
	if err := json.Unmarshal(body, &evt); err != nil {
		t.Fatalf("unmarshal event: %v (body=%s)", err, body)
	}
	for _, stage := range []struct {
		name string
		m    map[string]string
		add  time.Duration
	}{{"start", evt.Start, time.Hour}, {"end", evt.End, 2 * time.Hour}} {
		if stage.m["timeZone"] != "Asia/Shanghai" {
			t.Errorf("%s.timeZone = %q, want Asia/Shanghai", stage.name, stage.m["timeZone"])
		}
		stamped, err := time.Parse(time.RFC3339, stage.m["time"])
		if err != nil {
			t.Fatalf("%s.time = %q: %v", stage.name, stage.m["time"], err)
		}
		_, offset := stamped.Zone()
		if offset != 8*60*60 {
			t.Errorf("%s.time = %q carries offset %+d, want +28800 (Asia/Shanghai) — the stamped offset contradicts the timeZone label", stage.name, stage.m["time"], offset)
		}
		want := before.Add(stage.add)
		if diff := stamped.Sub(want); diff > 2*time.Minute || diff < -2*time.Minute {
			t.Errorf("%s.time = %v, want ~%v (+2m tolerance)", stage.name, stamped, want)
		}
	}
}
