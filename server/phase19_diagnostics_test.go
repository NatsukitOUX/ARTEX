package server

import (
	"fmt"
	"io"
	"net/http"
	"strings"
	"testing"

	"github.com/Autumn-27/artex/chatgptplan"
)

// The hold reason of a 200 response that was not an event stream names the
// classification of what arrived, in fixed labels, and nothing else.
func TestPlanModelErrorReasonNamesTheResponseClassification(t *testing.T) {
	cases := []struct {
		err  *chatgptplan.APIError
		want []string
	}{
		{&chatgptplan.APIError{Kind: chatgptplan.KindUpstream, Status: 200, BodyShape: "unexpected_content_type", ContentTypeHeader: "present", MediaType: "application/json", BodyFormat: "json", RequestID: "req_1"},
			[]string{"upstream_error", "HTTP 200", "shape unexpected_content_type", "content-type header present", "media type application/json", "body format json", "request req_1"}},
		{&chatgptplan.APIError{Kind: chatgptplan.KindUpstream, Status: 200, BodyShape: "unexpected_content_type", ContentTypeHeader: "absent", MediaType: "missing", BodyFormat: "sse", StreamStart: "line_too_long"},
			[]string{"content-type header absent", "media type missing", "body format sse", "stream start line_too_long"}},
	}
	for _, c := range cases {
		reason := planModelErrorReason(c.err)
		for _, want := range c.want {
			if !strings.Contains(reason, want) {
				t.Errorf("reason %q lacks %q", reason, want)
			}
		}
	}
	// An error without the labels reads as before.
	if got := planModelErrorReason(&chatgptplan.APIError{Kind: chatgptplan.KindQuota, Status: 429, Code: "c"}); strings.Contains(got, "media type") || strings.Contains(got, "body format") || strings.Contains(got, "content-type") {
		t.Errorf("labels in an unrelated reason: %q", got)
	}
}

// The first live request ended this way. With the real engine: one request,
// the task held with the classification in its record, nothing of the body or
// the credential there, no intent, no approval, no sandbox dispatch, and no
// further request.
func TestPhase19PilotUnexpectedContentTypeHoldsWithLabels(t *testing.T) {
	podmanPilot(t)
	const secret = "SECRET-BODY-MARKER-5d1e"
	cases := []struct {
		name, contentType, body string
		want                    []string
	}{
		{"json", "application/json", `{"output":[{"type":"message","content":"` + secret + `"}]}`,
			[]string{"content-type header present", "media type application/json", "body format json"}},
		{"html without a header", "", "<!doctype html><html>" + secret + "</html>\n",
			[]string{"content-type header absent", "media type missing", "body format html", "stream start no_data_line"}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			f := newPilotFixture(t, true, func(_ int, _ pilotRequest, w http.ResponseWriter) {
				if c.contentType == "" {
					w.Header()["Content-Type"] = nil
				} else {
					w.Header().Set("Content-Type", c.contentType)
				}
				w.WriteHeader(200)
				_, _ = io.WriteString(w, c.body)
			})
			p := f.create("http://192.0.2.10:8080/proof")
			f.dirs(p)
			f.settle(0)
			f.start(p)
			reason := f.waitHeld(p.ID)
			for _, want := range append([]string{"upstream_error", "HTTP 200", "shape unexpected_content_type"}, c.want...) {
				if !strings.Contains(reason, want) {
					t.Errorf("hold reason %q lacks %q", reason, want)
				}
			}
			for _, leak := range []string{secret, "oauth-access", "<html", "output"} {
				if strings.Contains(reason, leak) {
					t.Errorf("%q reached the hold record: %q", leak, reason)
				}
			}
			f.settle(1)
			view, raw := f.recovery(p.ID)
			// Since Phase 20B a held live task with budget left can be resumed
			// by its owner, with the confirmation phrase; nothing resumes it
			// by itself.
			if view.ModelUsage.Requests != 1 || view.ModelUsage.Limit != 3 || !view.ResumeAvailable {
				t.Fatalf("recovery view: %s", raw)
			}
			for _, q := range []string{
				`SELECT count(*) FROM chatgpt_plan_runner_admissions WHERE task_id=$1`,
				`SELECT count(*) FROM chatgpt_plan_tool_calls WHERE task_id=$1`,
				`SELECT count(*) FROM chatgpt_plan_pilot_tasks WHERE task_id=$1 AND get_claimed_at IS NOT NULL`,
			} {
				var n int
				if err := f.m.pg.QueryRow(q, p.ID).Scan(&n); err != nil || n != 0 {
					t.Errorf("%s: n=%d err=%v, want 0", q, n, err)
				}
			}
			if w := f.do("POST", fmt.Sprintf("/api/chatgpt-plan/pilot/tasks/%d/start", p.ID), fmt.Sprintf(`{"confirm":%q}`, p.Confirm), f.token); w.Code != 409 {
				t.Fatalf("second start: %d %s", w.Code, w.Body.String())
			}
			f.settle(1)
		})
	}
}
