package chatgptplan

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func responseClient(t *testing.T, handler http.HandlerFunc) *Client {
	t.Helper()
	server := httptest.NewServer(handler)
	t.Cleanup(server.Close)
	c := NewClient()
	c.Endpoints.Models = server.URL + "/models"
	c.Endpoints.Responses = server.URL + "/responses"
	return c
}
func TestOfficialCatalogFiltersAndPreservesOrder(t *testing.T) {
	c := responseClient(t, func(w http.ResponseWriter, r *http.Request) {
		if r.Method != "GET" || r.URL.Path != "/models" || r.Header.Get("Authorization") != "Bearer oauth-access" {
			t.Errorf("wrong catalog request: %s %s", r.Method, r.URL.Path)
			w.WriteHeader(401)
			return
		}
		json.NewEncoder(w).Encode(map[string]any{"models": []any{
			map[string]any{"slug": "gpt-b", "display_name": "B", "visibility": "list"},
			map[string]any{"slug": "private", "display_name": "Private", "visibility": "hidden"},
			map[string]any{"slug": "gpt-a", "display_name": "A", "visibility": "list"},
			map[string]any{"slug": "gpt-b", "display_name": "Duplicate", "visibility": "list"},
		}})
	})
	models, err := c.ListModels(context.Background(), "oauth-access")
	if err != nil || len(models) != 2 || models[0].Slug != "gpt-b" || models[1].Slug != "gpt-a" {
		t.Fatalf("catalog=%+v err=%v", models, err)
	}
}
func TestStandaloneResponsesStreamAndRequestShape(t *testing.T) {
	c := responseClient(t, func(w http.ResponseWriter, r *http.Request) {
		if r.Method != "POST" || r.URL.Path != "/responses" || r.Header.Get("Authorization") != "Bearer oauth-access" {
			t.Errorf("wrong response request")
			w.WriteHeader(401)
			return
		}
		var body map[string]any
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			t.Error(err)
		}
		if len(body) != 4 || body["model"] != "gpt-a" || body["store"] != false || body["stream"] != true || body["tools"] != nil {
			t.Errorf("unsafe response request: %+v", body)
		}
		input, ok := body["input"].([]any)
		if !ok || len(input) != 1 || input[0].(map[string]any)["content"] != StandalonePrompt || input[0].(map[string]any)["role"] != "user" {
			t.Errorf("wrong fixed input: %+v", body["input"])
		}
		w.Header().Set("Content-Type", "text/event-stream; charset=utf-8")
		w.Header().Set("X-Request-Id", "req_good")
		fmt.Fprint(w, "event: response.output_text.delta\ndata: {\"type\":\"response.output_text.delta\",\"delta\":\"O\"}\n\nevent: response.output_text.delta\ndata: {\"type\":\"response.output_text.delta\",\"delta\":\"K\"}\n\ndata: {\"type\":\"response.completed\",\"response\":{\"status\":\"completed\"}}\n\n")
	})
	result, err := c.InferStandalone(context.Background(), "oauth-access", "gpt-a")
	if err != nil || result.Text != "OK" || !result.ExactMatch || result.RequestID != "req_good" {
		t.Fatalf("result=%+v err=%v", result, err)
	}
}
func TestStandaloneResponsesMissingContentTypeWithValidatedSSE(t *testing.T) {
	for _, first := range []string{
		"event: response.output_text.delta\ndata: {\"type\":\"response.output_text.delta\",\"delta\":\"OK\"}\n\n",
		"data: {\"type\":\"response.output_text.delta\",\"delta\":\"OK\"}\n\n",
	} {
		t.Run(fmt.Sprint(len(first)), func(t *testing.T) {
			c := responseClient(t, func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "") // suppress httptest's automatic sniff
				fmt.Fprint(w, first+"data: {\"type\":\"response.completed\",\"response\":{\"status\":\"completed\"}}\n\n")
			})
			result, err := c.InferStandalone(context.Background(), "token", "gpt-a")
			if err != nil || result.Text != "OK" || !result.ExactMatch {
				t.Fatalf("missing-header SSE result=%+v err=%v", result, err)
			}
		})
	}
}
func TestResponseMediaTypeNormalizesMIMEParameters(t *testing.T) {
	cases := map[string]string{
		"text/event-stream; charset=utf-8": "text/event-stream",
		"TEXT/EVENT-STREAM; CHARSET=UTF-8": "text/event-stream",
		"application/json; charset=utf-8":  "application/json",
		"":                                 "missing",
		"text/event-stream; secret=Bearer-token; bad": "invalid",
	}
	for raw, want := range cases {
		if got := responseMediaType(raw); got != want {
			t.Errorf("responseMediaType(%q)=%q want %q", raw, got, want)
		}
	}
}
func TestStandaloneResponsesRejectsOtherContentTypesAndBodies(t *testing.T) {
	cases := []struct {
		name, contentType, body, mediaType, bodyFormat string
	}{
		{"missing JSON", "", `{"output":[{"type":"message"}]}`, "missing", "json"},
		{"missing HTML", "", "<!doctype html><html></html>", "missing", "html"},
		{"missing invalid event", "", "data: {\"type\":\"unrelated\"}\n\n", "missing", "sse"},
		{"explicit JSON carrying SSE", "application/json; charset=utf-8", "data: {\"type\":\"response.completed\"}\n\n", "application/json", "unread"},
		{"explicit HTML", "text/html", "<html></html>", "text/html", "unread"},
		{"untrusted MIME", "text/event-stream; secret=Bearer-token; bad", "data: {\"type\":\"response.completed\"}\n\n", "invalid", "unread"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			c := responseClient(t, func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", tc.contentType)
				fmt.Fprint(w, tc.body)
			})
			_, err := c.InferStandalone(context.Background(), "token", "gpt-a")
			e, ok := err.(*APIError)
			if !ok || e.BodyShape != "unexpected_content_type" || e.MediaType != tc.mediaType || e.BodyFormat != tc.bodyFormat || strings.Contains(fmt.Sprint(e), "Bearer-token") {
				t.Fatalf("unexpected format diagnostics: %+v", err)
			}
		})
	}
}
func TestStandaloneResponsesTerminalErrors(t *testing.T) {
	cases := []struct {
		name, stream string
		kind         ErrorKind
	}{
		{"quota after stream", `data: {"type":"response.output_text.delta","delta":"partial"}\n\ndata: {"type":"response.failed","response":{"error":{"code":"subscription_sharing_usage_limit_exceeded"}}}\n\n`, KindQuota},
		{"refusal", `data: {"type":"response.completed","response":{"status":"completed","output":[{"content":[{"type":"refusal","refusal":"No"}]}]}}\n\n`, KindRefusal},
		{"incomplete", `data: {"type":"response.incomplete","response":{"status":"incomplete"}}\n\n`, KindIncomplete},
		{"interrupted", `data: {"type":"response.output_text.delta","delta":"partial"}\n\n`, KindIncomplete},
		{"stream error", `data: {"type":"error","error":{"code":"subscription_sharing_usage_unavailable"}}\n\n`, KindTemporary},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			c := responseClient(t, func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "text/event-stream")
				fmt.Fprint(w, strings.ReplaceAll(tc.stream, `\n`, "\n"))
			})
			_, err := c.InferStandalone(context.Background(), "token", "gpt-a")
			apiErr, ok := err.(*APIError)
			if !ok || apiErr.Kind != tc.kind {
				t.Fatalf("err=%+v want kind %s", err, tc.kind)
			}
		})
	}
}
func TestStandaloneResponsesHTTPErrorShapes(t *testing.T) {
	cases := []struct {
		name        string
		status      int
		body        string
		kind        ErrorKind
		code, shape string
	}{
		{"authentication", 401, `{"detail":{"code":"subscription_sharing_invalid_user"}}`, KindAuthentication, "subscription_sharing_invalid_user", "detail"},
		{"plan ineligible", 403, `{"error":{"code":"subscription_sharing_user_not_eligible"}}`, KindPermission, "subscription_sharing_user_not_eligible", "error"},
		{"quota", 429, `{"error":{"code":"subscription_sharing_usage_limit_exceeded"}}`, KindQuota, "subscription_sharing_usage_limit_exceeded", "error"},
		{"temporary", 503, `{"error":{"code":"subscription_sharing_usage_unavailable"}}`, KindTemporary, "subscription_sharing_usage_unavailable", "error"},
		{"unsupported", 400, `{"error":{"code":"subscription_sharing_unsupported_capability","param":"model"}}`, KindUnsupported, "subscription_sharing_unsupported_capability", "error"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			c := responseClient(t, func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("X-Request-Id", "req_error")
				w.WriteHeader(tc.status)
				fmt.Fprint(w, tc.body)
			})
			_, err := c.InferStandalone(context.Background(), "token", "gpt-a")
			e, ok := err.(*APIError)
			if !ok || e.Kind != tc.kind || e.Status != tc.status || e.Code != tc.code || e.BodyShape != tc.shape || e.RequestID != "req_error" {
				t.Fatalf("error=%+v", err)
			}
			if tc.status == 401 && e.LocalStatus() == 401 {
				t.Fatal("upstream 401 must not clear ARTEX login")
			}
		})
	}
}
func TestModelCatalogAuthenticationAndMalformedBody(t *testing.T) {
	c := responseClient(t, func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(401)
		fmt.Fprint(w, `{"error":{"code":"token_expired"}}`)
	})
	_, err := c.ListModels(context.Background(), "expired")
	if e, ok := err.(*APIError); !ok || e.Kind != KindAuthentication {
		t.Fatalf("catalog auth error=%v", err)
	}
	broken := responseClient(t, func(w http.ResponseWriter, r *http.Request) { fmt.Fprint(w, `{"data":[]}`) })
	if _, err := broken.ListModels(context.Background(), "token"); err == nil {
		t.Fatal("undocumented catalog shape accepted")
	}
}
func TestResponsesRedirectAndDeadline(t *testing.T) {
	targetHits := 0
	target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { targetHits++ }))
	defer target.Close()
	c := responseClient(t, func(w http.ResponseWriter, r *http.Request) { http.Redirect(w, r, target.URL, 307) })
	if _, err := c.InferStandalone(context.Background(), "token", "gpt-a"); err == nil || targetHits != 0 {
		t.Fatalf("secret-bearing redirect followed: hits=%d err=%v", targetHits, err)
	}
	slow := responseClient(t, func(w http.ResponseWriter, r *http.Request) { <-r.Context().Done() })
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
	defer cancel()
	if _, err := slow.ListModels(ctx, "token"); err == nil {
		t.Fatal("canceled catalog request succeeded")
	}
}
